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
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"
)

const (
	crictlRoot = "https://storage.googleapis.com/gke-release/cri-tools/"
	// unpublishedTTL bounds how long a build that GKE has not published is assumed to
	// stay unpublished, so that a late publication is picked up without a restart.
	unpublishedTTL = 5 * time.Minute
)

// ErrCrictlNotPublished means the crictl build is not in the public GKE release
// bucket. GKE node pool templates can name a build before it is published; only a
// boot image that preloaded the exact file can install it then.
var ErrCrictlNotPublished = errors.New("crictl build is not published")

// crictlURLPattern matches the remoteURL of a crictl installable as GKE renders it.
var crictlURLPattern = regexp.MustCompile(`^` + regexp.QuoteMeta(crictlRoot) +
	`(v[1-9][0-9]*\.[0-9]+\.[0-9]+-gke\.[0-9]+)/crictl-(v[1-9][0-9]*\.[0-9]+\.[0-9]+-gke\.[0-9]+)-linux-(amd64|arm64)\.tar\.gz$`)

var crictlVersionPattern = regexp.MustCompile(`^v[1-9][0-9]*\.[0-9]+\.[0-9]+-gke\.[0-9]+$`)

// CrictlBuild is a published crictl archive and the SHA-512 of its bytes.
type CrictlBuild struct {
	URL    string
	SHA512 string
}

// ParseCrictlURL returns the GKE crictl version and architecture that a
// crictl installable's remoteURL names. It reports false for any other layout.
func ParseCrictlURL(remoteURL string) (version, arch string, ok bool) {
	match := crictlURLPattern.FindStringSubmatch(remoteURL)
	if match == nil || match[1] != match[2] {
		return "", "", false
	}
	return match[1], match[3], true
}

// Crictl looks up the SHA-512 sidecar GKE publishes next to a crictl archive.
// Successful lookups are cached for good, since a published build does not change.
// A build that is not published is remembered for unpublishedTTL; any other failure
// is returned and not remembered, so the caller can retry.
func (p *DefaultProvider) Crictl(ctx context.Context, version, arch string) (CrictlBuild, error) {
	if !crictlVersionPattern.MatchString(version) {
		return CrictlBuild{}, fmt.Errorf("invalid GKE crictl version %q", version)
	}
	if arch != "amd64" && arch != "arm64" {
		return CrictlBuild{}, fmt.Errorf("unsupported crictl architecture %q", arch)
	}
	key := "crictl/" + version + "/" + arch
	if cached, ok := p.cache.Get(key); ok {
		return cached.(CrictlBuild), nil
	}
	if _, ok := p.unpublished.Get(key); ok {
		return CrictlBuild{}, fmt.Errorf("%w: %s linux/%s", ErrCrictlNotPublished, version, arch)
	}
	result := p.requests.DoChan(key, func() (any, error) {
		if cached, ok := p.cache.Get(key); ok {
			return cached.(CrictlBuild), nil
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lookupTimeout)
		defer cancel()
		return p.lookupCrictl(ctx, key, version, arch)
	})
	select {
	case <-ctx.Done():
		return CrictlBuild{}, ctx.Err()
	case response := <-result:
		if response.Err != nil {
			return CrictlBuild{}, response.Err
		}
		return response.Val.(CrictlBuild), nil
	}
}

func (p *DefaultProvider) lookupCrictl(ctx context.Context, key, version, arch string) (CrictlBuild, error) {
	url := crictlRoot + version + "/crictl-" + version + "-linux-" + arch + ".tar.gz"
	hash, err := p.hash(ctx, url)
	var status *statusError
	if errors.As(err, &status) && status.code == http.StatusNotFound {
		p.unpublished.Set(key, true, unpublishedTTL)
		return CrictlBuild{}, fmt.Errorf("%w: %s linux/%s", ErrCrictlNotPublished, version, arch)
	}
	if err != nil {
		return CrictlBuild{}, err
	}
	build := CrictlBuild{URL: url, SHA512: hash}
	p.cache.Add(key, build)
	return build, nil
}
