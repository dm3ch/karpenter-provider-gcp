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

package provisioning

import (
	"context"
	"fmt"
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

// A node's real memory capacity replaces the VM_MEMORY_OVERHEAD_PERCENT estimate for
// later launches of the same instance type and boot image. Another spec running
// against the same controller may already have taught it this pair, so the specs
// assert the end state and not that the first NodeClaim carried the estimate.
//
// The cache is shared by NodeClasses that use the same image, so the two NodePools
// share one GCENodeClass.
//
// The controller records a node's memory asynchronously and nothing outside it
// shows when it has done so. A NodeClaim that still carries the estimate is
// therefore discarded and launched again, in a fresh NodePool, up to
// maxSecondLaunchAttempts times, and the spec fails only if every attempt does.
const maxSecondLaunchAttempts = 3

var _ = DescribeTable("Discovered memory capacity", Label("suite:provisioning"),
	func(ctx SpecContext, imageFamily string) {
		prefix := environment.TestPrefix(karpv1.ArchitectureAmd64, karpv1.CapacityTypeOnDemand, "memcap")
		suffix := environment.UniqueSuffix()
		className := prefix + "-" + suffix
		first := className + "-a"
		tc := environment.TestCase{
			CapacityType:  karpv1.CapacityTypeOnDemand,
			Arch:          karpv1.ArchitectureAmd64,
			Families:      []string{"n2"},
			InstanceTypes: []string{"n2-standard-2"},
			ImageFamily:   imageFamily,
		}

		initialNodes := env.AllNodeNames(ctx)
		var nodeNames []string
		pools := []string{first}
		DeferCleanup(func(ctx context.Context) {
			for _, name := range pools {
				env.DeleteDeployment(ctx, name)
				env.DeleteNodePool(ctx, name)
			}
			env.DeleteNodeClass(ctx, className)
			for _, nodeName := range nodeNames {
				Expect(env.WaitForNodeRemoval(ctx, nodeName)).To(Succeed())
			}
		})

		env.CreateNodeClass(ctx, className, imageFamily)
		env.WaitForNodeClassReady(ctx, className)

		// The first node registers and reports its real memory.
		env.CreateNodePool(ctx, first, className, tc)
		env.WaitForNodePoolReady(ctx, first)
		env.CreateDeployment(ctx, first, first, first, tc.Arch)
		env.WaitForNodeClaimLaunched(ctx, first)
		pod := env.WaitForRunningPod(ctx, first)
		Expect(pod.Spec.NodeName).NotTo(BeEmpty())
		node, err := env.KubeClient.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		nodeNames = append(nodeNames, node.Name)
		_, existedBefore := initialNodes[node.Name]
		Expect(existedBefore).To(BeFalse(), "expected a newly provisioned node, got a pre-existing one")
		Expect(node.Labels[karpv1.NodeRegisteredLabelKey]).To(Equal("true"))
		reported := node.Status.Capacity[corev1.ResourceMemory]
		Expect(reported.IsZero()).To(BeFalse(), "node %s reports no memory capacity", node.Name)
		firstClaim, err := env.GetNodeClaimForNode(ctx, node.Name)
		Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("[memcap] node=%s reported=%s first NodeClaim capacity=%s\n",
			node.Name, reported.String(), nodeClaimMemory(firstClaim))

		// A NodeClaim of the same instance type and image launched afterwards advertises
		// what the first node reported. The estimate is several hundred MiB away from it.
		var second string
		for attempt := 1; ; attempt++ {
			second = fmt.Sprintf("%s-b%d", className, attempt)
			pools = append(pools, second)
			env.CreateNodePool(ctx, second, className, tc)
			env.WaitForNodePoolReady(ctx, second)
			env.CreateDeployment(ctx, second, second, second, tc.Arch)

			advertised := waitForNodeClaimMemory(ctx, second)
			if reportsMemory(advertised, reported) {
				break
			}
			Expect(attempt).To(BeNumerically("<", maxSecondLaunchAttempts),
				"NodeClaim advertises %s after %d launches, not the %s the first node reported",
				advertised.String(), attempt, reported.String())
			GinkgoWriter.Printf("[memcap] attempt %d: NodeClaim advertises %s, not %s; discovery may not have run yet, launching again\n",
				attempt, advertised.String(), reported.String())
			env.DeleteDeployment(ctx, second)
			env.DeleteNodePool(ctx, second)
			Eventually(func(g Gomega) {
				claims, err := env.ListNodeClaimsForPool(ctx, second)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(claims).To(BeEmpty(), "NodeClaims of NodePool %s still exist", second)
			}).WithTimeout(environment.NodeCleanupTimeout).WithPolling(environment.DefaultPollInterval).Should(Succeed())
		}

		env.WaitForNodeClaimLaunched(ctx, second)
		pod = env.WaitForRunningPod(ctx, second)
		Expect(pod.Spec.NodeName).NotTo(BeEmpty())
		nodeNames = append(nodeNames, pod.Spec.NodeName)
	},
	Entry("COS", gcpv1alpha1.ImageFamilyContainerOptimizedOS, SpecTimeout(25*time.Minute)),
	Entry("Ubuntu", gcpv1alpha1.ImageFamilyUbuntu, SpecTimeout(25*time.Minute)),
)

// waitForNodeClaimMemory returns status.capacity.memory of the first NodeClaim of
// nodePool, waiting for it to exist and carry one.
func waitForNodeClaimMemory(ctx context.Context, nodePool string) resource.Quantity {
	var memory resource.Quantity
	Eventually(func(g Gomega) {
		claims, err := env.ListNodeClaimsForPool(ctx, nodePool)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(claims).NotTo(BeEmpty(), "no NodeClaim for NodePool %s yet", nodePool)
		value := nodeClaimMemory(&claims[0])
		g.Expect(value).NotTo(BeEmpty(), "NodeClaim %s has no memory capacity yet", claims[0].GetName())
		memory = resource.MustParse(value)
	}).WithTimeout(environment.NodeClaimLaunchTimeout).WithPolling(environment.DefaultPollInterval).Should(Succeed())
	return memory
}

// reportsMemory reports whether advertised is what a node reported. Nodes of one
// type and image differ by a few KiB, and the smallest report wins, so it may be
// slightly below reported but not above it.
func reportsMemory(advertised, reported resource.Quantity) bool {
	lowest := reported.DeepCopy()
	lowest.Sub(resource.MustParse("1Mi"))
	return advertised.Cmp(reported) <= 0 && advertised.Cmp(lowest) >= 0
}

// nodeClaimMemory returns status.capacity.memory of a NodeClaim, or "" if unset.
func nodeClaimMemory(claim *unstructured.Unstructured) string {
	memory, _, _ := unstructured.NestedString(claim.Object, "status", "capacity", "memory")
	return memory
}
