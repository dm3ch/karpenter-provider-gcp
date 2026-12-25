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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	nodeutils "sigs.k8s.io/karpenter/pkg/utils/node"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/instancetype"
)

type Controller struct {
	kubeClient           client.Client
	instanceTypeProvider instancetype.Provider
}

func NewController(kubeClient client.Client, instanceTypeProvider instancetype.Provider) *Controller {
	return &Controller{
		kubeClient:           kubeClient,
		instanceTypeProvider: instanceTypeProvider,
	}
}

func (c *Controller) Reconcile(ctx context.Context, node *corev1.Node) (reconcile.Result, error) {
	ctx = injection.WithControllerName(ctx, "providers.instancetype.capacity")

	nodeClaim, err := nodeutils.NodeClaimForNode(ctx, c.kubeClient, node)
	if err != nil {
		return reconcile.Result{}, nodeutils.IgnoreDuplicateNodeClaimError(nodeutils.IgnoreNodeClaimNotFoundError(err))
	}
	ref := nodeClaim.Spec.NodeClassRef
	if ref == nil || ref.Group != apis.Group || ref.Kind != "GCENodeClass" {
		return reconcile.Result{}, nil
	}
	nodeClass := &v1alpha1.GCENodeClass{}
	if err := c.kubeClient.Get(ctx, types.NamespacedName{Name: ref.Name}, nodeClass); err != nil {
		if err := client.IgnoreNotFound(err); err != nil {
			return reconcile.Result{}, fmt.Errorf("getting nodeclass, %w", err)
		}
		return reconcile.Result{}, nil
	}
	if err := c.instanceTypeProvider.UpdateInstanceTypeCapacityFromNode(ctx, node, nodeClaim, nodeClass); err != nil {
		return reconcile.Result{}, fmt.Errorf("updating discovered capacity, %w", err)
	}
	return reconcile.Result{}, nil
}

func reportsCapacity(obj client.Object) bool {
	node, ok := obj.(*corev1.Node)
	if !ok || node.Labels[karpv1.NodeRegisteredLabelKey] != "true" {
		return false
	}
	memory := node.Status.Capacity[corev1.ResourceMemory]
	return !memory.IsZero()
}

func capacityPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return reportsCapacity(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return !reportsCapacity(e.ObjectOld) && reportsCapacity(e.ObjectNew)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named("providers.instancetype.capacity").
		For(&corev1.Node{}, builder.WithPredicates(capacityPredicate())).
		Complete(reconcile.AsReconciler(m.GetClient(), c))
}
