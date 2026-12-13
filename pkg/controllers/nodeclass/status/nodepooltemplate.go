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
	"time"

	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/nodepooltemplate"
)

const nodePoolTemplateRetryInterval = 15 * time.Second

type NodePoolTemplate struct {
	provider nodepooltemplate.Provider
}

func (n *NodePoolTemplate) Reconcile(ctx context.Context, nodeClass *v1alpha1.GCENodeClass) (reconcile.Result, error) {
	if _, err := n.provider.SyncStatus(ctx); err != nil {
		nodeClass.StatusConditions().SetFalse(v1alpha1.ConditionTypeNodePoolTemplateReady, "NodePoolTemplateNotReady", imageConditionMessage(err))
		return reconcile.Result{RequeueAfter: nodePoolTemplateRetryInterval}, nil
	}
	nodeClass.StatusConditions().SetTrue(v1alpha1.ConditionTypeNodePoolTemplateReady)
	return reconcile.Result{}, nil
}
