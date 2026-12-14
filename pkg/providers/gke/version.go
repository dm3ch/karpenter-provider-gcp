/*
Copyright 2025 The CloudPilot AI Authors.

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

package gke

import (
	"cmp"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/samber/lo"
	containerv1 "google.golang.org/api/container/v1"
	k8sversion "k8s.io/apimachinery/pkg/util/version"
)

// ErrNoVersionForClusterMinor is matched with errors.Is on the error returned by
// ResolveVersionForChannel when the channel exists but offers no version for the cluster's Kubernetes minor. Callers that
// can tolerate the gap, such as end-to-end specs, check for it.
var ErrNoVersionForClusterMinor = errors.New("channel has no valid version for cluster minor")

type noVersionForClusterMinorError struct{ channel, minor string }

func (e *noVersionForClusterMinorError) Error() string {
	return fmt.Sprintf("channel %s has no valid version for cluster minor %s; "+
		"the requested channel may not yet support this Kubernetes minor — "+
		"switch to a channel that does, or use version: latest explicitly", e.channel, e.minor)
}

func (e *noVersionForClusterMinorError) Is(target error) bool {
	return target == ErrNoVersionForClusterMinor
}

// ResolveVersionForChannel returns the GKE version string for channelName that matches
// the minor version of clusterVersion and is not newer than clusterVersion, since GKE
// never runs nodes ahead of the control plane. channelName is normalised to uppercase.
//
// Algorithm (proposal/0002 §Version Resolution Algorithm, capped at the control plane):
//
//	Step 1: if defaultVersion minor == clusterVersion minor and defaultVersion <= clusterVersion → return defaultVersion.
//	Step 2: filter validVersions by minor and <= clusterVersion; return the highest.
//	Step 3: if clusterVersion is a GKE version string → return clusterVersion.
//	Step 4: no match → return an error (no silent fallback).
func ResolveVersionForChannel(sc *containerv1.ServerConfig, channelName, clusterVersion string) (string, error) {
	channelName = strings.ToUpper(channelName)

	ch := findChannelConfig(sc, channelName)
	if ch == nil {
		return "", fmt.Errorf("channel %s not found in getServerConfig response", channelName)
	}

	clusterMinor, err := extractMinorVersion(clusterVersion)
	if err != nil {
		return "", fmt.Errorf("parsing cluster version %q: %w", clusterVersion, err)
	}

	// Step 1: defaultVersion minor matches.
	if ch.DefaultVersion != "" {
		if m, err := extractMinorVersion(ch.DefaultVersion); err == nil && m == clusterMinor && notNewerThan(ch.DefaultVersion, clusterVersion) {
			return ch.DefaultVersion, nil
		}
	}

	// Step 2: highest validVersion matching clusterMinor, capped at the control plane.
	capped := lo.Filter(ch.ValidVersions, func(v string, _ int) bool { return notNewerThan(v, clusterVersion) })
	if v := highestVersionForMinor(capped, clusterMinor); v != "" {
		return v, nil
	}

	// Step 3: GKE publishes node images for every control-plane version.
	if _, ok := gkeBuild(clusterVersion); ok {
		return strings.TrimPrefix(clusterVersion, "v"), nil
	}

	return "", &noVersionForClusterMinorError{channel: channelName, minor: clusterMinor}
}

func findChannelConfig(sc *containerv1.ServerConfig, channelName string) *containerv1.ReleaseChannelConfig {
	for _, c := range sc.Channels {
		if c.Channel == channelName {
			return c
		}
	}
	return nil
}

// highestVersionForMinor returns the semver-highest entry in versions whose major.minor
// equals minor, or "" if no match is found.
func highestVersionForMinor(versions []string, minor string) string {
	var candidates []string
	for _, v := range versions {
		if m, err := extractMinorVersion(v); err == nil && m == minor {
			candidates = append(candidates, v)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	sort.Slice(candidates, func(i, j int) bool {
		order, err := compareGKEVersions(candidates[i], candidates[j])
		if err != nil {
			return candidates[i] > candidates[j]
		}
		return order > 0
	})
	return candidates[0]
}

// notNewerThan reports whether version is at or below ceiling. Unparseable versions are not capped.
func notNewerThan(version, ceiling string) bool {
	order, err := compareGKEVersions(version, ceiling)
	return err != nil || order <= 0
}

// compareGKEVersions orders versions by Kubernetes semver, then by GKE build number when both carry one.
func compareGKEVersions(a, b string) (int, error) {
	va, err := k8sversion.ParseGeneric(a)
	if err != nil {
		return 0, err
	}
	semver, err := va.Compare(b)
	if err != nil || semver != 0 {
		return semver, err
	}
	buildA, okA := gkeBuild(a)
	buildB, okB := gkeBuild(b)
	if !okA || !okB {
		return 0, nil
	}
	return cmp.Compare(buildA, buildB), nil
}

// gkeBuild returns the build number of a GKE version, 1796000 for "v1.35.8-gke.1796000".
func gkeBuild(v string) (int64, bool) {
	_, buildStr, found := strings.Cut(v, "-gke.")
	if !found {
		return 0, false
	}
	build, err := strconv.ParseInt(buildStr, 10, 64)
	return build, err == nil
}

// extractMinorVersion returns "major.minor" from a version string.
// It uses k8sversion.ParseGeneric so that "v1.34.7" and "1.34.6-gke.1068000"
// both normalise to "1.34".
func extractMinorVersion(v string) (string, error) {
	parsed, err := k8sversion.ParseGeneric(v)
	if err != nil {
		return "", fmt.Errorf("cannot parse version %q: %w", v, err)
	}
	return fmt.Sprintf("%d.%d", parsed.Major(), parsed.Minor()), nil
}
