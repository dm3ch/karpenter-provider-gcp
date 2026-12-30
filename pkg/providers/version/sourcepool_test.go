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
	"errors"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
)

// Versions from issue #882: a 1.35 control plane with its bootstrap pool still on 1.34.
const (
	controlPlaneVersion = "v1.35.9-gke.1673001"
	poolKubeEnv         = "FEATURE_GATES: RotateKubeletServerCertificate=true,GracefulNodeShutdown=true,ExecProbeTimeout=false\n" +
		"KUBELET_ARGS: --v=2 --cloud-provider=external\n" +
		"KUBELET_VERSION: v1.34.9-gke.1322001\n"
)

type fakeTemplates struct {
	kubeEnv string
	err     error
}

func (f fakeTemplates) GetSourceTemplateMetadata(context.Context) (*compute.Metadata, error) {
	return &compute.Metadata{Items: []*compute.MetadataItems{{Key: "kube-env", Value: lo.ToPtr(f.kubeEnv)}}}, f.err
}

type fakeControlPlane struct{}

func (fakeControlPlane) Get(context.Context) (string, error) { return controlPlaneVersion, nil }

func TestSourcePoolProviderReturnsPoolVersionNotControlPlane(t *testing.T) {
	got, err := NewSourcePoolProvider(fakeTemplates{kubeEnv: poolKubeEnv}, fakeControlPlane{}).Get(context.Background())
	require.NoError(t, err)
	require.Equal(t, "v1.34.9-gke.1322001", got)
}

func TestSourcePoolProviderUsesControlPlaneWhenTemplateHasNoKubeletVersion(t *testing.T) {
	kubeEnv := "FEATURE_GATES: RotateKubeletServerCertificate=true\n"
	got, err := NewSourcePoolProvider(fakeTemplates{kubeEnv: kubeEnv}, fakeControlPlane{}).Get(context.Background())
	require.NoError(t, err)
	require.Equal(t, controlPlaneVersion, got)
}

// A transient template read failure must not answer with the control plane's version:
// alternating between the two would change the selected image and drift running nodes.
func TestSourcePoolProviderReturnsTemplateReadErrorInsteadOfControlPlaneVersion(t *testing.T) {
	readErr := errors.New("bootstrap source pool not yet discovered")
	got, err := NewSourcePoolProvider(fakeTemplates{err: readErr}, fakeControlPlane{}).Get(context.Background())
	require.ErrorIs(t, err, readErr)
	require.Empty(t, got)
}
