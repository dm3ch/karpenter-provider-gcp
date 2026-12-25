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

package capacity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/instancetype"
)

type recordingProvider struct {
	instancetype.Provider
	recorded []string
	err      error
}

func (p *recordingProvider) UpdateInstanceTypeCapacityFromNode(_ context.Context, node *corev1.Node, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.GCENodeClass) error {
	p.recorded = append(p.recorded, node.Name+"/"+nodeClaim.Name+"/"+nodeClass.Name)
	return p.err
}

type fakeKubeClient struct {
	client.Client
	nodeClaims []karpv1.NodeClaim
	nodeClass  *v1alpha1.GCENodeClass
}

func (c *fakeKubeClient) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	list.(*karpv1.NodeClaimList).Items = c.nodeClaims
	return nil
}

func (c *fakeKubeClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if c.nodeClass == nil || c.nodeClass.Name != key.Name {
		return errors.NewNotFound(schema.GroupResource{Group: apis.Group, Resource: "gcenodeclasses"}, key.Name)
	}
	c.nodeClass.DeepCopyInto(obj.(*v1alpha1.GCENodeClass))
	return nil
}

func TestReconcile(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}, Spec: corev1.NodeSpec{ProviderID: "gce://p/z/node"}}
	nodeClass := &v1alpha1.GCENodeClass{ObjectMeta: metav1.ObjectMeta{Name: "class"}}
	nodeClaim := func(ref *karpv1.NodeClassReference) []karpv1.NodeClaim {
		return []karpv1.NodeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "claim"}, Spec: karpv1.NodeClaimSpec{NodeClassRef: ref}}}
	}
	ref := &karpv1.NodeClassReference{Group: apis.Group, Kind: "GCENodeClass", Name: "class"}
	other := &karpv1.NodeClassReference{Group: "karpenter.test.sh", Kind: "TestNodeClass", Name: "class"}

	tests := []struct {
		name       string
		kubeClient *fakeKubeClient
		want       []string
	}{
		{"records a node with a claim and class", &fakeKubeClient{nodeClaims: nodeClaim(ref), nodeClass: nodeClass}, []string{"node/claim/class"}},
		{"ignores a node without a claim", &fakeKubeClient{nodeClass: nodeClass}, nil},
		{"ignores a missing class", &fakeKubeClient{nodeClaims: nodeClaim(ref)}, nil},
		{"ignores another provider's class", &fakeKubeClient{nodeClaims: nodeClaim(other), nodeClass: nodeClass}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider := &recordingProvider{}

			_, err := NewController(tc.kubeClient, provider).Reconcile(context.Background(), node)

			require.NoError(t, err)
			require.Equal(t, tc.want, provider.recorded)
		})
	}
}

func TestReconcileReturnsProviderError(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}, Spec: corev1.NodeSpec{ProviderID: "gce://p/z/node"}}
	kubeClient := &fakeKubeClient{
		nodeClaims: []karpv1.NodeClaim{{Spec: karpv1.NodeClaimSpec{NodeClassRef: &karpv1.NodeClassReference{Group: apis.Group, Kind: "GCENodeClass", Name: "class"}}}},
		nodeClass:  &v1alpha1.GCENodeClass{ObjectMeta: metav1.ObjectMeta{Name: "class"}},
	}
	provider := &recordingProvider{err: context.DeadlineExceeded}

	_, err := NewController(kubeClient, provider).Reconcile(context.Background(), node)

	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestCapacityPredicate(t *testing.T) {
	node := func(registered bool, memory string) *corev1.Node {
		n := &corev1.Node{}
		if registered {
			n.Labels = map[string]string{karpv1.NodeRegisteredLabelKey: "true"}
		}
		if memory != "" {
			n.Status.Capacity = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(memory)}
		}
		return n
	}
	p := capacityPredicate()

	require.True(t, p.Create(event.CreateEvent{Object: node(true, "1Gi")}))
	require.False(t, p.Create(event.CreateEvent{Object: node(false, "1Gi")}))
	require.False(t, p.Create(event.CreateEvent{Object: node(true, "")}))
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: node(false, "1Gi"), ObjectNew: node(true, "1Gi")}))
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: node(true, ""), ObjectNew: node(true, "1Gi")}))
	require.False(t, p.Update(event.UpdateEvent{ObjectOld: node(true, "1Gi"), ObjectNew: node(true, "1Gi")}))
	require.False(t, p.Delete(event.DeleteEvent{Object: node(true, "1Gi")}))
}
