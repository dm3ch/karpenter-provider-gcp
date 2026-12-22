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

package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeletconfig "k8s.io/kubelet/config/v1beta1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/yaml"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/metadata"
)

func TestValidateSourceKubeEnv(t *testing.T) {
	tests := []struct {
		name    string
		kubeEnv string
		want    string
	}{
		{
			name:    "complete",
			kubeEnv: requiredSourceKubeEnv + "KUBELET_ARGS: --v=2\n",
		},
		{
			name: "no kube-env",
			want: "missing required entries: CA_CERT, KUBERNETES_MASTER_NAME",
		},
		{
			name:    "empty value",
			kubeEnv: strings.Replace(requiredSourceKubeEnv, "CA_CERT: test-ca", "CA_CERT: ", 1),
			want:    "missing required entries: CA_CERT",
		},
		{
			name:    "empty value with blank line",
			kubeEnv: strings.Replace(requiredSourceKubeEnv, "CA_CERT: test-ca\n", "CA_CERT: \n\n", 1),
			want:    "missing required entries: CA_CERT",
		},
		{
			name:    "quoted empty value",
			kubeEnv: strings.Replace(requiredSourceKubeEnv, "CA_CERT: test-ca", `CA_CERT: ""`, 1),
			want:    "missing required entries: CA_CERT",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := &compute.Metadata{}
			if tt.kubeEnv != "" {
				source.Items = []*compute.MetadataItems{{Key: metadata.KubeEnvKey, Value: lo.ToPtr(tt.kubeEnv)}}
			}
			target, err := metadata.FromSourceTemplate(source)
			require.NoError(t, err)

			err = validateSourceKubeEnv(target)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestApplyNodeClassKubeletConfigSetsImagePullParallelism(t *testing.T) {
	config := &kubeletconfig.KubeletConfiguration{}
	serialize := false
	maxParallel := int32(4)
	overlay := &v1alpha1.KubeletConfiguration{
		SerializeImagePulls:   &serialize,
		MaxParallelImagePulls: &maxParallel,
	}

	applyNodeClassKubeletConfig(config, overlay)

	require.NotNil(t, config.SerializeImagePulls)
	require.False(t, *config.SerializeImagePulls)
	require.NotNil(t, config.MaxParallelImagePulls)
	require.Equal(t, int32(4), *config.MaxParallelImagePulls)
}

func TestApplyNodeClassKubeletConfigLeavesImagePullParallelismUnsetWhenOverlayOmitsIt(t *testing.T) {
	config := &kubeletconfig.KubeletConfiguration{}
	maxPods := int32(64)
	overlay := &v1alpha1.KubeletConfiguration{MaxPods: &maxPods}

	applyNodeClassKubeletConfig(config, overlay)

	require.Nil(t, config.SerializeImagePulls)
	require.Nil(t, config.MaxParallelImagePulls)
	require.Equal(t, int32(64), config.MaxPods)
}

func TestApplyNodeClassKubeletConfigCPUManagerPolicy(t *testing.T) {
	config := &kubeletconfig.KubeletConfiguration{CPUManagerPolicy: "none"}
	applyNodeClassKubeletConfig(config, &v1alpha1.KubeletConfiguration{CPUManagerPolicy: "static"})
	require.Equal(t, "static", config.CPUManagerPolicy)

	applyNodeClassKubeletConfig(config, &v1alpha1.KubeletConfiguration{})
	require.Equal(t, "static", config.CPUManagerPolicy, "an unset policy must keep the source template's value")
}

func TestBuildInstance_Hugepages2MMetadata(t *testing.T) {
	provider := makeProvider()
	nodeClass := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{LinuxNodeConfig: &v1alpha1.LinuxNodeConfig{
		Hugepages: &v1alpha1.HugepagesConfig{HugepageSize2m: lo.ToPtr[int32](4301)},
	}}}
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + "HUGEPAGE_1G: \"16\"\nKUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110\n",
		metadata.KubeletConfigKey: "nodeStatusUpdateFrequency: 10s\n",
	})

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), nodeClass, makeNonGPUIT(), sourceMetadata,
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-hugepages-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(nodeClass),
	)

	require.NoError(t, err)
	kubeEnv := kubeEnvFrom(t, instance)
	require.Contains(t, kubeEnv, `HUGEPAGE_2M: "4301"`)
	require.Contains(t, kubeEnv, `ENABLE_CONTAINERD_HUGETLB_CONTROLLER: "true"`)
	require.NotContains(t, kubeEnv, "HUGEPAGE_1G")
}

func TestBuildInstance_Hugepages1GMetadata(t *testing.T) {
	provider := makeProvider()
	nodeClass := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{LinuxNodeConfig: &v1alpha1.LinuxNodeConfig{
		Hugepages: &v1alpha1.HugepagesConfig{HugepageSize1g: lo.ToPtr[int32](8)},
	}}}
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + "HUGEPAGE_2M: \"256000\"\nKUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110\n",
		metadata.KubeletConfigKey: "nodeStatusUpdateFrequency: 10s\n",
	})

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), nodeClass, makeNonGPUIT(), sourceMetadata,
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-hugepages-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(nodeClass),
	)

	require.NoError(t, err)
	kubeEnv := kubeEnvFrom(t, instance)
	require.Contains(t, kubeEnv, `HUGEPAGE_1G: "8"`)
	require.Contains(t, kubeEnv, `ENABLE_CONTAINERD_HUGETLB_CONTROLLER: "true"`)
	require.NotContains(t, kubeEnv, "HUGEPAGE_2M")
}

func TestBuildInstance_HugepagesBothSizesMetadata(t *testing.T) {
	provider := makeProvider()
	nodeClass := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{LinuxNodeConfig: &v1alpha1.LinuxNodeConfig{
		Hugepages: &v1alpha1.HugepagesConfig{HugepageSize2m: lo.ToPtr[int32](512), HugepageSize1g: lo.ToPtr[int32](2)},
	}}}

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), nodeClass, makeNonGPUIT(), makeSourceMetadata("max-pods-per-node=110,max-pods=110"),
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-hugepages-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(nodeClass),
	)

	require.NoError(t, err)
	kubeEnv := kubeEnvFrom(t, instance)
	require.Contains(t, kubeEnv, `HUGEPAGE_2M: "512"`)
	require.Contains(t, kubeEnv, `HUGEPAGE_1G: "2"`)
	require.Contains(t, kubeEnv, `ENABLE_CONTAINERD_HUGETLB_CONTROLLER: "true"`)
}

