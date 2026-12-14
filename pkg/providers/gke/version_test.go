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
	"testing"

	"github.com/stretchr/testify/require"
	containerv1 "google.golang.org/api/container/v1"
)

func makeServerConfig(channels ...*containerv1.ReleaseChannelConfig) *containerv1.ServerConfig {
	return &containerv1.ServerConfig{Channels: channels}
}

func TestResolveVersionForChannel_DefaultVersionMinorMatch(t *testing.T) {
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:        "STABLE",
		DefaultVersion: "1.34.6-gke.1068000",
		ValidVersions:  []string{"1.34.6-gke.1068000", "1.33.5-gke.900000"},
	})
	got, err := ResolveVersionForChannel(sc, "stable", "1.34.7")
	require.NoError(t, err)
	require.Equal(t, "1.34.6-gke.1068000", got)
}

func TestResolveVersionForChannel_NormalisesChannelNameToUppercase(t *testing.T) {
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:        "RAPID",
		DefaultVersion: "1.35.3-gke.1737000",
		ValidVersions:  []string{"1.35.3-gke.1737000"},
	})
	got, err := ResolveVersionForChannel(sc, "RAPID", "1.35.4")
	require.NoError(t, err)
	require.Equal(t, "1.35.3-gke.1737000", got)
}

func TestResolveVersionForChannel_FallsBackToValidVersions(t *testing.T) {
	// defaultVersion minor (1.35) doesn't match cluster minor (1.34); validVersions has two 1.34 entries.
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:        "STABLE",
		DefaultVersion: "1.35.3-gke.1389000",
		ValidVersions:  []string{"1.35.3-gke.1389000", "1.34.6-gke.1068000", "1.34.5-gke.900000"},
	})
	got, err := ResolveVersionForChannel(sc, "stable", "1.34.7")
	require.NoError(t, err)
	require.Equal(t, "1.34.6-gke.1068000", got)
}

func TestResolveVersionForChannel_SemverOrderNotLexicographic(t *testing.T) {
	// 1.34.10 > 1.34.9 semver, but "1.34.10" < "1.34.9" lexicographically.
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:        "REGULAR",
		DefaultVersion: "1.35.0-gke.100000",
		ValidVersions:  []string{"1.34.9-gke.900000", "1.34.10-gke.1000000"},
	})
	got, err := ResolveVersionForChannel(sc, "regular", "1.34.11")
	require.NoError(t, err)
	require.Equal(t, "1.34.10-gke.1000000", got)
}

func TestResolveVersionForChannel_NoMinorMatch(t *testing.T) {
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:        "STABLE",
		DefaultVersion: "1.35.3-gke.1389000",
		ValidVersions:  []string{"1.35.3-gke.1389000"},
	})
	_, err := ResolveVersionForChannel(sc, "stable", "1.34.7")
	require.Error(t, err)
	require.Contains(t, err.Error(), "channel STABLE has no valid version for cluster minor")
	require.ErrorIs(t, err, ErrNoVersionForClusterMinor)
}

func TestResolveVersionForChannel_ChannelNotFound(t *testing.T) {
	sc := makeServerConfig()
	_, err := ResolveVersionForChannel(sc, "stable", "1.34.7")
	require.NotErrorIs(t, err, ErrNoVersionForClusterMinor)
	require.Error(t, err)
	require.Contains(t, err.Error(), "channel STABLE not found in getServerConfig response")
}

func TestResolveVersionForChannel_EmptyDefaultVersionFallsToValidVersions(t *testing.T) {
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:        "EXTENDED",
		DefaultVersion: "",
		ValidVersions:  []string{"1.34.6-gke.1068000"},
	})
	got, err := ResolveVersionForChannel(sc, "extended", "1.34.7")
	require.NoError(t, err)
	require.Equal(t, "1.34.6-gke.1068000", got)
}

func TestResolveVersionForChannel_CapsAtControlPlanePatch(t *testing.T) {
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:        "REGULAR",
		DefaultVersion: "1.36.4-gke.2377000",
		ValidVersions:  []string{"1.36.4-gke.2377000", "1.35.9-gke.1673000", "1.35.8-gke.1796000", "1.35.7-gke.1500000"},
	})
	got, err := ResolveVersionForChannel(sc, "regular", "v1.35.8-gke.1796000")
	require.NoError(t, err)
	require.Equal(t, "1.35.8-gke.1796000", got)
}

func TestResolveVersionForChannel_CapsAtControlPlaneBuild(t *testing.T) {
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:        "REGULAR",
		DefaultVersion: "1.35.8-gke.1900000",
		ValidVersions:  []string{"1.35.8-gke.1900000", "1.35.8-gke.1700000"},
	})
	got, err := ResolveVersionForChannel(sc, "regular", "v1.35.8-gke.1796000")
	require.NoError(t, err)
	require.Equal(t, "1.35.8-gke.1700000", got)
}

func TestResolveVersionForChannel_FallsBackToControlPlaneVersion(t *testing.T) {
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:        "REGULAR",
		DefaultVersion: "1.36.4-gke.2377000",
		ValidVersions:  []string{"1.36.4-gke.2377000", "1.35.9-gke.1673000"},
	})
	got, err := ResolveVersionForChannel(sc, "regular", "v1.35.8-gke.1796000")
	require.NoError(t, err)
	require.Equal(t, "1.35.8-gke.1796000", got)
}

func TestResolveVersionForChannel_OrdersEligibleBuildsNumerically(t *testing.T) {
	sc := makeServerConfig(&containerv1.ReleaseChannelConfig{
		Channel:       "REGULAR",
		ValidVersions: []string{"1.35.8-gke.900000", "1.35.8-gke.1000000"},
	})
	got, err := ResolveVersionForChannel(sc, "regular", "v1.35.8-gke.1100000")
	require.NoError(t, err)
	require.Equal(t, "1.35.8-gke.1000000", got)
}
