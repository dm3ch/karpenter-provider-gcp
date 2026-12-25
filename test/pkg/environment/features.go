/*
Copyright 2024 The CloudPilot AI Authors.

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

package environment

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var (
	vpaGVR = schema.GroupVersionResource{Group: "autoscaling.k8s.io", Version: "v1", Resource: "verticalpodautoscalers"}
	crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
)

// VPACRDName is the CustomResourceDefinition GKE installs with vertical Pod autoscaling.
const VPACRDName = "verticalpodautoscalers.autoscaling.k8s.io"

// RequireFeatureGate fails the spec unless the Karpenter controller Deployment enables the feature gate. A
// controller whose chart does not mention the gate at all predates the feature, so the spec is skipped, which keeps
// runs against older published releases meaningful. Core ignores gate names it does not know and treats a gate that
// is not set as off, so failing on a gate that exists but is off avoids waiting for behavior that cannot happen.
func (e *Environment) RequireFeatureGate(ctx context.Context, gate string) {
	dep, err := e.KubeClient.AppsV1().Deployments(KarpenterNamespace).Get(ctx, KarpenterDeployment, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "getting the Karpenter Deployment")
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, env := range c.Env {
			if env.Name != "FEATURE_GATES" {
				continue
			}
			if !strings.Contains(env.Value, gate+"=") {
				Skip(fmt.Sprintf("this controller predates the %s feature gate", gate))
			}
			Expect(strings.Contains(env.Value, gate+"=true")).To(BeTrue(),
				"%s=true must be set in FEATURE_GATES; got %q: redeploy with the matching controller.featureGates value (hack/e2e-deploy.sh sets it)", gate, env.Value)
			return
		}
	}
	Fail(fmt.Sprintf("the Karpenter Deployment has no FEATURE_GATES, so %s is off", gate))
}

// RequireCRD fails the spec unless the named CustomResourceDefinition exists, with the cluster change that adds it.
func (e *Environment) RequireCRD(ctx context.Context, name, howToEnable string) {
	_, err := e.DynamicClient.Resource(crdGVR).Get(ctx, name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "CustomResourceDefinition %s is required but missing: %s", name, howToEnable)
}

// WaitForEvent waits until an Event with the given reason exists for the named object and returns it.
// Pass an empty namespace for a cluster-scoped object.
func (e *Environment) WaitForEvent(ctx context.Context, namespace, objectName, reason string, timeout time.Duration) corev1.Event {
	var found corev1.Event
	Eventually(func(g Gomega) {
		events, err := e.KubeClient.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.name=" + objectName})
		g.Expect(err).NotTo(HaveOccurred())
		for _, event := range events.Items {
			if event.Reason == reason {
				found = event
				return
			}
		}
		g.Expect(found.Reason).To(Equal(reason), "no %q event for %s yet", reason, objectName)
	}).WithTimeout(timeout).WithPolling(DefaultPollInterval).Should(Succeed())
	return found
}

// NodePoolUID returns the UID of a NodePool, which scopes the events Karpenter records for it.
func (e *Environment) NodePoolUID(ctx context.Context, name string) types.UID {
	pool, err := e.DynamicClient.Resource(nodePoolGVR).Get(ctx, name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "getting NodePool %s", name)
	return pool.GetUID()
}

// SetNodeClassServiceAccount patches spec.serviceAccount on a GCENodeClass. Pointing it at a service account that
// does not exist makes every later launch fail with a permanent, non-capacity error.
func (e *Environment) SetNodeClassServiceAccount(ctx context.Context, name, serviceAccount string) {
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"serviceAccount": serviceAccount}})
	Expect(err).NotTo(HaveOccurred(), "marshaling serviceAccount patch for GCENodeClass %s", name)
	_, err = e.DynamicClient.Resource(gceNodeClassGVR).Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
	Expect(err).NotTo(HaveOccurred(), "patching spec.serviceAccount on GCENodeClass %s", name)
}

// CreateVPA creates a VerticalPodAutoscaler for a Deployment in the test namespace. The VPA is clamped to at least
// minCPU for the container and asks for an alternative recommender that does not exist, so the cluster's own
// recommender leaves its status to the spec. Karpenter does not predict for updateMode Off, hence Initial.
func (e *Environment) CreateVPA(ctx context.Context, name, deployment, container, minCPU string) {
	vpa := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "autoscaling.k8s.io/v1",
		"kind":       "VerticalPodAutoscaler",
		"metadata":   map[string]any{"name": name, "namespace": TestNamespace},
		"spec": map[string]any{
			"targetRef":    map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": deployment},
			"updatePolicy": map[string]any{"updateMode": "Initial"},
			"recommenders": []any{map[string]any{"name": "karpenter-e2e-static"}},
			"resourcePolicy": map[string]any{"containerPolicies": []any{map[string]any{
				"containerName":       container,
				"controlledResources": []any{"cpu"},
				"minAllowed":          map[string]any{"cpu": minCPU},
			}}},
		},
	}}
	e.DeleteVPA(ctx, name)
	_, err := e.DynamicClient.Resource(vpaGVR).Namespace(TestNamespace).Create(ctx, vpa, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "creating VerticalPodAutoscaler %s", name)
}

// SetVPARecommendation writes a recommendation for one container to the VPA's status subresource, the way a
// recommender would.
func (e *Environment) SetVPARecommendation(ctx context.Context, name, container, cpu string) {
	Eventually(func(g Gomega) {
		vpa, err := e.DynamicClient.Resource(vpaGVR).Namespace(TestNamespace).Get(ctx, name, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		resources := map[string]any{"cpu": cpu}
		g.Expect(unstructured.SetNestedField(vpa.Object, map[string]any{
			"containerRecommendations": []any{map[string]any{
				"containerName": container,
				"target":        resources,
				"lowerBound":    resources,
				"upperBound":    resources,
			}},
		}, "status", "recommendation")).To(Succeed())
		_, err = e.DynamicClient.Resource(vpaGVR).Namespace(TestNamespace).UpdateStatus(ctx, vpa, metav1.UpdateOptions{})
		g.Expect(err).NotTo(HaveOccurred())
	}).WithTimeout(time.Minute).WithPolling(DefaultPollInterval).Should(Succeed(), "writing the recommendation of VerticalPodAutoscaler %s", name)
}

// DeleteVPA deletes a VerticalPodAutoscaler from the test namespace if it exists.
func (e *Environment) DeleteVPA(ctx context.Context, name string) {
	err := e.DynamicClient.Resource(vpaGVR).Namespace(TestNamespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return
	}
	Expect(err).NotTo(HaveOccurred(), "deleting VerticalPodAutoscaler %s", name)
}
