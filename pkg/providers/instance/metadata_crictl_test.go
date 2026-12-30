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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/yaml"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/metadata"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/bootstrap"
)

const (
	crictlVersion = "v1.37.0-gke.7"
	crictlBase    = "https://storage.googleapis.com/gke-release/cri-tools/" + crictlVersion + "/crictl-" + crictlVersion + "-linux-"
)

var (
	amd64Digest = strings.Repeat("a", 128)
	arm64Digest = strings.Repeat("b", 128)
)

// crictlObject is the crictl installable of a GKE 1.37.3 node pool template.
func crictlObject(arch, nodeArch, digest string) string {
	return fmt.Sprintf(`{"kind":"apppkg","apiVersion":"installable.gke.io/v1","metadata":{"name":"crictl-node-linux-%[1]s","annotations":{"components.gke.io/configure-script-path":"configure_crictl.sh","components.gke.io/layer":"node-boot","components.gke.io/untar":"true"}},"os":"linux","arch":%[2]q,"version":%[3]q,"remoteURL":%[4]q,"digestAlgo":"sha512","digest":%[5]q,"installPrefix":"/home/kubernetes/bin"}`,
		arch, nodeArch, crictlVersion, crictlBase+arch+".tar.gz", digest)
}

// otherGroups are groups the patch must leave alone, with the JSON escapes GKE writes.
const otherGroups = `"gke-containerd-config":{"gke-containerd-config":{"kind":"container","version":"v1.37.5-gke.0","run":{"ctrArgs":["--env=A=1&B"]}}},"gke-node-internal-config":{"gke-node-internal-config":{"kind":"container","run":{"ctrArgs":["--env=MACHINE_TYPE=n2-standard-2"]}}}`

// sourceInstallables is a source pool template whose crictl group is for sourceArch.
func sourceInstallables(sourceArch string) string {
	nodeArch, digest := "X86_64", amd64Digest
	if sourceArch == "arm64" {
		nodeArch, digest = "ARM64", arm64Digest
	}
	return `'{"crictl":{"crictl-node-linux-` + sourceArch + `":` + crictlObject(sourceArch, nodeArch, digest) + `},` + otherGroups + `}'`
}

type crictlLookup struct {
	published map[string]bootstrap.CrictlBuild
	err       error
	calls     []string
}

func (l *crictlLookup) Crictl(_ context.Context, version, arch string) (bootstrap.CrictlBuild, error) {
	l.calls = append(l.calls, version+"/"+arch)
	if l.err != nil {
		return bootstrap.CrictlBuild{}, l.err
	}
	build, ok := l.published[version+"/"+arch]
	if !ok {
		return bootstrap.CrictlBuild{}, fmt.Errorf("%w: %s", bootstrap.ErrCrictlNotPublished, version)
	}
	return build, nil
}

func publishedCrictl() *crictlLookup {
	return &crictlLookup{published: map[string]bootstrap.CrictlBuild{
		crictlVersion + "/amd64": {URL: crictlBase + "amd64.tar.gz", SHA512: amd64Digest},
		crictlVersion + "/arm64": {URL: crictlBase + "arm64.tar.gz", SHA512: arm64Digest},
	}}
}

func targetWithInstallables(entry string) *metadata.InstanceMetadata {
	target := metadata.NewInstanceMetadata()
	target.SetKubeEnvEntry("RENDERED_INSTALLABLES", entry)
	target.SetKubeEnvEntry("CRICTL_VERSION", "v1.36.0-gke.1")
	target.SetKubeEnvEntry("CRICTL_TAR_HASH", amd64Digest)
	return target
}

// renderedGroups reads the entry the way the node does: a YAML scalar holding JSON.
func renderedGroups(t *testing.T, target *metadata.InstanceMetadata) map[string]map[string]map[string]any {
	t.Helper()
	entry, ok := target.GetKubeEnvEntry("RENDERED_INSTALLABLES")
	require.True(t, ok)
	var text string
	require.NoError(t, yaml.Unmarshal([]byte(entry), &text))
	var groups map[string]map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &groups))
	return groups
}

