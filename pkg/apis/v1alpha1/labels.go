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

package v1alpha1

import (
	"fmt"
	"regexp"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	coreapis "sigs.k8s.io/karpenter/pkg/apis"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/disktype"
)

func init() {
	karpv1.RestrictedLabelDomains = karpv1.RestrictedLabelDomains.Insert(RestrictedLabelDomains...)
	karpv1.WellKnownLabels = karpv1.WellKnownLabels.Insert(
		LabelInstanceFamily,
		LabelInstanceShape,
		LabelInstanceGeneration,
		LabelInstanceSize,
		LabelInstanceCPU,
		LabelInstanceMemory,
		LabelInstanceBareMetal,
		LabelInstanceGPUName,
		LabelInstanceGPUManufacturer,
		LabelInstanceGPUCount,
		LabelInstanceGPUMemory,
		LabelInstanceLocalSsdCount,
		LabelTopologyZoneID,
		corev1.LabelWindowsBuild,
		LabelGKEReadinessCalicoReady,
		LabelGKEReadinessMetadataServerEnabled,
		LabelGKEReadinessMasqAgentReady,
		LabelGKEReadinessNetdReady,
		LabelGKEReadinessNodeLocalDNSReady,
		LabelGKEAccelerator,
		LabelGKEProvisioning,
		LabelGKESpot,
		LabelGKECPUScalingLevel,
		LabelGKEGPUSharingStrategy,
		LabelGKEMaxSharedClientsPerGPU,
	)
	karpv1.WellKnownLabels = karpv1.WellKnownLabels.Insert(disktype.AllLabels()...)
}

