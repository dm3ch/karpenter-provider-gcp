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

package version

import (
	"context"
	"fmt"

	"github.com/patrickmn/go-cache"
	"google.golang.org/api/compute/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/metadata"
)

const sourcePoolVersionCacheKey = "sourcePoolVersion"

// SourceTemplateGetter returns the metadata of the bootstrap source pool's instance template.
type SourceTemplateGetter interface {
	GetSourceTemplateMetadata(ctx context.Context) (*compute.Metadata, error)
}

// SourcePoolProvider returns the Kubernetes version of the bootstrap source pool.
//
// New nodes inherit kubelet configuration, feature gates and installables from the
// source pool's instance template, and those are only valid for the pool's release.
// A pool commonly lags the control plane by a minor version while it waits to
// upgrade, and a newer kubelet can refuse the older configuration (for example a
// feature gate that the newer release locks). Following the pool keeps the image,
// the core release and the inherited configuration on one release, so nodes lag
// the control plane in the same way as the cluster's GKE node pools.
type SourcePoolProvider struct {
	cache        *cache.Cache
	templates    SourceTemplateGetter
	controlPlane Provider
}

// NewSourcePoolProvider returns a provider that reads the source pool's version from its
// instance template, and the control plane's version from controlPlane when the
// template does not name one.
func NewSourcePoolProvider(templates SourceTemplateGetter, controlPlane Provider) *SourcePoolProvider {
	return &SourcePoolProvider{
		cache:        cache.New(kubernetesVersionCacheTTL, cacheCleanupInterval),
		templates:    templates,
		controlPlane: controlPlane,
	}
}

// Get returns the source pool's KUBELET_VERSION. A failed template read is returned as
// an error rather than answered with the control plane's version: switching between the
// two on transient errors would change the selected image and drift running nodes.
func (p *SourcePoolProvider) Get(ctx context.Context) (string, error) {
	if version, ok := p.cache.Get(sourcePoolVersionCacheKey); ok {
		return version.(string), nil
	}
	source, err := p.templates.GetSourceTemplateMetadata(ctx)
	if err != nil {
		return "", fmt.Errorf("getting source pool template metadata: %w", err)
	}
	version, ok := metadata.SourceKubeletVersion(source)
	if !ok {
		log.FromContext(ctx).V(1).Info("source pool template has no KUBELET_VERSION, using the control plane version")
		return p.controlPlane.Get(ctx)
	}
	p.cache.SetDefault(sourcePoolVersionCacheKey, version)
	return version, nil
}