func TestBuildInstance_DropsStaleSourceHugepagesMetadata(t *testing.T) {
	provider := makeProvider()
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + "HUGEPAGE_2M: \"256000\"\nHUGEPAGE_1G: \"16\"\nKUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110\n",
		metadata.KubeletConfigKey: "nodeStatusUpdateFrequency: 10s\n",
	})

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), &v1alpha1.GCENodeClass{}, makeNonGPUIT(), sourceMetadata,
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-hugepages-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(&v1alpha1.GCENodeClass{}),
	)

	require.NoError(t, err)
	require.NotContains(t, kubeEnvFrom(t, instance), "HUGEPAGE_2M")
	require.NotContains(t, kubeEnvFrom(t, instance), "HUGEPAGE_1G")
}

func swapNodeClass(swap *v1alpha1.SwapConfig) *v1alpha1.GCENodeClass {
	return &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{
		ImageFamily:     lo.ToPtr(v1alpha1.ImageFamilyContainerOptimizedOS),
		LinuxNodeConfig: &v1alpha1.LinuxNodeConfig{SwapConfig: swap},
	}}
}

func buildSwapInstanceKubeEnv(t *testing.T, nodeClass *v1alpha1.GCENodeClass, sourceKubeEnv string) string {
	t.Helper()
	return buildSwapInstance(t, nodeClass, nil, sourceKubeEnv).kubeEnv
}

type swapInstance struct {
	kubeEnv       string
	kubeletConfig string
	disks         []*compute.AttachedDisk
}

func buildSwapInstance(t *testing.T, nodeClass *v1alpha1.GCENodeClass, mt *computepb.MachineType, sourceKubeEnv string) swapInstance {
	t.Helper()
	return buildSwapInstanceFromSource(t, nodeClass, mt, sourceKubeEnv, "nodeStatusUpdateFrequency: 10s\n")
}

// buildSwapInstanceFromSource renders one instance from a source kube-env and a
// source kubelet-config, so a test can put source-pool kubelet settings where
// they really come from.
func buildSwapInstanceFromSource(t *testing.T, nodeClass *v1alpha1.GCENodeClass, mt *computepb.MachineType, sourceKubeEnv, sourceKubeletConfig string) swapInstance {
	t.Helper()
	if len(nodeClass.Status.Images) == 0 {
		nodeClass.Status.Images = bootDiskNodeClass("pd-balanced", nil, nil).Status.Images
	}
	provider := makeProvider()
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + sourceKubeEnv + "KUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110\n",
		metadata.KubeletConfigKey: sourceKubeletConfig,
	})

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), nodeClass, makeNonGPUIT(), sourceMetadata,
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-swap-test",
		karpv1.CapacityTypeOnDemand, mt, 0, "pods", testLaunchImage(nodeClass),
	)
	require.NoError(t, err)
	return swapInstance{
		kubeEnv:       kubeEnvFrom(t, instance),
		kubeletConfig: metadataValue(instance.Metadata, metadata.KubeletConfigKey),
		disks:         instance.Disks,
	}
}

func TestBuildInstance_SwapBootDiskMetadata(t *testing.T) {
	kubeEnv := buildSwapInstanceKubeEnv(t, swapNodeClass(&v1alpha1.SwapConfig{
		Enabled:         true,
		BootDiskProfile: &v1alpha1.SwapBootDiskProfile{SwapSizeGib: lo.ToPtr(int64(4))},
	}), "")

	require.Contains(t, kubeEnv, "NODE_SWAP_PROFILE: BOOT_DISK")
	require.Contains(t, kubeEnv, "NODE_SWAP_SIZE: 4GiB")
	require.Contains(t, kubeEnv, `NODE_SWAP_ENCRYPTION: "true"`)
}