func requireOtherGroupsKept(t *testing.T, target *metadata.InstanceMetadata) {
	t.Helper()
	groups := renderedGroups(t, target)
	require.Contains(t, groups, "gke-containerd-config")
	require.Contains(t, groups, "gke-node-internal-config")
	entry, _ := target.GetKubeEnvEntry("RENDERED_INSTALLABLES")
	require.Contains(t, entry, `"--env=A=1&B"`, "other groups keep their exact JSON")
}

func TestPatchCrictlInstallable_PointsTheInstallableAtTheNodeArchitecture(t *testing.T) {
	for name, tc := range map[string]struct {
		sourceArch, nodeArch string
		wantInstallableArch  string
		wantDigest           string
	}{
		"arm64 node on an amd64 source pool": {sourceArch: "amd64", nodeArch: "arm64", wantInstallableArch: "ARM64", wantDigest: arm64Digest},
		"amd64 node on an arm64 source pool": {sourceArch: "arm64", nodeArch: "amd64", wantInstallableArch: "X86_64", wantDigest: amd64Digest},
	} {
		t.Run(name, func(t *testing.T) {
			target := targetWithInstallables(sourceInstallables(tc.sourceArch))

			patch, err := patchCrictlInstallable(context.Background(), target, tc.nodeArch, publishedCrictl())

			require.NoError(t, err)
			require.Equal(t, crictlRewritten, patch.Outcome)
			group := renderedGroups(t, target)["crictl"]
			require.Len(t, group, 1)
			object, ok := group["crictl-node-linux-"+tc.nodeArch]
			require.True(t, ok, "installable is keyed by the node architecture: %v", group)
			require.Equal(t, "crictl-node-linux-"+tc.nodeArch, object["metadata"].(map[string]any)["name"])
			require.Equal(t, tc.wantInstallableArch, object["arch"])
			require.Equal(t, crictlBase+tc.nodeArch+".tar.gz", object["remoteURL"])
			require.Equal(t, tc.wantDigest, object["digest"])
			require.Equal(t, "sha512", object["digestAlgo"])
			// What the installer reads besides the four fields is carried over.
			require.Equal(t, crictlVersion, object["version"])
			require.Equal(t, "/home/kubernetes/bin", object["installPrefix"])
			require.Equal(t, "configure_crictl.sh", object["metadata"].(map[string]any)["annotations"].(map[string]any)["components.gke.io/configure-script-path"])
			requireOtherGroupsKept(t, target)
			// The release script does not install crictl when the group is present.
			_, kept := target.GetKubeEnvEntry("CRICTL_VERSION")
			require.True(t, kept)
		})
	}
}

// A node whose architecture and build already match must see the source pool's
// entry unchanged: it installs from the preloaded file as before.
func TestPatchCrictlInstallable_LeavesAMatchingPublishedInstallableUntouched(t *testing.T) {
	source := sourceInstallables("amd64")
	target := targetWithInstallables(source)

	patch, err := patchCrictlInstallable(context.Background(), target, "amd64", publishedCrictl())

	require.NoError(t, err)
	require.Equal(t, crictlUnchanged, patch.Outcome)
	entry, _ := target.GetKubeEnvEntry("RENDERED_INSTALLABLES")
	require.Equal(t, source, entry)
}

// GKE renders a build into templates before it publishes it. A node of another
// image than the source pool cannot get it from the boot image, so it takes the
// crictl of its own release.
func TestPatchCrictlInstallable_DropsTheGroupWhenTheBuildIsNotPublished(t *testing.T) {
	for _, nodeArch := range []string{"amd64", "arm64"} {
		t.Run(nodeArch, func(t *testing.T) {
			target := targetWithInstallables(sourceInstallables("amd64"))

			patch, err := patchCrictlInstallable(context.Background(), target, nodeArch, &crictlLookup{})

			require.NoError(t, err)
			require.Equal(t, crictlDropped, patch.Outcome)
			require.Contains(t, patch.Reason, "has not published")
			require.NotContains(t, renderedGroups(t, target), "crictl")
			requireOtherGroupsKept(t, target)
			// The release script would otherwise check the amd64 hash against the arm64 archive.
			_, hasVersion := target.GetKubeEnvEntry("CRICTL_VERSION")
			_, hasHash := target.GetKubeEnvEntry("CRICTL_TAR_HASH")
			require.False(t, hasVersion || hasHash)
		})
	}
}

