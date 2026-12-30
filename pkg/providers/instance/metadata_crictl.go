/*
Copyright 2026 The CloudPilot AI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/metadata"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/bootstrap"
)

// crictlInstallableGroup is the RENDERED_INSTALLABLES group that GKE node pools
// from node version 1.37.3 on render for crictl (crictl-node-linux-<arch>, an
// apppkg). The node installs it from the boot image if the image preloaded the
// exact file, and otherwise downloads remoteURL and checks its sha512. A pool
// copies the architecture and build of the pool it was rendered for, which are
// not those of the node launched here, and GKE can render a build before it
// publishes it.
const crictlInstallableGroup = "crictl"

// crictlResolver tells which crictl builds GKE has published.
type crictlResolver interface {
	Crictl(ctx context.Context, version, arch string) (bootstrap.CrictlBuild, error)
}

// Outcomes of patchCrictlInstallable.
const (
	crictlUnchanged = ""
	crictlRewritten = "rewritten"
	crictlDropped   = "dropped"
)

// crictlPatch reports what patchCrictlInstallable did.
type crictlPatch struct {
	// Outcome is crictlUnchanged, crictlRewritten or crictlDropped.
	Outcome string
	// Reason says why the group was dropped.
	Reason string
	// ForeignArch lists installables of other groups that are built for another
	// architecture than the node. They are kept: dropping a component the node may
	// need would hide the problem instead of surfacing it.
	ForeignArch []string
}

// patchCrictlInstallable points the inherited crictl installable at the build for the
// node's architecture. For each crictl object of the source template it reads the
// sha512 that GKE publishes for the same build and the node's architecture, and
// rewrites the object's name, architecture, remoteURL and digest from it. A
// same-architecture object that is already right is left byte for byte as it was,
// and so are all other groups.
//
// When GKE has not published the build, or the object does not have the layout GKE
// renders today, the group is dropped instead, together with the CRICTL_VERSION and
// CRICTL_TAR_HASH entries that would steer the release script to the hash of the
// source pool's architecture. The release configure.sh then installs the crictl it
// ships for the node's architecture. Any other failure to look the build up is
// returned, so that the launch is retried rather than started with an installable
// that cannot be told apart from a broken one.
func patchCrictlInstallable(ctx context.Context, target *metadata.InstanceMetadata, nodeArch string, resolver crictlResolver) (crictlPatch, error) {
	var result crictlPatch
	raw, ok := target.GetKubeEnvEntry("RENDERED_INSTALLABLES")
	if !ok {
		return result, nil
	}
	groups, err := decodeInstallableGroups(raw)
	if err != nil {
		return result, fmt.Errorf("parsing RENDERED_INSTALLABLES: %w", err)
	}
	wantArch := installableArchitecture(nodeArch)
	crictl := -1
	for i, group := range groups {
		if group.key == crictlInstallableGroup {
			crictl = i
			continue
		}
		result.ForeignArch = append(result.ForeignArch, foreignArchInstallables(group.key, group.value, wantArch)...)
	}
	if crictl < 0 {
		return result, nil
	}
	rewritten, changed, reason, err := rewriteCrictlGroup(ctx, groups[crictl].value, nodeArch, wantArch, resolver)
	switch {
	case err != nil:
		return result, err
	case reason != "":
		result.Outcome, result.Reason = crictlDropped, reason
		target.SetKubeEnvEntry("RENDERED_INSTALLABLES", encodeInstallableGroups(slices.Delete(groups, crictl, crictl+1)))
		target.UnsetKubeEnvEntry("CRICTL_VERSION")
		target.UnsetKubeEnvEntry("CRICTL_TAR_HASH")
	case changed:
		result.Outcome = crictlRewritten
		groups[crictl].value = rewritten
		target.SetKubeEnvEntry("RENDERED_INSTALLABLES", encodeInstallableGroups(groups))
	}
	return result, nil
}

// rewriteCrictlGroup rewrites every object of the crictl group for nodeArch. It
// returns a reason, and no rewrite, when the group has to be dropped.
func rewriteCrictlGroup(ctx context.Context, group json.RawMessage, nodeArch, wantArch string, resolver crictlResolver) (rewritten json.RawMessage, changed bool, dropReason string, err error) {
	objects, ok := decodeCrictlObjects(group)
	if !ok {
		return nil, false, "the crictl group is not a set of installables", nil
	}
	result := make(map[string]map[string]any, len(objects))
	for name, object := range objects {
		newName, objectChanged, reason, err := rewriteCrictlObject(ctx, name, object, nodeArch, wantArch, resolver)
		if err != nil || reason != "" {
			return nil, false, reason, err
		}
		changed = changed || objectChanged
		result[newName] = object
	}
	if !changed {
		return group, false, "", nil
	}
	encoded, err := json.Marshal(result)
	return encoded, true, "", err
}

func decodeCrictlObjects(group json.RawMessage) (map[string]map[string]any, bool) {
	var objects map[string]map[string]any
	decoder := json.NewDecoder(bytes.NewReader(group))
	decoder.UseNumber()
	if err := decoder.Decode(&objects); err != nil {
		return nil, false
	}
	return objects, len(objects) > 0
}

// rewriteCrictlObject points one crictl installable at the published build for
// nodeArch, in place, and returns its new name. It returns a reason instead when
// the installable has to be dropped.
func rewriteCrictlObject(ctx context.Context, name string, object map[string]any, nodeArch, wantArch string, resolver crictlResolver) (newName string, changed bool, dropReason string, err error) {
	remoteURL, _ := object["remoteURL"].(string)
	version, urlArch, ok := bootstrap.ParseCrictlURL(remoteURL)
	objectMetadata, _ := object["metadata"].(map[string]any)
	if !ok || !strings.HasSuffix(name, "-"+urlArch) || objectMetadata == nil || objectMetadata["name"] != name {
		return "", false, "the crictl installable does not have the layout GKE renders", nil
	}
	if algo, _ := object["digestAlgo"].(string); !strings.EqualFold(algo, "sha512") {
		return "", false, "the crictl installable is not checked with sha512", nil
	}
	build, err := resolver.Crictl(ctx, version, nodeArch)
	if errors.Is(err, bootstrap.ErrCrictlNotPublished) {
		return "", false, "GKE has not published crictl " + version + " for " + nodeArch, nil
	}
	if err != nil {
		return "", false, "", fmt.Errorf("looking up crictl %s for %s: %w", version, nodeArch, err)
	}
	newName = strings.TrimSuffix(name, "-"+urlArch) + "-" + nodeArch
	changed = newName != name || object["arch"] != wantArch || remoteURL != build.URL || object["digest"] != build.SHA512
	object["arch"], object["remoteURL"], object["digest"] = wantArch, build.URL, build.SHA512
	objectMetadata["name"] = newName
	return newName, changed, "", nil
}

// logCrictlPatch records what patchCrictlInstallable changed.
func logCrictlPatch(ctx context.Context, patch crictlPatch, machineType string) {
	logger := log.FromContext(ctx)
	switch patch.Outcome {
	case crictlRewritten:
		logger.Info("pointed the crictl installable inherited from the bootstrap node pool at the build for the node architecture", "machineType", machineType)
	case crictlDropped:
		logger.Info("dropped the crictl installable inherited from the bootstrap node pool; the release configure.sh installs crictl", "reason", patch.Reason, "machineType", machineType)
	}
	if len(patch.ForeignArch) > 0 {
		logger.Info("inherited installables are built for another architecture than the node and are kept", "installables", patch.ForeignArch, "machineType", machineType)
	}
}

// installableArchitecture is the arch value GKE writes into an installable for a
// Kubernetes architecture. Anything but arm64 is amd64, as for the server binary.
func installableArchitecture(nodeArch string) string {
	if nodeArch == "arm64" {
		return "ARM64"
	}
	return "X86_64"
}

type installableGroup struct {
	key   string
	value json.RawMessage
}

// decodeInstallableGroups reads the RENDERED_INSTALLABLES entry the way the node
// does, as a YAML scalar holding a JSON object, and returns its top-level groups
// in order with their raw JSON.
func decodeInstallableGroups(entry string) ([]installableGroup, error) {
	text := entry
	var scalar string
	if err := yaml.Unmarshal([]byte(entry), &scalar); err == nil {
		text = scalar
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var groups []installableGroup
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, _ := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		groups = append(groups, installableGroup{key: key, value: value})
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after the JSON object")
	}
	return groups, nil
}

// encodeInstallableGroups renders groups as a single-quoted YAML scalar holding
// compact JSON. Each group keeps its raw JSON, so only the line folding differs
// from what the source pool wrote.
func encodeInstallableGroups(groups []installableGroup) string {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, group := range groups {
		if i > 0 {
			out.WriteByte(',')
		}
		key, _ := json.Marshal(group.key)
		out.Write(key)
		out.WriteByte(':')
		out.Write(group.value)
	}
	out.WriteByte('}')
	return "'" + strings.ReplaceAll(out.String(), "'", "''") + "'"
}

// foreignArchInstallables names the installables of a group that declare a
// concrete architecture other than want. MULTI and unset mean any.
func foreignArchInstallables(group string, raw json.RawMessage, want string) []string {
	var installables map[string]struct {
		Arch string `json:"arch"`
	}
	if json.Unmarshal(raw, &installables) != nil {
		return nil
	}
	var foreign []string
	for name, installable := range installables {
		if installable.Arch == "" || strings.EqualFold(installable.Arch, "MULTI") || strings.EqualFold(installable.Arch, want) {
			continue
		}
		foreign = append(foreign, fmt.Sprintf("%s/%s (%s)", group, name, installable.Arch))
	}
	slices.Sort(foreign)
	return foreign
}