// TestBuildInstance_SwapAutomaticSizeUsesRawMachineMemory protects the measured
// sizing: the automatic size comes from the machine's nominal memory, not from
// memory after VM overhead is removed.
func TestBuildInstance_SwapAutomaticSizeUsesRawMachineMemory(t *testing.T) {
	mt := &computepb.MachineType{Name: lo.ToPtr("n2-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)}

	got := buildSwapInstance(t, swapNodeClass(&v1alpha1.SwapConfig{Enabled: true}), mt, "")

	require.Contains(t, got.kubeEnv, "NODE_SWAP_SIZE: 24GiB")
	require.Contains(t, got.kubeEnv, `NODE_SWAP_ENCRYPTION: "true"`)
}

// TestBuildInstance_SwapMaterializesDefaultBootDisk checks that the swap node
// gets the boot disk the provider sizes and estimates with.
func TestBuildInstance_SwapMaterializesDefaultBootDisk(t *testing.T) {
	mt := &computepb.MachineType{Name: lo.ToPtr("n2-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)}

	got := buildSwapInstance(t, swapNodeClass(&v1alpha1.SwapConfig{Enabled: true}), mt, "")

	var bootDisks []*compute.AttachedDisk
	for _, disk := range got.disks {
		if disk.Boot {
			bootDisks = append(bootDisks, disk)
		}
	}
	require.Len(t, bootDisks, 1, "the swap node must boot from exactly one disk")
	require.Equal(t, int64(100), bootDisks[0].InitializeParams.DiskSizeGb)
	require.Contains(t, bootDisks[0].InitializeParams.DiskType, "/diskTypes/pd-standard")
	require.NotEmpty(t, bootDisks[0].InitializeParams.SourceImage)
}

func TestBuildInstance_SwapEncryptionDisabledMetadata(t *testing.T) {
	kubeEnv := buildSwapInstanceKubeEnv(t, swapNodeClass(&v1alpha1.SwapConfig{
		Enabled:          true,
		EncryptionConfig: &v1alpha1.SwapEncryptionConfig{Disabled: lo.ToPtr(true)},
		BootDiskProfile:  &v1alpha1.SwapBootDiskProfile{SwapSizeGib: lo.ToPtr(int64(1))},
	}), "")

	require.Contains(t, kubeEnv, "NODE_SWAP_SIZE: 1GiB")
	require.Contains(t, kubeEnv, `NODE_SWAP_ENCRYPTION: "false"`)
}

func TestBuildInstance_DropsStaleSourceSwapMetadata(t *testing.T) {
	const sourceSwap = "NODE_SWAP_PROFILE: DEDICATED_LOCAL_SSD\nNODE_SWAP_SIZE: 100GiB\nNODE_SWAP_ENCRYPTION: \"true\"\n" +
		"NODE_SWAP_DEDICATED_LOCAL_SSD_COUNT: \"1\"\nNODE_ZSWAP_ENABLED: \"true\"\nNODE_ZSWAP_COMPRESSOR: zstd\nNODE_ZSWAP_MAX_POOL_PERCENT: \"20\"\n"

	for name, nodeClass := range map[string]*v1alpha1.GCENodeClass{
		"no linuxNodeConfig": {},
		"swapConfig omitted": {Spec: v1alpha1.GCENodeClassSpec{LinuxNodeConfig: &v1alpha1.LinuxNodeConfig{}}},
		"swap disabled":      swapNodeClass(&v1alpha1.SwapConfig{}),
	} {
		t.Run(name, func(t *testing.T) {
			kubeEnv := buildSwapInstanceKubeEnv(t, nodeClass, sourceSwap)
			require.NotContains(t, kubeEnv, "NODE_SWAP_")
			require.NotContains(t, kubeEnv, "NODE_ZSWAP_")
		})
	}
}

func TestBuildInstance_SwapReplacesSourceSwapMetadata(t *testing.T) {
	kubeEnv := buildSwapInstanceKubeEnv(t, swapNodeClass(&v1alpha1.SwapConfig{
		Enabled:         true,
		BootDiskProfile: &v1alpha1.SwapBootDiskProfile{SwapSizeGib: lo.ToPtr(int64(2))},
	}), "NODE_SWAP_PROFILE: DEDICATED_LOCAL_SSD\nNODE_SWAP_DEDICATED_LOCAL_SSD_COUNT: \"1\"\nNODE_ZSWAP_ENABLED: \"true\"\n")

	require.Contains(t, kubeEnv, "NODE_SWAP_PROFILE: BOOT_DISK")
	require.Contains(t, kubeEnv, "NODE_SWAP_SIZE: 2GiB")
	require.NotContains(t, kubeEnv, "DEDICATED_LOCAL_SSD")
	require.NotContains(t, kubeEnv, "NODE_ZSWAP_")
}

func timeSharingNodeClass() *v1alpha1.GCENodeClass {
	return &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{GPUSharingConfig: &v1alpha1.GPUSharingConfig{
		Strategy:               v1alpha1.GPUSharingStrategyTimeSharing,
		MaxSharedClientsPerGPU: 4,
	}}}
}

func TestBuildInstance_GPUTimeSharingMetadata(t *testing.T) {
	provider := makeProvider()

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), timeSharingNodeClass(), makeGPUIT(), makeSourceMetadata("max-pods-per-node=110"),
		makeCluster("net", "subnet", "pods", false),
		"us-central1-a", "karpenter-gpu-sharing-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(timeSharingNodeClass()),
	)

	require.NoError(t, err)
	kubeEnv := kubeEnvFrom(t, instance)
	require.Contains(t, kubeEnv, "GPU_SHARING_STRATEGY: time-sharing")
	require.Contains(t, kubeEnv, `MAX_SHARED_CLIENTS_PER_GPU: "4"`)
	require.Contains(t, kubeEnv, `MAX_TIME_SHARED_CLIENTS_PER_GPU: "4"`)
	for _, labels := range []string{kubeLabelsFrom(t, instance), kubeEnv} {
		require.Contains(t, labels, "cloud.google.com/gke-gpu-sharing-strategy=time-sharing")
		require.Contains(t, labels, "cloud.google.com/gke-max-shared-clients-per-gpu=4")
	}
}

func TestBuildInstance_GPUTimeSharingIgnoredForNonGPU(t *testing.T) {
	provider := makeProvider()

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), timeSharingNodeClass(), makeNonGPUIT(), makeSourceMetadata("max-pods-per-node=110"),
		makeCluster("net", "subnet", "pods", false),
		"us-central1-a", "karpenter-gpu-sharing-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(timeSharingNodeClass()),
	)

	require.NoError(t, err)
	kubeEnv := kubeEnvFrom(t, instance)
	require.NotContains(t, kubeEnv, "GPU_SHARING_STRATEGY")
	require.NotContains(t, kubeEnv, "SHARED_CLIENTS_PER_GPU")
	require.NotContains(t, kubeLabelsFrom(t, instance), "gke-gpu-sharing-strategy")
}

func TestBuildInstance_DropsStaleSourceGPUSharingMetadata(t *testing.T) {
	provider := makeProvider()
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + "GPU_SHARING_STRATEGY: time-sharing\nMAX_SHARED_CLIENTS_PER_GPU: \"8\"\nMAX_TIME_SHARED_CLIENTS_PER_GPU: \"8\"\nKUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110\n",
		metadata.KubeletConfigKey: "nodeStatusUpdateFrequency: 10s\n",
	})

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), &v1alpha1.GCENodeClass{}, makeGPUIT(), sourceMetadata,
		makeCluster("net", "subnet", "pods", false),
		"us-central1-a", "karpenter-gpu-sharing-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(&v1alpha1.GCENodeClass{}),
	)

	require.NoError(t, err)
	kubeEnv := kubeEnvFrom(t, instance)
	require.NotContains(t, kubeEnv, "GPU_SHARING_STRATEGY")
	require.NotContains(t, kubeEnv, "SHARED_CLIENTS_PER_GPU")
}

func TestApplyNodeClassKubeletConfigSetsSwap(t *testing.T) {
	config := &kubeletconfig.KubeletConfiguration{FailSwapOn: lo.ToPtr(true)}
	overlay := &v1alpha1.KubeletConfiguration{
		FailSwapOn: lo.ToPtr(false),
		MemorySwap: &v1alpha1.MemorySwapConfiguration{SwapBehavior: "LimitedSwap"},
	}

	applyNodeClassKubeletConfig(config, overlay)

	require.NotNil(t, config.FailSwapOn)
	require.False(t, *config.FailSwapOn)
	require.Equal(t, "LimitedSwap", config.MemorySwap.SwapBehavior)
}

