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

package bootstrap

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const crictlBase = "https://storage.googleapis.com/gke-release/cri-tools/v1.37.0-gke.7/crictl-v1.37.0-gke.7-linux-"

// crictlClient serves the sha512 sidecars of the objects, answers 404 for any
// other object and the given status for every request when status is not zero.
func crictlClient(t *testing.T, sidecars map[string]string, status int, requests *[]string) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		url := request.URL.String()
		*requests = append(*requests, url)
		code, body := http.StatusNotFound, "not found"
		if sidecar, ok := sidecars[url]; ok {
			code, body = http.StatusOK, sidecar
		}
		if status != 0 {
			code, body = status, "fixture failure"
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})}
}

func TestCrictlReturnsThePublishedBuildOfTheArchitectureAndCachesIt(t *testing.T) {
	amd64, arm64 := strings.Repeat("a", 128), strings.Repeat("b", 128)
	var requests []string
	provider := NewDefaultProvider(crictlClient(t, map[string]string{
		crictlBase + "amd64.tar.gz.sha512": amd64 + "\n",
		crictlBase + "arm64.tar.gz.sha512": arm64,
	}, 0, &requests))

	for range 2 {
		build, err := provider.Crictl(context.Background(), "v1.37.0-gke.7", "arm64")
		require.NoError(t, err)
		require.Equal(t, CrictlBuild{URL: crictlBase + "arm64.tar.gz", SHA512: arm64}, build)
	}
	build, err := provider.Crictl(context.Background(), "v1.37.0-gke.7", "amd64")
	require.NoError(t, err)
	require.Equal(t, CrictlBuild{URL: crictlBase + "amd64.tar.gz", SHA512: amd64}, build)
	require.Len(t, requests, 2, "a published build is looked up once per architecture")
}

func TestCrictlReportsAnUnpublishedBuildAndRemembersItBriefly(t *testing.T) {
	var requests []string
	provider := NewDefaultProvider(crictlClient(t, nil, 0, &requests))

	for range 2 {
		_, err := provider.Crictl(context.Background(), "v1.37.0-gke.7", "arm64")
		require.ErrorIs(t, err, ErrCrictlNotPublished)
	}
	require.Len(t, requests, 1)
}

// Anything but a clean 404 says nothing about publication, so the lookup is
// retried by the next call instead of being taken for an unpublished build.
func TestCrictlFailuresOtherThanNotFoundAreRetried(t *testing.T) {
	for name, tc := range map[string]struct {
		status   int
		sidecars map[string]string
	}{
		"server error":      {status: http.StatusInternalServerError},
		"forbidden":         {status: http.StatusForbidden},
		"malformed sidecar": {sidecars: map[string]string{crictlBase + "arm64.tar.gz.sha512": "not a digest"}},
	} {
		t.Run(name, func(t *testing.T) {
			var requests []string
			provider := NewDefaultProvider(crictlClient(t, tc.sidecars, tc.status, &requests))

			for range 2 {
				_, err := provider.Crictl(context.Background(), "v1.37.0-gke.7", "arm64")
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrCrictlNotPublished)
			}
			require.Len(t, requests, 2)
		})
	}
}

func TestCrictlRejectsUntrustedVersionOrArchitectureBeforeHTTP(t *testing.T) {
	var requests []string
	provider := NewDefaultProvider(crictlClient(t, nil, 0, &requests))

	for _, tc := range []struct{ version, arch string }{
		{"v1.37.0-gke.7/../../x", "amd64"},
		{"1.37.0-gke.7", "amd64"},
		{"v1.37.0", "amd64"},
		{"v1.37.0-gke.7", "ppc64le"},
	} {
		_, err := provider.Crictl(context.Background(), tc.version, tc.arch)
		require.Error(t, err, "%+v", tc)
	}
	require.Empty(t, requests)
}

func TestParseCrictlURL(t *testing.T) {
	for name, tc := range map[string]struct {
		url         string
		wantVersion string
		wantArch    string
		wantOK      bool
	}{
		"amd64":                                {url: crictlBase + "amd64.tar.gz", wantVersion: "v1.37.0-gke.7", wantArch: "amd64", wantOK: true},
		"arm64":                                {url: crictlBase + "arm64.tar.gz", wantVersion: "v1.37.0-gke.7", wantArch: "arm64", wantOK: true},
		"directory and file differ in version": {url: strings.Replace(crictlBase+"arm64.tar.gz", "crictl-v1.37.0-gke.7", "crictl-v1.37.0-gke.5", 1)},
		"another host":                         {url: strings.Replace(crictlBase+"arm64.tar.gz", "storage.googleapis.com", "example.com", 1)},
		"another bucket":                       {url: strings.Replace(crictlBase+"arm64.tar.gz", "gke-release", "other", 1)},
		"another architecture":                 {url: crictlBase + "riscv64.tar.gz"},
		"another file type":                    {url: crictlBase + "arm64.zip"},
		"a query":                              {url: crictlBase + "arm64.tar.gz?x=1"},
		"empty":                                {},
	} {
		t.Run(name, func(t *testing.T) {
			version, arch, ok := ParseCrictlURL(tc.url)
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.wantVersion, version)
			require.Equal(t, tc.wantArch, arch)
		})
	}
}