var (
	TerminationFinalizer   = apis.Group + "/termination"
	GCPToKubeArchitectures = map[string]string{
		"x86_64": karpv1.ArchitectureAmd64,
		"arm64":  karpv1.ArchitectureArm64,
	}
	WellKnownArchitectures = sets.NewString(
		karpv1.ArchitectureAmd64,
		karpv1.ArchitectureArm64,
	)
	RestrictedLabelDomains = []string{
		apis.Group,
	}
	RestrictedTagPatterns = []*regexp.Regexp{
		// Adheres to cluster name pattern matching as specified in the API spec
		regexp.MustCompile(`^kubernetes\.io/cluster/[0-9A-Za-z][A-Za-z0-9\-_]*$`),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(karpv1.NodePoolLabelKey))),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(GCEClusterIDTagKey))),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(LabelNodeClass))),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(TagNodeClaim))),
	}

	ResourceNVIDIAGPU  corev1.ResourceName = "nvidia.com/gpu"
	ResourceAMDGPU     corev1.ResourceName = "amd.com/gpu"
	GCEClusterIDTagKey                     = "gce:gce-cluster-id"

	ImageFamilyUbuntu               = "Ubuntu"
	ImageFamilyUbuntu2404           = "Ubuntu2404"
	ImageFamilyUbuntu2204           = "Ubuntu2204"
	ImageFamilyContainerOptimizedOS = "ContainerOptimizedOS"
	ImageFamilyCustom               = "Custom"

	// ImageOSVersionDefault selects the Ubuntu release GKE uses by default for the cluster version.
	ImageOSVersionDefault = "default"

	ImageChannelRapid    = "rapid"
	ImageChannelRegular  = "regular"
	ImageChannelStable   = "stable"
	ImageChannelExtended = "extended"
	ImageChannelCluster  = "cluster"

	// GKE readiness-gate labels are applied by the GKE control plane after node
	// registration. System DaemonSets use these as nodeSelector to gate scheduling
	// until the node is ready for each subsystem. Registering them as well-known
	// allows Karpenter's DaemonSet overhead simulation (isDaemonPodCompatible) to
	// include these DaemonSets when sizing instance types, preventing undersizing
	// and node churn. kube-proxy is intentionally not registered or injected by
	// the provider: GKE supplies a node-owned mirror pod on Karpenter nodes, and
	// treating the DaemonSet selector as compatible would double-count or run a
	// second kube-proxy pod.
	// See https://github.com/karpenter-gcp/karpenter-provider-gcp/issues/202
	LabelGKEReadinessCalicoReady           = "projectcalico.org/ds-ready"
	LabelGKEReadinessKubeProxyReady        = "node.kubernetes.io/kube-proxy-ds-ready"
	LabelGKEReadinessMetadataServerEnabled = "iam.gke.io/gke-metadata-server-enabled"
	LabelGKEReadinessMasqAgentReady        = "node.kubernetes.io/masq-agent-ds-ready"
	LabelGKEReadinessNetdReady             = "cloud.google.com/gke-netd-ready"
	LabelGKEReadinessNodeLocalDNSReady     = "addon.gke.io/node-local-dns-ds-ready"
	LabelGKEGCFS                           = "cloud.google.com/gke-gcfs"
	LabelGKEImageStreaming                 = "cloud.google.com/gke-image-streaming"

	// GKEReadinessLabelKeys are the GKE readiness-gate label keys that Karpenter
	// preserves from the source instance template when building a provisioned node's
	// labels. GKE sets the cluster-appropriate subset on the template; the DaemonSets
	// they gate (ip-masq-agent, calico, etc.) only schedule on nodes carrying them.
	GKEReadinessLabelKeys = []string{
		LabelGKEReadinessCalicoReady,
		LabelGKEReadinessKubeProxyReady,
		LabelGKEReadinessMetadataServerEnabled,
		LabelGKEReadinessMasqAgentReady,
		LabelGKEReadinessNetdReady,
		LabelGKEReadinessNodeLocalDNSReady,
	}

	// GKEInheritedLabelKeys adds the source pool's image streaming labels to GKEReadinessLabelKeys.
	GKEInheritedLabelKeys = slices.Concat(GKEReadinessLabelKeys, []string{LabelGKEGCFS, LabelGKEImageStreaming})

	// LabelGKEProvisioning and LabelGKESpot are the labels GKE documents for
	// selecting Spot nodes. See GKEProvisioningLabels for their values.
	LabelGKEProvisioning = "cloud.google.com/gke-provisioning"
	LabelGKESpot         = "cloud.google.com/gke-spot"

	// LabelGKEAccelerator is the GPU accelerator type label required by the NVIDIA device plugin
	// DaemonSet's nodeAffinity. GKE injects it on native GPU node pools; Karpenter must inject
	// it via kube-labels so the device plugin schedules onto provisioned GPU nodes.
	LabelGKEAccelerator = "cloud.google.com/gke-accelerator"
	// LabelGKEGPUDriverVersion is the kube-labels key read by GKE's GPU driver installer DaemonSet
	// to decide which NVIDIA driver version to install. Corresponds to GCENodeClass.spec.gpuDriverVersion.
	LabelGKEGPUDriverVersion = "cloud.google.com/gke-gpu-driver-version"
	// LabelGKECPUScalingLevel is used by GKE's NVIDIA device-plugin DaemonSets to
	// select the small/medium/large plugin variant for GPU nodes.
	LabelGKECPUScalingLevel = "cloud.google.com/gke-cpu-scaling-level"
	// LabelGKEGPUSharingStrategy and LabelGKEMaxSharedClientsPerGPU are the labels GKE
	// puts on shared-GPU nodes. Workloads select on them to land on a shared GPU.
	// Corresponds to GCENodeClass.spec.gpuSharingConfig.
	LabelGKEGPUSharingStrategy     = "cloud.google.com/gke-gpu-sharing-strategy"
	LabelGKEMaxSharedClientsPerGPU = "cloud.google.com/gke-max-shared-clients-per-gpu"

	LabelNodeClass                           = apis.Group + "/gcenodeclass"
	LabelTopologyZoneID                      = "topology.k8s.gcp/zone-id"
	LabelInstanceFamily                      = apis.Group + "/instance-family"
	LabelInstanceShape                       = apis.Group + "/instance-shape"
	LabelInstanceGeneration                  = apis.Group + "/instance-generation"
	LabelInstanceSize                        = apis.Group + "/instance-size"
	LabelInstanceCPU                         = apis.Group + "/instance-cpu"
	LabelInstanceMemory                      = apis.Group + "/instance-memory"
	LabelInstanceBareMetal                   = apis.Group + "/instance-bare-metal"
	LabelInstanceGPUName                     = apis.Group + "/instance-gpu-name"
	LabelInstanceGPUManufacturer             = apis.Group + "/instance-gpu-manufacturer"
	LabelInstanceGPUCount                    = apis.Group + "/instance-gpu-count"
	LabelInstanceGPUMemory                   = apis.Group + "/instance-gpu-memory"
	LabelInstanceLocalSsdCount               = apis.Group + "/instance-local-ssd-count"
	AnnotationGCENodeClassHash               = apis.Group + "/gcenodeclass-hash"
	AnnotationClusterNameTaggedCompatability = apis.CompatibilityGroup + "/cluster-name-tagged"
	AnnotationGCENodeClassHashVersion        = apis.Group + "/gcenodeclass-hash-version"
	AnnotationInstanceTagged                 = apis.Group + "/tagged"
	// AnnotationKubeletEnrolledAt records, as RFC 3339 time, when the CSR controller
	// approved the bootstrap kubelet client certificate of a launched NodeClaim. The
	// node creation controller treats it as proof that the VM's kubelet authenticated.
	AnnotationKubeletEnrolledAt = apis.Group + "/kubelet-enrolled-at"
	// AnnotationNodeLabels records, as a sorted comma-separated key=value list, the
	// kube-labels set the provider launched the VM with, minus the registration
	// labels only core may add. CloudProvider.Create writes it once; the node
	// creation controller is its only reader. Core copies NodeClaim annotations onto
	// the Node at registration, where it is inert.
	AnnotationNodeLabels = apis.Group + "/node-labels"
	// AnnotationNodeCreatedBy marks a Node created by this provider instead of the
	// kubelet or GKE's control plane.
	AnnotationNodeCreatedBy = apis.Group + "/created-by"
	// NodeCreatedByController is the AnnotationNodeCreatedBy value for the node
	// creation controller.
	NodeCreatedByController = "nodecreation-controller"
	// AnnotationInstanceNumericID records the numeric Compute Engine instance ID of the
	// VM launched for a NodeClaim. Unlike the VM name it identifies one incarnation, so a
	// same-named replacement VM cannot be mistaken for the VM Karpenter launched.
	AnnotationInstanceNumericID = apis.Group + "/instance-numeric-id"

	TagNodeClaim = coreapis.Group + "/nodeclaim"
	TagName      = "Name"
)

// GKEProvisioningLabels returns the provisioning labels GKE sets on a node of the
// given Karpenter capacity type. GKE sets LabelGKESpot on Spot nodes only.
func GKEProvisioningLabels(capacityType string) map[string]string {
	if capacityType == karpv1.CapacityTypeSpot {
		return map[string]string{LabelGKEProvisioning: "spot", LabelGKESpot: "true"}
	}
	return map[string]string{LabelGKEProvisioning: "standard"}
}