// A failed lookup says nothing about the build, so the launch is retried instead
// of starting a node with an installable that may not install.
func TestPatchCrictlInstallable_ReturnsLookupFailuresWithoutChangingTheEntry(t *testing.T) {
	source := sourceInstallables("amd64")
	target := targetWithInstallables(source)

	_, err := patchCrictlInstallable(context.Background(), target, "arm64", &crictlLookup{err: errors.New("storage.googleapis.com unreachable")})

	require.ErrorContains(t, err, "storage.googleapis.com unreachable")
	entry, _ := target.GetKubeEnvEntry("RENDERED_INSTALLABLES")
	require.Equal(t, source, entry)
	_, hasVersion := target.GetKubeEnvEntry("CRICTL_VERSION")
	require.True(t, hasVersion)
}

// GKE changing the layout of the installable must not make the provider guess
// at a build to point it at, nor trust a digest of another algorithm.
func TestPatchCrictlInstallable_DropsAnInstallableItDoesNotRecognize(t *testing.T) {
	object := crictlObject("amd64", "X86_64", amd64Digest)
	for name, mutate := range map[string]func(string) string{
		"another remoteURL host": func(s string) string { return strings.Replace(s, "storage.googleapis.com", "mirror.example.com", 1) },
		"build in the file name differs from the directory": func(s string) string {
			return strings.Replace(s, "/crictl-"+crictlVersion, "/crictl-v1.37.0-gke.5", 1)
		},
		"digest algorithm other than sha512": func(s string) string { return strings.Replace(s, `"digestAlgo":"sha512"`, `"digestAlgo":"sha256"`, 1) },
		"installable name does not carry the architecture": func(s string) string {
			return strings.Replace(s, `"name":"crictl-node-linux-amd64"`, `"name":"crictl"`, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			lookup := publishedCrictl()
			target := targetWithInstallables(`'{"crictl":{"crictl-node-linux-amd64":` + mutate(object) + `},` + otherGroups + `}'`)

			patch, err := patchCrictlInstallable(context.Background(), target, "arm64", lookup)

			require.NoError(t, err)
			require.Equal(t, crictlDropped, patch.Outcome)
			require.Empty(t, lookup.calls, "nothing is looked up for an object that is not understood")
			require.NotContains(t, renderedGroups(t, target), "crictl")
			requireOtherGroupsKept(t, target)
		})
	}
}

func TestPatchCrictlInstallable_IgnoresSourcesWithoutACrictlGroup(t *testing.T) {
	withoutGroup := `'{` + otherGroups + `}'`
	for name, target := range map[string]*metadata.InstanceMetadata{
		"template with other groups": targetWithInstallables(withoutGroup),
		"template without installables": func() *metadata.InstanceMetadata {
			target := metadata.NewInstanceMetadata()
			target.SetKubeEnvEntry("CRICTL_VERSION", "v1.36.0-gke.1")
			return target
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			lookup := publishedCrictl()
			before, hadEntry := target.GetKubeEnvEntry("RENDERED_INSTALLABLES")

			patch, err := patchCrictlInstallable(context.Background(), target, "arm64", lookup)

			require.NoError(t, err)
			require.Equal(t, crictlUnchanged, patch.Outcome)
			require.Empty(t, lookup.calls)
			after, hasEntry := target.GetKubeEnvEntry("RENDERED_INSTALLABLES")
			require.Equal(t, hadEntry, hasEntry)
			require.Equal(t, before, after)
			_, hasVersion := target.GetKubeEnvEntry("CRICTL_VERSION")
			require.True(t, hasVersion, "the release script's own pins are only dropped together with a dropped group")
		})
	}
}