func TestApplyNodeClassKubeletConfigLeavesSwapUnsetWhenOverlayOmitsIt(t *testing.T) {
	config := &kubeletconfig.KubeletConfiguration{
		FailSwapOn: lo.ToPtr(true),
		MemorySwap: kubeletconfig.MemorySwapConfiguration{SwapBehavior: "NoSwap"},
	}
	overlay := &v1alpha1.KubeletConfiguration{
		MaxPods:    lo.ToPtr[int32](64),
		MemorySwap: &v1alpha1.MemorySwapConfiguration{},
	}

	applyNodeClassKubeletConfig(config, overlay)

	require.NotNil(t, config.FailSwapOn)
	require.True(t, *config.FailSwapOn, "the source template's failSwapOn must survive an overlay that omits it")
	require.Equal(t, "NoSwap", config.MemorySwap.SwapBehavior,
		"an empty memorySwap must not clear the source template's swapBehavior")
}

func TestApplyNodeClassKubeletConfigSetsSingleProcessOOMKill(t *testing.T) {
	config := &kubeletconfig.KubeletConfiguration{}
	overlay := &v1alpha1.KubeletConfiguration{SingleProcessOOMKill: lo.ToPtr(true)}

	applyNodeClassKubeletConfig(config, overlay)

	require.NotNil(t, config.SingleProcessOOMKill)
	require.True(t, *config.SingleProcessOOMKill)

	// An explicit false overrides a source template that sets it.
	config = &kubeletconfig.KubeletConfiguration{SingleProcessOOMKill: lo.ToPtr(true)}
	applyNodeClassKubeletConfig(config, &v1alpha1.KubeletConfiguration{SingleProcessOOMKill: lo.ToPtr(false)})

	require.NotNil(t, config.SingleProcessOOMKill)
	require.False(t, *config.SingleProcessOOMKill)
}

func TestApplyNodeClassKubeletConfigLeavesSingleProcessOOMKillUnsetWhenOverlayOmitsIt(t *testing.T) {
	config := &kubeletconfig.KubeletConfiguration{}
	overlay := &v1alpha1.KubeletConfiguration{MaxPods: lo.ToPtr[int32](64)}

	applyNodeClassKubeletConfig(config, overlay)

	require.Nil(t, config.SingleProcessOOMKill, "the kubelet must pick its own default when the node class omits it")
	require.Equal(t, int32(64), config.MaxPods)

	config = &kubeletconfig.KubeletConfiguration{SingleProcessOOMKill: lo.ToPtr(true)}
	applyNodeClassKubeletConfig(config, overlay)

	require.NotNil(t, config.SingleProcessOOMKill)
	require.True(t, *config.SingleProcessOOMKill, "the source template's singleProcessOOMKill must survive an overlay that omits it")
}

func TestBuildInstance_KubeletSingleProcessOOMKill(t *testing.T) {
	provider := makeProvider()
	nodeClass := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{KubeletConfiguration: &v1alpha1.KubeletConfiguration{
		SingleProcessOOMKill: lo.ToPtr(true),
	}}}
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + "KUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110\n",
		metadata.KubeletConfigKey: "nodeStatusUpdateFrequency: 10s\n",
	})

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), nodeClass, makeNonGPUIT(), sourceMetadata,
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-oom-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(nodeClass),
	)
	require.NoError(t, err)

	kubeletConfig := metadataValue(instance.Metadata, metadata.KubeletConfigKey)
	require.Contains(t, kubeletConfig, "singleProcessOOMKill: true")
	var got kubeletconfig.KubeletConfiguration
	require.NoError(t, yaml.Unmarshal([]byte(kubeletConfig), &got))
	require.NotNil(t, got.SingleProcessOOMKill)
	require.True(t, *got.SingleProcessOOMKill)
	require.Equal(t, "10s", got.NodeStatusUpdateFrequency.Duration.String(),
		"source kubelet-config entries the node class does not set must survive")
}

func TestBuildInstance_KubeletSwapConfig(t *testing.T) {
	provider := makeProvider()
	nodeClass := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{KubeletConfiguration: &v1alpha1.KubeletConfiguration{
		FailSwapOn: lo.ToPtr(false),
		MemorySwap: &v1alpha1.MemorySwapConfiguration{SwapBehavior: "LimitedSwap"},
	}}}
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + "KUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110\n",
		metadata.KubeletConfigKey: "failSwapOn: true\nnodeStatusUpdateFrequency: 10s\n",
	})

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), nodeClass, makeNonGPUIT(), sourceMetadata,
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-swap-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(nodeClass),
	)
	require.NoError(t, err)

	var got kubeletconfig.KubeletConfiguration
	require.NoError(t, yaml.Unmarshal([]byte(metadataValue(instance.Metadata, metadata.KubeletConfigKey)), &got))
	require.NotNil(t, got.FailSwapOn)
	require.False(t, *got.FailSwapOn, "the node class must override the source template's failSwapOn")
	require.Equal(t, "LimitedSwap", got.MemorySwap.SwapBehavior)
	require.Equal(t, "10s", got.NodeStatusUpdateFrequency.Duration.String(),
		"source kubelet-config entries the node class does not set must survive")
}

// The GCFSD_CACHE_SIZE_MIB values GKE 1.37 wrote into node pool templates.
func TestGCFSDCacheSizeMatchesGKENodePoolTemplates(t *testing.T) {
	for machineType, tc := range map[string]struct {
		memoryMiB int64
		want      int64
	}{
		"e2-standard-2":  {memoryMiB: 8 * 1024, want: 72},
		"e2-standard-4":  {memoryMiB: 16 * 1024, want: 104},
		"n2-standard-8":  {memoryMiB: 32 * 1024, want: 144},
		"c4-standard-16": {memoryMiB: 60 * 1024, want: 213},
		"n2-standard-16": {memoryMiB: 64 * 1024, want: 222},
	} {
		require.Equal(t, tc.want, gcfsdCacheSizeMiB(tc.memoryMiB), machineType)
	}
	require.Zero(t, gcfsdCacheSizeMiB(512), "GKE reserves nothing below 1 GiB")
}

func buildGCFSDInstanceKubeEnv(t *testing.T, sourceKubeEnv string, mt *computepb.MachineType) string {
	t.Helper()
	provider := makeProvider()
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + sourceKubeEnv + "KUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110\n",
		metadata.KubeletConfigKey: "nodeStatusUpdateFrequency: 10s\n",
	})

	instance, err := provider.buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), &v1alpha1.GCENodeClass{}, makeNonGPUIT(), sourceMetadata,
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-gcfsd-test",
		karpv1.CapacityTypeOnDemand, mt, 0, "pods", testLaunchImage(&v1alpha1.GCENodeClass{}),
	)
	require.NoError(t, err)
	return kubeEnvFrom(t, instance)
}

