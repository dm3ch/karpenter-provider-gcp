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
package vpa

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	gcpv1alpha1 "github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/test/pkg/environment"
)

var env *environment.Environment
var _ = BeforeEach(func() { env = environment.Current() })

const (
	smallType = "n2-standard-2"
	largeType = "n2-standard-4"
	// container is the container name of the e2e Deployments.
	container = "inflate"
	// predictedCPU exceeds what n2-standard-2 can allocate, while the pod itself requests 100m.
	predictedCPU = "2"
)

var _ = Describe("VPA-informed node sizing", Label("suite:vpa"), func() {
	// Karpenter applies a VPA recommendation only when it re-places the pods of a node it disrupts, because those
	// pods are recreated with the recommended requests. A node that fits the pod today is therefore replaced by a
	// larger one.
	It("should size a drift replacement with the VPA recommendation", func(ctx SpecContext) {
		env.RequireFeatureGate(ctx, "PredictionEnabled")
		env.RequireCRD(ctx, environment.VPACRDName,
			"enable vertical Pod autoscaling on the cluster (vpa_enabled = true in deploy/terraform-e2e)")

		tc := environment.TestCase{
			CapacityType:  karpv1.CapacityTypeOnDemand,
			Arch:          karpv1.ArchitectureAmd64,
			Families:      []string{"n2"},
			InstanceTypes: []string{smallType, largeType},
		}
		name := environment.TestPrefix(tc.Arch, tc.CapacityType, "vpa") + "-" + environment.UniqueSuffix()

		var firstNodeName string
		DeferCleanup(func(ctx context.Context) {
			env.DeleteVPA(ctx, name)
			env.DeleteDeployment(ctx, name)
			env.DeleteNodePool(ctx, name)
			env.DeleteNodeClass(ctx, name)
			if firstNodeName != "" {
				_ = env.WaitForNodeRemoval(ctx, firstNodeName)
			}
		})

		env.CreateNodeClass(ctx, name, gcpv1alpha1.ImageFamilyContainerOptimizedOS)
		env.WaitForNodeClassReady(ctx, name)
		env.CreateNodePool(ctx, name, name, tc)
		env.WaitForNodePoolReady(ctx, name)
		env.CreateDeployment(ctx, name, name, name, tc.Arch)
		env.WaitForNodeClaimLaunched(ctx, name)
		firstPod := env.WaitForRunningPod(ctx, name)
		firstNodeName = firstPod.Spec.NodeName
		Expect(firstNodeName).NotTo(BeEmpty())
		Expect(instanceTypeOf(ctx, firstNodeName)).To(Equal(smallType),
			"the pod requests 100m CPU, so the cheapest allowed type hosts it before any recommendation")

		By("recommending more CPU than the small type can allocate")
		env.CreateVPA(ctx, name, name, container, predictedCPU)
		env.SetVPARecommendation(ctx, name, container, predictedCPU)
		env.WaitForEvent(ctx, environment.TestNamespace, name, "PredictionStored", 3*time.Minute)

		By("replacing the node through drift")
		env.AddNodeClassMetadataEntry(ctx, name, "drift-test", "triggered")
		replacementPod := env.WaitForPodOnDifferentNode(ctx, name, firstNodeName, environment.ReplacementTimeout)
		replacementNodeName := replacementPod.Spec.NodeName

		Expect(instanceTypeOf(ctx, replacementNodeName)).To(Equal(largeType),
			"the replacement must be sized for the recommended CPU, not the 100m the pod requests")
		claim, err := env.GetNodeClaimForNode(ctx, replacementNodeName)
		Expect(err).NotTo(HaveOccurred())
		requests, found, err := unstructured.NestedString(claim.Object, "spec", "resources", "requests", "cpu")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "the replacement NodeClaim records its requested CPU")
		requested := resource.MustParse(requests)
		predicted := resource.MustParse(predictedCPU)
		Expect(requested.Cmp(predicted)).To(BeNumerically(">=", 0),
			"the replacement NodeClaim requests %s CPU, less than the recommended %s", requested.String(), predicted.String())

		Expect(env.WaitForNodeRemoval(ctx, firstNodeName)).To(Succeed())
		firstNodeName = ""
	}, SpecTimeout(environment.ReplacementTimeout+environment.ProvisioningTimeout))
})

func instanceTypeOf(ctx context.Context, nodeName string) string {
	node, err := env.KubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "getting node %s", nodeName)
	return node.Labels[corev1.LabelInstanceTypeStable]
}
