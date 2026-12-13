/*
Copyright 2026 The Karpenter GCP Authors.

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

package status

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
)

type fakeNodePoolTemplateProvider struct {
	err error
}

func (f *fakeNodePoolTemplateProvider) Sync(context.Context) error               { return nil }
func (f *fakeNodePoolTemplateProvider) EnsureFallbackPool(context.Context) error { return nil }
func (f *fakeNodePoolTemplateProvider) SyncStatus(context.Context) (bool, error) {
	return false, f.err
}
func (f *fakeNodePoolTemplateProvider) GetSourceTemplateMetadata(context.Context) (*compute.Metadata, error) {
	return nil, nil
}

func TestNodePoolTemplateReadyAfterDiscovery(t *testing.T) {
	nodeClass := &v1alpha1.GCENodeClass{}
	reconciler := &NodePoolTemplate{provider: &fakeNodePoolTemplateProvider{}}

	result, err := reconciler.Reconcile(context.Background(), nodeClass)

	require.NoError(t, err)
	require.Zero(t, result)
	require.True(t, nodeClass.StatusConditions().Get(v1alpha1.ConditionTypeNodePoolTemplateReady).IsTrue())
}

func TestNodePoolTemplateReportsDiscoveryError(t *testing.T) {
	nodeClass := &v1alpha1.GCENodeClass{}
	reconciler := &NodePoolTemplate{provider: &fakeNodePoolTemplateProvider{
		err: fmt.Errorf(`preferred pool "bootstrap" has status "ERROR" (must be RUNNING or RUNNING_WITH_ERROR)`),
	}}

	result, err := reconciler.Reconcile(context.Background(), nodeClass)

	require.NoError(t, err)
	require.Equal(t, nodePoolTemplateRetryInterval, result.RequeueAfter)
	condition := nodeClass.StatusConditions().Get(v1alpha1.ConditionTypeNodePoolTemplateReady)
	require.True(t, condition.IsFalse())
	require.Equal(t, "NodePoolTemplateNotReady", condition.Reason)
	require.Contains(t, condition.Message, `preferred pool "bootstrap" has status "ERROR"`)
}

func TestControllerLeavesStatusUntilFirstDiscovery(t *testing.T) {
	nodeClass := &v1alpha1.GCENodeClass{}
	controllerutil.AddFinalizer(nodeClass, v1alpha1.TerminationFinalizer)
	before := nodeClass.DeepCopy()
	controller := &Controller{nodePoolTemplate: &NodePoolTemplate{provider: &fakeNodePoolTemplateProvider{}}}

	result, err := controller.Reconcile(context.Background(), nodeClass)

	require.NoError(t, err)
	require.Equal(t, nodePoolTemplateRetryInterval, result.RequeueAfter)
	require.Equal(t, before, nodeClass, "status must not be computed or patched before the first discovery")
}