func TestBuildInstance_SizesGCFSDCacheForMachineType(t *testing.T) {
	kubeEnv := buildGCFSDInstanceKubeEnv(t, "GCFSD_CACHE_SIZE_MIB: \"72\"\n", &computepb.MachineType{MemoryMb: lo.ToPtr[int32](60 * 1024)})

	require.Contains(t, kubeEnv, `GCFSD_CACHE_SIZE_MIB: "213"`)
}

func TestBuildInstance_GCFSDCacheAbsentWithoutImageStreaming(t *testing.T) {
	kubeEnv := buildGCFSDInstanceKubeEnv(t, "", &computepb.MachineType{MemoryMb: lo.ToPtr[int32](60 * 1024)})

	require.NotContains(t, kubeEnv, "GCFSD_CACHE_SIZE_MIB")
}

func TestBuildInstance_KeepsSourceGCFSDCacheWithoutMachineMemory(t *testing.T) {
	kubeEnv := buildGCFSDInstanceKubeEnv(t, "GCFSD_CACHE_SIZE_MIB: \"72\"\n", nil)

	require.Contains(t, kubeEnv, `GCFSD_CACHE_SIZE_MIB: "72"`)
}

// sourcePoolInstallables has the layout of the RENDERED_INSTALLABLES kube-env
// entry in a GKE 1.37 n2-standard-2 node pool template: a single-quoted YAML
// scalar holding JSON, folded onto indented lines, with the machine-sized
// arguments on a continuation line.
const sourcePoolInstallables = `RENDERED_INSTALLABLES: '{"advanceddatapath":{"cilium-cni":{"kind":"container","run":{"ctrArgs":["--net-host"],"containerArgs":["bash","-uexc","[[
  -f /host/opt/cni/bin/cilium-cni ]] \u0026\u0026 exit 0\n\n/install-plugin.sh\n"]}}},"gke-node-internal-config":{"gke-node-internal-config":{"kind":"container","version":"v1.37.3-gke.0","run":{"ctrArgs":["--mount=type=bind,src=/,dst=/host,options=rbind","--env=EXTRA_POD_SYSCTL={\"net.ipv6.conf.all.disable_ipv6\":\"1\"}","--env=MACHINE_TYPE=n2-standard-2","--env=MEMORY_RESERVED_MB=1819","--env=NODE_CONFIG_ENABLE_PTP_KVM_TIME_SYNC=false","--privileged","--net-host"]}}}}'
`