func TestPatchCrictlInstallable_ReportsOtherGroupsBuiltForAnotherArchitecture(t *testing.T) {
	entry := `'{"crictl":{"crictl-node-linux-amd64":` + crictlObject("amd64", "X86_64", amd64Digest) + `},` +
		`"gvisor":{"runsc-amd64":{"arch":"X86_64"}},"multi":{"tool":{"arch":"MULTI"}},"plain":{"tool":{}},"same":{"tool-arm64":{"arch":"ARM64"}}}'`
	target := targetWithInstallables(entry)

	patch, err := patchCrictlInstallable(context.Background(), target, "arm64", publishedCrictl())

	require.NoError(t, err)
	require.Equal(t, []string{"gvisor/runsc-amd64 (X86_64)"}, patch.ForeignArch)
	require.Contains(t, renderedGroups(t, target), "gvisor", "other groups are kept, only reported")
}

func TestPatchCrictlInstallable_RejectsAnUnreadableEntry(t *testing.T) {
	for name, entry := range map[string]string{
		"not JSON":       `'not json'`,
		"JSON array":     `'[]'`,
		"trailing data":  `'{"crictl":{}} {}'`,
		"truncated JSON": `'{"crictl":`,
	} {
		t.Run(name, func(t *testing.T) {
			target := targetWithInstallables(entry)

			_, err := patchCrictlInstallable(context.Background(), target, "arm64", publishedCrictl())

			require.ErrorContains(t, err, "parsing RENDERED_INSTALLABLES")
			after, _ := target.GetKubeEnvEntry("RENDERED_INSTALLABLES")
			require.Equal(t, entry, after)
		})
	}
}

// crictlBootstrap is the bootstrap provider of a launch whose source template
// carries an amd64 crictl installable.
type crictlBootstrap struct{ *crictlLookup }

func (crictlBootstrap) Get(context.Context, string, string) (metadata.BootstrapRelease, error) {
	return metadata.BootstrapRelease{}, errors.New("unexpected release lookup")
}

func buildCrictlInstance(t *testing.T, nodeArch string, lookup *crictlLookup) (string, error) {
	t.Helper()
	instanceType := makeNonGPUIT()
	instanceType.Requirements = scheduling.NewRequirements(
		scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, nodeArch),
		scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
	)
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + "RENDERED_INSTALLABLES: " + sourceInstallables("amd64") + "\nKUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110\n",
		metadata.KubeletConfigKey: "kubeReserved:\n  cpu: 70m\n  memory: 1819Mi\n",
	})
	provider := makeProvider()
	provider.bootstrapProvider = crictlBootstrap{lookup}
	nodeClass := &v1alpha1.GCENodeClass{}
	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), nodeClass, instanceType, sourceMetadata,
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-crictl-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(nodeClass),
	)
	if err != nil {
		return "", err
	}
	return kubeEnvFrom(t, instance), nil
}

func TestBuildInstance_GivesAnArm64NodeTheArm64CrictlInstallable(t *testing.T) {
	kubeEnv, err := buildCrictlInstance(t, "arm64", publishedCrictl())

	require.NoError(t, err)
	require.Contains(t, kubeEnv, `crictl-node-linux-arm64`)
	require.Contains(t, kubeEnv, crictlBase+"arm64.tar.gz")
	require.NotContains(t, kubeEnv, `crictl-node-linux-amd64`)
}

func TestBuildInstance_FailsTheLaunchWhenTheCrictlBuildCannotBeLookedUp(t *testing.T) {
	_, err := buildCrictlInstance(t, "arm64", &crictlLookup{err: errors.New("lookup failed")})

	require.ErrorContains(t, err, "resolving the crictl installable")
	require.ErrorContains(t, err, "lookup failed")
}