// nodeInternalConfigArgs reads the rendered entry the way the node does, as a
// YAML scalar holding JSON, and returns the gke-node-internal-config arguments.
func nodeInternalConfigArgs(t *testing.T, instance *compute.Instance) []string {
	t.Helper()
	_, entry, ok := strings.Cut("\n"+kubeEnvFrom(t, instance), "\nRENDERED_INSTALLABLES: ")
	require.True(t, ok)
	lines := strings.Split(entry, "\n")
	end := 1
	for end < len(lines) && strings.HasPrefix(lines[end], " ") {
		end++
	}
	var kubeEnv map[string]string
	require.NoError(t, yaml.Unmarshal([]byte("RENDERED_INSTALLABLES: "+strings.Join(lines[:end], "\n")), &kubeEnv))
	var installables map[string]map[string]struct {
		Run struct {
			CtrArgs []string `json:"ctrArgs"`
		} `json:"run"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubeEnv["RENDERED_INSTALLABLES"]), &installables))
	return installables["gke-node-internal-config"]["gke-node-internal-config"].Run.CtrArgs
}

func buildInstallablesInstance(t *testing.T, installables string, nodeClass *v1alpha1.GCENodeClass, machineType, kubeReservedMemory string) *compute.Instance {
	t.Helper()
	instanceType := makeNonGPUIT()
	instanceType.Name = machineType
	instanceType.Overhead.KubeReserved = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(kubeReservedMemory)}
	sourceMetadata := computeMetadataValues(map[string]string{
		metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
		metadata.KubeEnvKey:       requiredSourceKubeEnv + installables + "KUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110\n",
		metadata.KubeletConfigKey: "kubeReserved:\n  cpu: 70m\n  memory: 1819Mi\n",
	})

	instance, err := makeProvider().buildInstance(
		context.Background(),
		spotOrOnDemandNodeClaim(), nodeClass, instanceType, sourceMetadata,
		makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
		"us-central1-a", "karpenter-installables-test",
		karpv1.CapacityTypeOnDemand, nil, 0, "pods", testLaunchImage(nodeClass),
	)
	require.NoError(t, err)
	return instance
}

// GKE sets memory.min on system.slice to MEMORY_RESERVED_MB. A node keeps
// working only when that is the kubeReserved memory of its own kubelet: the
// 1819 MiB of an 8 GiB source pool leaves a 2 GiB node with no reclaimable
// memory, and it runs out of memory before it registers.
func TestBuildInstance_SizesInstallableMemoryReservationForNode(t *testing.T) {
	for name, tc := range map[string]struct {
		nodeClass          *v1alpha1.GCENodeClass
		machineType        string
		kubeReservedMemory string
		wantReservedMiB    int64
	}{
		"machine smaller than the source pool": {
			nodeClass:          &v1alpha1.GCENodeClass{},
			machineType:        "n2-highcpu-2",
			kubeReservedMemory: "512Mi",
			wantReservedMiB:    512,
		},
		"machine larger than the source pool": {
			nodeClass:          &v1alpha1.GCENodeClass{},
			machineType:        "n2-standard-8",
			kubeReservedMemory: "3645Mi",
			wantReservedMiB:    3645,
		},
		"node class kubeReserved replaces the instance type reservation": {
			nodeClass: &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{KubeletConfiguration: &v1alpha1.KubeletConfiguration{
				KubeReserved: map[string]v1alpha1.KubeletQuantity{"memory": "1Gi"},
			}}},
			machineType:        "n2-highcpu-2",
			kubeReservedMemory: "512Mi",
			wantReservedMiB:    1024,
		},
	} {
		t.Run(name, func(t *testing.T) {
			instance := buildInstallablesInstance(t, sourcePoolInstallables, tc.nodeClass, tc.machineType, tc.kubeReservedMemory)

			// Only the two arguments change; every other byte of the entry,
			// line folding included, reaches the node as the source pool wrote it.
			want := strings.NewReplacer(
				"--env=MEMORY_RESERVED_MB=1819", fmt.Sprintf("--env=MEMORY_RESERVED_MB=%d", tc.wantReservedMiB),
				"--env=MACHINE_TYPE=n2-standard-2", "--env=MACHINE_TYPE="+tc.machineType,
			).Replace(sourcePoolInstallables)
			require.Contains(t, kubeEnvFrom(t, instance)+"\n", want)
			args := nodeInternalConfigArgs(t, instance)
			require.Contains(t, args, fmt.Sprintf("--env=MEMORY_RESERVED_MB=%d", tc.wantReservedMiB))
			require.Contains(t, args, "--env=MACHINE_TYPE="+tc.machineType)

			kubelet := decodeKubeletConfig(t, metadataValue(instance.Metadata, metadata.KubeletConfigKey))
			kubeReserved := resource.MustParse(kubelet.KubeReserved["memory"])
			require.Equal(t, tc.wantReservedMiB, kubeReserved.Value()/(1024*1024),
				"memory.min must equal the memory the kubelet withholds from pods")
		})
	}
}

// GKE versions that do not set memory.min render no MEMORY_RESERVED_MB.
func TestBuildInstance_KeepsInstallablesWithoutMachineSizedArgs(t *testing.T) {
	installables := strings.NewReplacer(
		`"--env=MACHINE_TYPE=n2-standard-2",`, "",
		`"--env=MEMORY_RESERVED_MB=1819",`, "",
	).Replace(sourcePoolInstallables)

	instance := buildInstallablesInstance(t, installables, &v1alpha1.GCENodeClass{}, "n2-highcpu-2", "512Mi")

	require.Contains(t, kubeEnvFrom(t, instance)+"\n", installables)
}

// The installable applies TPU sysctls by MACHINE_TYPE, so it names the launched
// machine also when the source pool renders no MEMORY_RESERVED_MB.
func TestBuildInstance_SetsInstallableMachineTypeWithoutMemoryReservation(t *testing.T) {
	installables := strings.Replace(sourcePoolInstallables, `"--env=MEMORY_RESERVED_MB=1819",`, "", 1)

	instance := buildInstallablesInstance(t, installables, &v1alpha1.GCENodeClass{}, "n2-highcpu-2", "512Mi")

	args := nodeInternalConfigArgs(t, instance)
	require.Contains(t, args, "--env=MACHINE_TYPE=n2-highcpu-2")
	require.NotContains(t, strings.Join(args, " "), "MEMORY_RESERVED_MB")
}

// Only the two whole arguments are rewritten. Text that contains them inside
// another argument is not theirs to size.
func TestBuildInstance_KeepsInstallableArgsThatOnlyResembleMachineSizedArgs(t *testing.T) {
	lookalikes := `"--env=MEMORY_RESERVED_MB=1819Mi","--env=MEMORY_RESERVED_MB_MAX=1819","--label=--env=MACHINE_TYPE=n2-standard-2",`
	installables := strings.Replace(sourcePoolInstallables, `"--privileged",`, lookalikes+`"--privileged",`, 1)

	instance := buildInstallablesInstance(t, installables, &v1alpha1.GCENodeClass{}, "n2-highcpu-2", "512Mi")

	require.Contains(t, kubeEnvFrom(t, instance), lookalikes)
	args := nodeInternalConfigArgs(t, instance)
	require.Contains(t, args, "--env=MEMORY_RESERVED_MB=512")
	require.Contains(t, args, "--env=MACHINE_TYPE=n2-highcpu-2")
}

// A kubeReserved memory that is not a quantity gives no size to write. Writing
// 0 would turn memory.min off, so the source pool value stays.
func TestBuildInstance_KeepsInstallableMemoryReservationWithoutKubeReservedQuantity(t *testing.T) {
	nodeClass := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{KubeletConfiguration: &v1alpha1.KubeletConfiguration{
		KubeReserved: map[string]v1alpha1.KubeletQuantity{"memory": "10%"},
	}}}

	instance := buildInstallablesInstance(t, sourcePoolInstallables, nodeClass, "n2-highcpu-2", "512Mi")

	require.Contains(t, kubeEnvFrom(t, instance), `"--env=MACHINE_TYPE=n2-highcpu-2","--env=MEMORY_RESERVED_MB=1819"`)
}

// The installable skips memory.min for a MEMORY_RESERVED_MB of 0.
func TestBuildInstance_KeepsDisabledInstallableMemoryReservation(t *testing.T) {
	installables := strings.Replace(sourcePoolInstallables, "MEMORY_RESERVED_MB=1819", "MEMORY_RESERVED_MB=0", 1)

	instance := buildInstallablesInstance(t, installables, &v1alpha1.GCENodeClass{}, "n2-highcpu-2", "512Mi")

	require.Contains(t, kubeEnvFrom(t, instance), `"--env=MACHINE_TYPE=n2-highcpu-2","--env=MEMORY_RESERVED_MB=0"`)
}

func sysctlNodeClass(sysctls map[string]v1alpha1.SysctlValue) *v1alpha1.GCENodeClass {
	return &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{LinuxNodeConfig: &v1alpha1.LinuxNodeConfig{Sysctls: sysctls}}}
}

func TestBuildInstance_SetsInstallableSysctls(t *testing.T) {
	inheritedArg := `"--env=NODE_CONFIG_SYSCTL={\"net.ipv4.tcp_rmem\":\"4096
  87380 6291456\",\"vm.max_map_count\":262144,\"vm.swappiness\":\"10\"}",`
	lookalike := `"--env=NESTED={\"args\":[\"--env=NODE_CONFIG_SYSCTL={}\"]}",`
	sysctls := map[string]v1alpha1.SysctlValue{"net.core.somaxconn": "2048", "kernel.core_pattern": "|/bin/it's", "vm.swappiness": "1"}
	for name, tc := range map[string]struct {
		installables string
		wantSysctls  map[string]any
	}{
		"source pool renders no NODE_CONFIG_SYSCTL": {
			installables: sourcePoolInstallables,
			wantSysctls:  map[string]any{"net.core.somaxconn": "2048", "kernel.core_pattern": "|/bin/it's", "vm.swappiness": "1"},
		},
		"source pool renders NODE_CONFIG_SYSCTL": {
			installables: strings.Replace(sourcePoolInstallables, `"--privileged",`, lookalike+inheritedArg+`"--privileged",`, 1),
			wantSysctls:  map[string]any{"net.core.somaxconn": "2048", "kernel.core_pattern": "|/bin/it's", "vm.swappiness": "1", "net.ipv4.tcp_rmem": "4096 87380 6291456", "vm.max_map_count": float64(262144)},
		},
		"source pool renders NODE_CONFIG_SYSCTL as the first argument": {
			installables: strings.Replace(sourcePoolInstallables, `"ctrArgs":["--mount`, `"ctrArgs":["--env=NODE_CONFIG_SYSCTL={}","--mount`, 1),
			wantSysctls:  map[string]any{"net.core.somaxconn": "2048", "kernel.core_pattern": "|/bin/it's", "vm.swappiness": "1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			instance := buildInstallablesInstance(t, tc.installables, sysctlNodeClass(sysctls), "n2-highcpu-2", "512Mi")

			args := nodeInternalConfigArgs(t, instance)
			require.Contains(t, args, "--env=MACHINE_TYPE=n2-highcpu-2")
			require.Contains(t, args, "--env=MEMORY_RESERVED_MB=512")
			var sysctlArgs []string
			for _, arg := range args {
				if value, ok := strings.CutPrefix(arg, "--env=NODE_CONFIG_SYSCTL="); ok {
					sysctlArgs = append(sysctlArgs, value)
				}
			}
			require.Len(t, sysctlArgs, 1)
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(sysctlArgs[0]), &got))
			require.Equal(t, tc.wantSysctls, got)
		})
	}
}

func TestPatchSysctlInstallableArgRejectsUnusableInstallables(t *testing.T) {
	installables := strings.TrimPrefix(strings.TrimSuffix(sourcePoolInstallables, "\n"), "RENDERED_INSTALLABLES: ")
	for name, tc := range map[string]struct {
		installables string
		wantErr      string
	}{
		"no NODE_CONFIG_SYSCTL or MACHINE_TYPE": {
			installables: strings.Replace(installables, `"--env=MACHINE_TYPE=n2-standard-2",`, "", 1),
			wantErr:      "sysctls need the NODE_CONFIG_SYSCTL or MACHINE_TYPE argument",
		},
		"NODE_CONFIG_SYSCTL that is not a JSON object": {
			installables: strings.Replace(installables, `"--privileged",`, `"--env=NODE_CONFIG_SYSCTL=[]","--privileged",`, 1),
			wantErr:      "parsing NODE_CONFIG_SYSCTL",
		},
	} {
		t.Run(name, func(t *testing.T) {
			target := metadata.NewInstanceMetadata()
			target.SetKubeEnvEntry("RENDERED_INSTALLABLES", tc.installables)

			err := patchSysctlInstallableArg(target, sysctlNodeClass(map[string]v1alpha1.SysctlValue{"vm.swappiness": "10"}))

			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// gkeShutdownKubeletConfig is the kubelet-config shutdown section GKE writes
// on node pools that enable graceful node shutdown.
const gkeShutdownKubeletConfig = "nodeStatusUpdateFrequency: 10s\nfeatureGates:\n  GracefulNodeShutdown: true\nshutdownGracePeriod: 30s\nshutdownGracePeriodCriticalPods: 15s\n"

const priorityShutdownKubeletConfig = "featureGates:\n  GracefulNodeShutdown: true\nshutdownGracePeriodByPodPriority:\n- priority: 0\n  shutdownGracePeriodSeconds: 60\n"

func TestBuildInstance_ShutdownGracePeriod(t *testing.T) {
	for name, tc := range map[string]struct {
		capacityType        string
		sourceKubeletConfig string
		sourceKubeletArgs   string
		kubelet             *v1alpha1.KubeletConfiguration
		wantGate            bool
		wantGrace           string
		wantCriticalPods    string
	}{
		"on-demand without node class values keeps graceful shutdown off": {
			capacityType: karpv1.CapacityTypeOnDemand, wantGrace: "0s", wantCriticalPods: "0s",
		},
		"on-demand ignores source pool shutdown settings": {
			capacityType: karpv1.CapacityTypeOnDemand, sourceKubeletConfig: gkeShutdownKubeletConfig,
			wantGrace: "0s", wantCriticalPods: "0s",
		},
		"on-demand ignores source shutdown settings with an unrelated overlay": {
			capacityType: karpv1.CapacityTypeOnDemand, sourceKubeletConfig: gkeShutdownKubeletConfig,
			kubelet:   &v1alpha1.KubeletConfiguration{MaxPods: lo.ToPtr[int32](64)},
			wantGrace: "0s", wantCriticalPods: "0s",
		},
		"on-demand ignores source priority based shutdown": {
			capacityType: karpv1.CapacityTypeOnDemand, sourceKubeletConfig: priorityShutdownKubeletConfig,
			wantGrace: "0s", wantCriticalPods: "0s",
		},
		"spot ignores source priority based shutdown": {
			capacityType: karpv1.CapacityTypeSpot, sourceKubeletConfig: priorityShutdownKubeletConfig,
			wantGate: true, wantGrace: "30s", wantCriticalPods: "15s",
		},
		"spot without node class values gets the spot defaults": {
			capacityType: karpv1.CapacityTypeSpot, wantGate: true, wantGrace: "30s", wantCriticalPods: "15s",
		},
		"on-demand with node class values": {
			capacityType: karpv1.CapacityTypeOnDemand,
			kubelet: &v1alpha1.KubeletConfiguration{
				ShutdownGracePeriod:             &metav1.Duration{Duration: 30 * time.Second},
				ShutdownGracePeriodCriticalPods: &metav1.Duration{Duration: 15 * time.Second},
			},
			wantGate: true, wantGrace: "30s", wantCriticalPods: "15s",
		},
		"node class values override a source CLI shutdown gate": {
			capacityType:      karpv1.CapacityTypeOnDemand,
			sourceKubeletArgs: "--feature-gates=GracefulNodeShutdown=false,NodeSwap=true",
			kubelet: &v1alpha1.KubeletConfiguration{
				ShutdownGracePeriod:             &metav1.Duration{Duration: 30 * time.Second},
				ShutdownGracePeriodCriticalPods: &metav1.Duration{Duration: 15 * time.Second},
			},
			wantGate: true, wantGrace: "30s", wantCriticalPods: "15s",
		},
		"node class values replace the spot defaults": {
			capacityType: karpv1.CapacityTypeSpot,
			kubelet: &v1alpha1.KubeletConfiguration{
				ShutdownGracePeriod:             &metav1.Duration{Duration: 2 * time.Minute},
				ShutdownGracePeriodCriticalPods: &metav1.Duration{Duration: 20 * time.Second},
			},
			wantGate: true, wantGrace: "2m0s", wantCriticalPods: "20s",
		},
		"a shorter period alone lowers the spot default for critical pods": {
			capacityType: karpv1.CapacityTypeSpot,
			kubelet:      &v1alpha1.KubeletConfiguration{ShutdownGracePeriod: &metav1.Duration{Duration: 10 * time.Second}},
			wantGate:     true, wantGrace: "10s", wantCriticalPods: "10s",
		},
		"on-demand total alone uses zero critical pods grace regardless of source": {
			capacityType: karpv1.CapacityTypeOnDemand, sourceKubeletConfig: gkeShutdownKubeletConfig,
			kubelet:  &v1alpha1.KubeletConfiguration{ShutdownGracePeriod: &metav1.Duration{Duration: 10 * time.Second}},
			wantGate: true, wantGrace: "10s", wantCriticalPods: "0s",
		},
		"a longer period alone keeps the spot default for critical pods": {
			capacityType: karpv1.CapacityTypeSpot,
			kubelet:      &v1alpha1.KubeletConfiguration{ShutdownGracePeriod: &metav1.Duration{Duration: time.Minute}},
			wantGate:     true, wantGrace: "1m0s", wantCriticalPods: "15s",
		},
		"an explicit 0s period alone turns graceful shutdown off on spot": {
			capacityType: karpv1.CapacityTypeSpot,
			kubelet:      &v1alpha1.KubeletConfiguration{ShutdownGracePeriod: &metav1.Duration{}},
			wantGate:     true, wantGrace: "0s", wantCriticalPods: "0s",
		},
	} {
		t.Run(name, func(t *testing.T) {
			provider := makeProvider()
			nodeClass := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{KubeletConfiguration: tc.kubelet}}
			sourceMetadata := makeSourceMetadata("max-pods-per-node=110,max-pods=110")
			if tc.sourceKubeletConfig != "" || tc.sourceKubeletArgs != "" {
				sourceMetadata = computeMetadataValues(map[string]string{
					metadata.KubeLabelsKey:    "max-pods-per-node=110,max-pods=110",
					metadata.KubeEnvKey:       requiredSourceKubeEnv + "KUBELET_ARGS: --max-pods=110 --node-labels=max-pods-per-node=110,max-pods=110 " + tc.sourceKubeletArgs + "\n",
					metadata.KubeletConfigKey: tc.sourceKubeletConfig,
				})
			}

			instance, err := provider.buildInstance(
				context.Background(),
				spotOrOnDemandNodeClaim(), nodeClass, makeNonGPUIT(), sourceMetadata,
				makeCluster("projects/p/global/networks/my-vpc", "regions/us-central1/subnetworks/my-subnet", "pods", false),
				"us-central1-a", "karpenter-shutdown-test",
				tc.capacityType, nil, 0, "pods", testLaunchImage(nodeClass),
			)
			require.NoError(t, err)

			var got kubeletconfig.KubeletConfiguration
			require.NoError(t, yaml.Unmarshal([]byte(metadataValue(instance.Metadata, metadata.KubeletConfigKey)), &got))
			if tc.sourceKubeletArgs != "" {
				kubeEnv := kubeEnvFrom(t, instance)
				require.NotContains(t, kubeEnv, "GracefulNodeShutdown=false")
				require.Contains(t, kubeEnv, "--feature-gates=NodeSwap=true")
			}
			require.Equal(t, tc.wantGate, got.FeatureGates["GracefulNodeShutdown"])
			require.Equal(t, tc.wantGrace, got.ShutdownGracePeriod.Duration.String())
			require.Equal(t, tc.wantCriticalPods, got.ShutdownGracePeriodCriticalPods.Duration.String())
			require.Empty(t, got.ShutdownGracePeriodByPodPriority, "source priority-based shutdown must not override provider policy")
			if tc.sourceKubeletConfig == gkeShutdownKubeletConfig {
				require.Equal(t, "10s", got.NodeStatusUpdateFrequency.Duration.String(), "unrelated source config must survive")
			}
			require.LessOrEqual(t, got.ShutdownGracePeriodCriticalPods.Duration, got.ShutdownGracePeriod.Duration,
				"the kubelet does not start when the critical-pods period exceeds the total")
		})
	}
}

// GKE documents cloud.google.com/gke-provisioning and cloud.google.com/gke-spot
// as the labels workloads select Spot nodes with, so a node must carry them both
// from kube-labels and from the kubelet's own registration.
func TestSetProvisioningModelLabels(t *testing.T) {
	for name, tc := range map[string]struct {
		provisioningModel string
		want              map[string]string
		absent            []string
	}{
		"spot": {
			provisioningModel: karpv1.CapacityTypeSpot,
			want: map[string]string{
				"cloud.google.com/gke-provisioning": "spot",
				"cloud.google.com/gke-spot":         "true",
				"gke-provisioning":                  "spot",
			},
		},
		"standard": {
			provisioningModel: "standard",
			want: map[string]string{
				"cloud.google.com/gke-provisioning": "standard",
				"gke-provisioning":                  "standard",
			},
			absent: []string{"cloud.google.com/gke-spot"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			target := metadata.NewInstanceMetadata()

			setProvisioningModelLabels(target, tc.provisioningModel)

			rendered, err := target.ToComputeMetadata()
			require.NoError(t, err)
			for source, labels := range map[string]map[string]string{
				"kube-labels":   parseLabelString(metadataValue(rendered, metadata.KubeLabelsKey)),
				"--node-labels": nodeLabelsFromKubeEnv(metadataValue(rendered, metadata.KubeEnvKey)),
			} {
				for key, value := range tc.want {
					require.Equal(t, value, labels[key], "%s: %s", source, key)
				}
				for _, key := range tc.absent {
					require.NotContains(t, labels, key, source)
				}
			}
		})
	}
}
