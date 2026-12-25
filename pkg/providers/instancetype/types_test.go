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

package instancetype

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/operator/options"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/utils/localssd"
)

// TestListEphemeralStorageCacheIsolation verifies that two GCENodeClass objects
// with different boot disk sizes but the same KubeletConfiguration receive
// independently computed ephemeral-storage overhead values from List().
//
// Without the disksHash in the cache key both calls share one entry, so the
// 30 GiB class would silently inherit the 200 GiB reservation (76 Gi) and the
// kubelet would refuse to start because 76 Gi > actual disk capacity (~25 Gi).
func TestListEphemeralStorageCacheIsolation(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()

	nodeClass200 := &v1alpha1.GCENodeClass{
		Spec: v1alpha1.GCENodeClassSpec{
			Disks: []v1alpha1.Disk{
				{Boot: true, SizeGiB: 200, Category: "hyperdisk-balanced"},
			},
		},
	}
	nodeClass30 := &v1alpha1.GCENodeClass{
		Spec: v1alpha1.GCENodeClassSpec{
			Disks: []v1alpha1.Disk{
				{Boot: true, SizeGiB: 30, Category: "hyperdisk-balanced"},
			},
		},
	}

	// First call: 200 GiB disk – populates the cache.
	its200, err := p.List(ctx, nodeClass200)
	assert.NoError(t, err)
	assert.NotEmpty(t, its200)
	ephemeral200 := its200[0].Overhead.KubeReserved.StorageEphemeral()

	// Second call: 30 GiB disk – must NOT reuse the 200 GiB cache entry.
	its30, err := p.List(ctx, nodeClass30)
	assert.NoError(t, err)
	assert.NotEmpty(t, its30)
	ephemeral30 := its30[0].Overhead.KubeReserved.StorageEphemeral()

	assert.Equal(t, int64(76)*1024*1024*1024, ephemeral200.Value(),
		"200 GiB disk should produce 76 Gi kubeReserved ephemeral-storage")
	assert.Equal(t, int64(15)*1024*1024*1024, ephemeral30.Value(),
		"30 GiB disk should produce 15 Gi kubeReserved ephemeral-storage, not the cached 76 Gi")
	assert.Equal(t, 2, p.staticInstanceTypesCache.ItemCount(),
		"each distinct disk config must produce a separate cache entry")
}

func TestListCacheKeyCoversLocalSsdMode(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})

	p := newTestProvider()
	raw := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{
		LocalSsdMode: v1alpha1.LocalSSDModeRawBlock,
	}}
	eph := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{
		LocalSsdMode: v1alpha1.LocalSSDModeEphemeral,
	}}

	_, err := p.List(ctx, raw)
	assert.NoError(t, err)
	_, err = p.List(ctx, eph)
	assert.NoError(t, err)

	assert.Equal(t, 2, p.staticInstanceTypesCache.ItemCount(),
		"different LocalSsdMode must produce different static cache entries")
}

func TestListRequiresInstanceTypesByName(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()
	p.instanceTypesByName = nil

	_, err := p.List(ctx, &v1alpha1.GCENodeClass{})
	require.EqualError(t, err, "no instance types found")
}

func TestListDeduplicatesMachineTypesByNameBeforeVariantExpansion(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()

	n2 := p.instanceTypesByName["n2-standard-4"]
	n2.Zone = lo.ToPtr("zones/us-central1-a")
	n2.SelfLink = lo.ToPtr("projects/test-project/zones/us-central1-a/machineTypes/n2-standard-4")
	n2Duplicate := &computepb.MachineType{
		Name:      lo.ToPtr("n2-standard-4"),
		GuestCpus: lo.ToPtr[int32](4),
		MemoryMb:  lo.ToPtr[int32](16384),
		Zone:      lo.ToPtr("zones/us-central1-b"),
		SelfLink:  lo.ToPtr("projects/test-project/zones/us-central1-b/machineTypes/n2-standard-4"),
	}
	c4 := &computepb.MachineType{
		Name:      lo.ToPtr("c4-standard-2"),
		GuestCpus: lo.ToPtr[int32](2),
		MemoryMb:  lo.ToPtr[int32](7680),
	}
	p.instanceTypesByName = indexInstanceTypesByName([]*computepb.MachineType{n2, c4, n2Duplicate})
	p.instanceTypesOfferings["c4-standard-2"] = sets.New("us-central1-a")

	instanceTypes, err := p.List(ctx, &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{
		LocalSsdMode: v1alpha1.LocalSSDModeRawBlock,
	}})
	require.NoError(t, err)
	require.Len(t, instanceTypes, 1+len(ssdCountVariants(n2)))
	assert.Equal(t, "c4-standard-2", instanceTypes[0].Name)
	for _, it := range instanceTypes[1:] {
		assert.Equal(t, "n2-standard-4", it.Name)
	}
}

func TestListDeduplicatesRegionalMachineTypesByNameWithoutVariants(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()

	e2 := p.instanceTypesByName["n2-standard-4"]
	e2.Name = lo.ToPtr("e2-standard-4")
	e2.Zone = lo.ToPtr("zones/us-central1-a")
	e2.SelfLink = lo.ToPtr("projects/test-project/zones/us-central1-a/machineTypes/e2-standard-4")
	e2Duplicate := &computepb.MachineType{
		Name:      lo.ToPtr("e2-standard-4"),
		GuestCpus: lo.ToPtr[int32](4),
		MemoryMb:  lo.ToPtr[int32](16384),
		Zone:      lo.ToPtr("zones/us-central1-b"),
		SelfLink:  lo.ToPtr("projects/test-project/zones/us-central1-b/machineTypes/e2-standard-4"),
	}
	c4 := &computepb.MachineType{
		Name:      lo.ToPtr("c4-standard-2"),
		GuestCpus: lo.ToPtr[int32](2),
		MemoryMb:  lo.ToPtr[int32](7680),
	}
	p.instanceTypesByName = indexInstanceTypesByName([]*computepb.MachineType{e2, c4, e2Duplicate})
	p.instanceTypesOfferings = map[string]sets.Set[string]{
		"c4-standard-2": sets.New("us-central1-a"),
		"e2-standard-4": sets.New("us-central1-a"),
	}

	instanceTypes, err := p.List(ctx, &v1alpha1.GCENodeClass{})
	require.NoError(t, err)
	require.Len(t, instanceTypes, 2)
	assert.Equal(t, "c4-standard-2", instanceTypes[0].Name)
	assert.Equal(t, "e2-standard-4", instanceTypes[1].Name)
}

func TestListUnavailableOfferingsDoNotGrowStaticCache(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()
	nodeClass := &v1alpha1.GCENodeClass{}

	first, err := p.List(ctx, nodeClass)
	assert.NoError(t, err)
	assert.NotEmpty(t, first)
	assert.True(t, spotOfferingAvailable(first[0].Offerings))

	p.unavailableOfferings.MarkUnavailable(ctx, "ICE", "n2-standard-4", "us-central1-a", karpv1.CapacityTypeSpot)

	second, err := p.List(ctx, nodeClass)
	assert.NoError(t, err)
	assert.NotEmpty(t, second)
	assert.False(t, spotOfferingAvailable(second[0].Offerings))
	assert.Equal(t, 1, p.staticInstanceTypesCache.ItemCount(),
		"unavailable offering changes must not create new static instance type cache entries")
}

// Core launches only into offerings that are both Available and Compatible. A stockout is transient capacity, so it
// stays Compatible; the offerings List emits for a served zone must otherwise be launchable.
func TestListOfferingsAreLaunchableUnlessCapacityIsUnavailable(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()
	nodeClass := &v1alpha1.GCENodeClass{}

	its, err := p.List(ctx, nodeClass)
	require.NoError(t, err)
	require.NotEmpty(t, its)
	for _, it := range its {
		require.NotEmpty(t, it.Offerings)
		require.Len(t, it.Offerings.Launchable(), len(it.Offerings), "every offering of %s must be launchable", it.Name)
	}

	p.unavailableOfferings.MarkUnavailable(ctx, "ICE", "n2-standard-4", "us-central1-a", karpv1.CapacityTypeSpot)
	its, err = p.List(ctx, nodeClass)
	require.NoError(t, err)
	spot, ok := lo.Find(its[0].Offerings, func(o *cloudprovider.Offering) bool {
		return o.Requirements.Get(karpv1.CapacityTypeLabelKey).Any() == karpv1.CapacityTypeSpot
	})
	require.True(t, ok)
	require.False(t, spot.Available)
	require.True(t, spot.Compatible, "a stockout may recover, so core must keep treating the offering as compatible")
	require.NotEmpty(t, its[0].Offerings.Launchable(), "the on-demand offering stays launchable")
}

func TestListRebuildsRequirementsWithInjectedOfferings(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()
	nodeClass := &v1alpha1.GCENodeClass{}

	first, err := p.List(ctx, nodeClass)
	assert.NoError(t, err)
	assert.NotEmpty(t, first)
	assert.Contains(t, first[0].Requirements.Get(karpv1.CapacityTypeLabelKey).Values(), karpv1.CapacityTypeSpot)

	p.unavailableOfferings.MarkUnavailable(ctx, "ICE", "n2-standard-4", "us-central1-a", karpv1.CapacityTypeSpot)

	second, err := p.List(ctx, nodeClass)
	assert.NoError(t, err)
	assert.NotEmpty(t, second)
	assert.NotContains(t, second[0].Requirements.Get(karpv1.CapacityTypeLabelKey).Values(), karpv1.CapacityTypeSpot)
	assert.Contains(t, second[0].Requirements.Get(karpv1.CapacityTypeLabelKey).Values(), karpv1.CapacityTypeOnDemand)
}

func TestListUnavailableOfferingExpiryDoesNotGrowStaticCache(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()
	nodeClass := &v1alpha1.GCENodeClass{}

	// A long TTL keeps this check independent of how long the first, cold List takes.
	p.unavailableOfferings.MarkUnavailableWithTTL(ctx, "ICE", "n2-standard-4", "us-central1-a", karpv1.CapacityTypeSpot, time.Hour)

	unavailable, err := p.List(ctx, nodeClass)
	assert.NoError(t, err)
	assert.NotEmpty(t, unavailable)
	assert.False(t, spotOfferingAvailable(unavailable[0].Offerings))

	// Re-marking replaces the entry's expiry. Poll until it lapses rather than sleeping
	// a fixed time, so the check does not depend on scheduler speed.
	p.unavailableOfferings.MarkUnavailableWithTTL(ctx, "ICE", "n2-standard-4", "us-central1-a", karpv1.CapacityTypeSpot, time.Millisecond)
	assert.Eventually(t, func() bool {
		available, err := p.List(ctx, nodeClass)
		return err == nil && len(available) > 0 && spotOfferingAvailable(available[0].Offerings)
	}, 5*time.Second, time.Millisecond, "an expired unavailable offering must become available again")

	assert.Equal(t, 1, p.staticInstanceTypesCache.ItemCount(),
		"unavailable offering expiry must not create new static instance type cache entries")
}

func TestListDoesNotMutatePreviousResults(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()
	nodeClass := &v1alpha1.GCENodeClass{}

	first, err := p.List(ctx, nodeClass)
	assert.NoError(t, err)
	assert.NotEmpty(t, first)
	assert.True(t, spotOfferingAvailable(first[0].Offerings))

	p.unavailableOfferings.MarkUnavailable(ctx, "ICE", "n2-standard-4", "us-central1-a", karpv1.CapacityTypeSpot)

	second, err := p.List(ctx, nodeClass)
	assert.NoError(t, err)
	assert.NotEmpty(t, second)
	assert.False(t, spotOfferingAvailable(second[0].Offerings))
	assert.True(t, spotOfferingAvailable(first[0].Offerings),
		"later List calls must not mutate previously returned instance types")
}

func spotOfferingAvailable(offerings cloudprovider.Offerings) bool {
	for _, offering := range offerings {
		if offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Any() == karpv1.CapacityTypeSpot {
			return offering.Available
		}
	}
	return false
}

func TestCalculateDiskConfiguration(t *testing.T) {
	tests := []struct {
		name             string
		nodeClass        *v1alpha1.GCENodeClass
		mt               *computepb.MachineType
		expectedBootGiB  int64
		expectedSSDGiB   int64
		expectedSSDCount int
	}{
		{
			name: "30GiB boot disk from nodeClass (issue #220)",
			nodeClass: &v1alpha1.GCENodeClass{
				Spec: v1alpha1.GCENodeClassSpec{
					Disks: []v1alpha1.Disk{
						{Boot: true, SizeGiB: 30, Category: "hyperdisk-balanced"},
					},
				},
			},
			mt:               &computepb.MachineType{},
			expectedBootGiB:  30,
			expectedSSDGiB:   0,
			expectedSSDCount: 0,
		},
		{
			name:             "default 100GiB when no disks specified",
			nodeClass:        &v1alpha1.GCENodeClass{},
			mt:               &computepb.MachineType{},
			expectedBootGiB:  100,
			expectedSSDGiB:   0,
			expectedSSDCount: 0,
		},
		{
			name:      "BundledLocalSsds standard family: 2 partitions × 375 GiB",
			nodeClass: &v1alpha1.GCENodeClass{},
			mt: &computepb.MachineType{
				Name: lo.ToPtr("n2-standard-8"),
				BundledLocalSsds: &computepb.BundledLocalSsds{
					PartitionCount: lo.ToPtr[int32](2),
				},
			},
			expectedBootGiB:  100,
			expectedSSDGiB:   750,
			expectedSSDCount: 2,
		},
		{
			name:      "BundledLocalSsds z3 family: 4 partitions × 3000 GiB",
			nodeClass: &v1alpha1.GCENodeClass{},
			mt: &computepb.MachineType{
				Name: lo.ToPtr("z3-highmem-88-standardlssd"),
				BundledLocalSsds: &computepb.BundledLocalSsds{
					PartitionCount: lo.ToPtr[int32](4),
				},
			},
			expectedBootGiB:  100,
			expectedSSDGiB:   12000,
			expectedSSDCount: 4,
		},
		{
			name:      "z4d bundled partition is 3500 GiB",
			nodeClass: &v1alpha1.GCENodeClass{},
			mt: &computepb.MachineType{
				Name:             lo.ToPtr("z4d-highmem-8-highlssd"),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			expectedBootGiB:  100,
			expectedSSDGiB:   3500,
			expectedSSDCount: 1,
		},
		{
			name:      "z4m bundled partition is 14000 GiB",
			nodeClass: &v1alpha1.GCENodeClass{},
			mt: &computepb.MachineType{
				Name:             lo.ToPtr("z4m-highmem-16"),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			expectedBootGiB:  100,
			expectedSSDGiB:   14000,
			expectedSSDCount: 1,
		},
		{
			name:      "BundledLocalSsds PartitionCount=0 treated as no SSDs",
			nodeClass: &v1alpha1.GCENodeClass{},
			mt: &computepb.MachineType{
				Name: lo.ToPtr("n2-standard-8"),
				BundledLocalSsds: &computepb.BundledLocalSsds{
					PartitionCount: lo.ToPtr[int32](0),
				},
			},
			expectedBootGiB:  100,
			expectedSSDGiB:   0,
			expectedSSDCount: 0,
		},
		{
			name:      "c4d-highmem-8-lssd: 1 partition x 375 GiB",
			nodeClass: &v1alpha1.GCENodeClass{},
			mt: &computepb.MachineType{
				Name: lo.ToPtr("c4d-highmem-8-lssd"),
				BundledLocalSsds: &computepb.BundledLocalSsds{
					PartitionCount: lo.ToPtr[int32](1),
				},
			},
			expectedBootGiB:  100,
			expectedSSDGiB:   375,
			expectedSSDCount: 1,
		},
		{
			name:      "c4d-highmem-16-lssd: 1 partition x 375 GiB",
			nodeClass: &v1alpha1.GCENodeClass{},
			mt: &computepb.MachineType{
				Name: lo.ToPtr("c4d-highmem-16-lssd"),
				BundledLocalSsds: &computepb.BundledLocalSsds{
					PartitionCount: lo.ToPtr[int32](1),
				},
			},
			expectedBootGiB:  100,
			expectedSSDGiB:   375,
			expectedSSDCount: 1,
		},
		{
			name:      "explicit ssdCount=2 on n2d-standard-4 → 2 × 375 GiB",
			nodeClass: &v1alpha1.GCENodeClass{},
			mt: &computepb.MachineType{
				Name: lo.ToPtr("n2d-standard-4"),
			},
			expectedBootGiB:  100,
			expectedSSDGiB:   750,
			expectedSSDCount: 2,
		},
		{
			name: "c4d-standard-8-lssd with custom 100 GiB boot disk",
			nodeClass: &v1alpha1.GCENodeClass{
				Spec: v1alpha1.GCENodeClassSpec{
					Disks: []v1alpha1.Disk{
						{Boot: true, SizeGiB: 100, Category: "hyperdisk-balanced"},
					},
				},
			},
			mt: &computepb.MachineType{
				Name: lo.ToPtr("c4d-standard-8-lssd"),
				BundledLocalSsds: &computepb.BundledLocalSsds{
					PartitionCount: lo.ToPtr[int32](1),
				},
			},
			expectedBootGiB:  100,
			expectedSSDGiB:   375,
			expectedSSDCount: 1,
		},
		{
			name: "boot-disk entry alongside ignored legacy local-ssd entry",
			nodeClass: &v1alpha1.GCENodeClass{
				Spec: v1alpha1.GCENodeClassSpec{
					Disks: []v1alpha1.Disk{
						{Boot: true, SizeGiB: 50, Category: "pd-balanced"},
						{Category: "local-ssd"},
					},
				},
			},
			mt: &computepb.MachineType{
				Name: lo.ToPtr("n2d-standard-4"),
			},
			expectedBootGiB:  50,
			expectedSSDGiB:   3 * 375,
			expectedSSDCount: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bootDiskSwap, err := ResolveBootDiskSwap(tt.nodeClass, tt.mt.GetName(), int64(tt.mt.GetMemoryMb()))
			require.NoError(t, err)
			assert.Equal(t, tt.expectedBootGiB, bootDiskSwap.BootDiskGiB, "boot disk GiB mismatch")
			assert.Equal(t, tt.expectedSSDGiB, localssd.TotalGiB(tt.mt.GetName(), tt.expectedSSDCount), "total SSD GiB mismatch")
		})
	}
}

func TestNewInstanceTypeGPUCount(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	offerings := cloudprovider.Offerings{{
		Available: true,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "asia-southeast1-b"),
			scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
		),
	}}
	oneGPU := scheduling.NewRequirements(
		scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpIn, "1"),
	)
	for _, tc := range []struct {
		name        string
		machineType string
		cpus        int32
		counts      []int32
		want        int64
	}{
		{name: "no GPUs", machineType: "n2-standard-4", cpus: 4, want: 0},
		{name: "one GPU", machineType: "g2-standard-4", cpus: 4, counts: []int32{1}, want: 1},
		{name: "two GPUs", machineType: "g2-standard-24", cpus: 24, counts: []int32{2}, want: 2},
		{name: "four GPUs", machineType: "g2-standard-48", cpus: 48, counts: []int32{4}, want: 4},
		{name: "eight GPUs", machineType: "g2-standard-96", cpus: 96, counts: []int32{8}, want: 8},
		{name: "multiple accelerator records", machineType: "g2-standard-96", cpus: 96, counts: []int32{2, 6}, want: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := &computepb.MachineType{
				Name:      lo.ToPtr(tc.machineType),
				GuestCpus: lo.ToPtr(tc.cpus),
				MemoryMb:  lo.ToPtr(tc.cpus * 4096),
			}
			for _, count := range tc.counts {
				mt.Accelerators = append(mt.Accelerators, &computepb.Accelerators{
					GuestAcceleratorType:  lo.ToPtr("nvidia-l4"),
					GuestAcceleratorCount: lo.ToPtr(count),
				})
			}
			it := NewInstanceType(ctx, mt, &v1alpha1.GCENodeClass{}, "asia-southeast1", offerings, 0)
			require.NotNil(t, it)
			gpuCapacity := it.Capacity[v1alpha1.ResourceNVIDIAGPU]
			assert.Equal(t, tc.want, gpuCapacity.Value())
			if tc.want == 0 {
				assert.Equal(t, corev1.NodeSelectorOpDoesNotExist, it.Requirements.Get(v1alpha1.LabelInstanceGPUCount).Operator())
			} else {
				assert.Equal(t, fmt.Sprint(tc.want), it.Requirements.Get(v1alpha1.LabelInstanceGPUCount).Any())
			}
			if tc.want == 1 {
				assert.NoError(t, it.Requirements.Compatible(oneGPU))
			} else {
				assert.Error(t, it.Requirements.Compatible(oneGPU))
			}
		})
	}
}

func TestNewInstanceTypeModeAware(t *testing.T) {
	const GiB = int64(1024) * 1024 * 1024

	const bootModeReservedGiB = int64(41)
	const bootModeCapGiB = int64(100)

	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	offerings := cloudprovider.Offerings{{
		Available: true,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
			scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
		),
	}}

	cases := []struct {
		name            string
		mt              *computepb.MachineType
		mode            v1alpha1.LocalSSDMode
		count           int
		wantCapGiB      int64
		wantReservedGiB int64
	}{
		{
			name:            "n2d-standard-4 no SSDs default (RawBlock)",
			mt:              &computepb.MachineType{Name: lo.ToPtr("n2d-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)},
			mode:            "",
			count:           0,
			wantCapGiB:      bootModeCapGiB,
			wantReservedGiB: bootModeReservedGiB,
		},
		{
			name:            "n2d-standard-4 count=2 RawBlock",
			mt:              &computepb.MachineType{Name: lo.ToPtr("n2d-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)},
			mode:            v1alpha1.LocalSSDModeRawBlock,
			count:           2,
			wantCapGiB:      bootModeCapGiB,
			wantReservedGiB: bootModeReservedGiB,
		},
		{
			name:            "n2d-standard-4 count=2 Ephemeral",
			mt:              &computepb.MachineType{Name: lo.ToPtr("n2d-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)},
			mode:            v1alpha1.LocalSSDModeEphemeral,
			count:           2,
			wantCapGiB:      750,
			wantReservedGiB: 75,
		},
		{
			name: "c4d-standard-8-lssd default (RawBlock) — bundled SSD ignored for capacity",
			mt: &computepb.MachineType{
				Name: lo.ToPtr("c4d-standard-8-lssd"), GuestCpus: lo.ToPtr[int32](8), MemoryMb: lo.ToPtr[int32](32768),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			mode:            "",
			count:           0,
			wantCapGiB:      bootModeCapGiB,
			wantReservedGiB: bootModeReservedGiB,
		},
		{
			name: "c4d-standard-8-lssd Ephemeral",
			mt: &computepb.MachineType{
				Name: lo.ToPtr("c4d-standard-8-lssd"), GuestCpus: lo.ToPtr[int32](8), MemoryMb: lo.ToPtr[int32](32768),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			mode:            v1alpha1.LocalSSDModeEphemeral,
			count:           1,
			wantCapGiB:      375,
			wantReservedGiB: 50,
		},
		{
			name: "c4d-standard-96-lssd Ephemeral (8 partitions)",
			mt: &computepb.MachineType{
				Name: lo.ToPtr("c4d-standard-96-lssd"), GuestCpus: lo.ToPtr[int32](96), MemoryMb: lo.ToPtr[int32](393216),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](8)},
			},
			mode:            v1alpha1.LocalSSDModeEphemeral,
			count:           8,
			wantCapGiB:      3000,
			wantReservedGiB: 100,
		},
		{
			name: "z4d RawBlock excludes bundled SSD from ephemeral capacity",
			mt: &computepb.MachineType{
				Name: lo.ToPtr("z4d-highmem-8-highlssd"), GuestCpus: lo.ToPtr[int32](8), MemoryMb: lo.ToPtr[int32](64512),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			mode:            v1alpha1.LocalSSDModeRawBlock,
			count:           1,
			wantCapGiB:      bootModeCapGiB,
			wantReservedGiB: bootModeReservedGiB,
		},
		{
			name: "z4d Ephemeral uses 3500 GiB SSD capacity",
			mt: &computepb.MachineType{
				Name: lo.ToPtr("z4d-highmem-8-highlssd"), GuestCpus: lo.ToPtr[int32](8), MemoryMb: lo.ToPtr[int32](64512),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			mode:            v1alpha1.LocalSSDModeEphemeral,
			count:           1,
			wantCapGiB:      3500,
			wantReservedGiB: 50,
		},
		{
			name: "z4m RawBlock excludes bundled SSD from ephemeral capacity",
			mt: &computepb.MachineType{
				Name: lo.ToPtr("z4m-highmem-16"), GuestCpus: lo.ToPtr[int32](16), MemoryMb: lo.ToPtr[int32](124928),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			mode:            v1alpha1.LocalSSDModeRawBlock,
			count:           1,
			wantCapGiB:      bootModeCapGiB,
			wantReservedGiB: bootModeReservedGiB,
		},
		{
			name: "z4m Ephemeral uses 14000 GiB SSD capacity",
			mt: &computepb.MachineType{
				Name: lo.ToPtr("z4m-highmem-16"), GuestCpus: lo.ToPtr[int32](16), MemoryMb: lo.ToPtr[int32](124928),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			mode:            v1alpha1.LocalSSDModeEphemeral,
			count:           1,
			wantCapGiB:      14000,
			wantReservedGiB: 50,
		},
		{
			name: "z3-highmem-88 legacy SKU Ephemeral (12 partitions × 3000 GiB)",
			mt: &computepb.MachineType{
				Name: lo.ToPtr("z3-highmem-88"), GuestCpus: lo.ToPtr[int32](88), MemoryMb: lo.ToPtr[int32](720896),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](12)},
			},
			mode:            v1alpha1.LocalSSDModeEphemeral,
			count:           12,
			wantCapGiB:      36000,
			wantReservedGiB: 100,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nc := &v1alpha1.GCENodeClass{
				Spec: v1alpha1.GCENodeClassSpec{
					LocalSsdMode: tc.mode,
				},
			}
			it := NewInstanceType(ctx, tc.mt, nc, "us-central1", offerings, tc.count)
			assert.NotNil(t, it, "InstanceType should be non-nil")
			cap := it.Capacity[corev1.ResourceEphemeralStorage]
			res := it.Overhead.KubeReserved[corev1.ResourceEphemeralStorage]
			assert.Equal(t, tc.wantCapGiB*GiB, cap.Value(), "ephemeral-storage capacity")
			assert.Equal(t, tc.wantReservedGiB*GiB, res.Value(), "ephemeral-storage kubeReserved")
		})
	}
}

func TestComputeRequirementsIncludesDiskTypeCompatibility(t *testing.T) {
	requirements := computeRequirements(&computepb.MachineType{
		Name:      lo.ToPtr("e2-standard-4"),
		GuestCpus: lo.ToPtr[int32](4),
		MemoryMb:  lo.ToPtr[int32](16384),
	}, cloudprovider.Offerings{{
		Available: true,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
			scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
		),
	}}, "us-central1", 0, nil)

	assert.Equal(t, corev1.NodeSelectorOpIn, requirements.Get("disk-type.gke.io/pd-balanced").Operator())
	assert.Equal(t, []string{"true"}, requirements.Get("disk-type.gke.io/pd-balanced").Values())
	assert.Equal(t, corev1.NodeSelectorOpDoesNotExist, requirements.Get("disk-type.gke.io/hyperdisk-throughput").Operator())

	supportedVolumeRequirement := scheduling.NewRequirements(
		scheduling.NewRequirement("disk-type.gke.io/pd-balanced", corev1.NodeSelectorOpIn, "true"),
	)
	unsupportedVolumeRequirement := scheduling.NewRequirements(
		scheduling.NewRequirement("disk-type.gke.io/hyperdisk-throughput", corev1.NodeSelectorOpIn, "true"),
	)

	assert.NoError(t, requirements.Intersects(supportedVolumeRequirement))
	assert.Error(t, requirements.Intersects(unsupportedVolumeRequirement))
}

func TestComputeRequirementsRejectsPersistentDiskOnHyperdiskOnlyFamilies(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"c4a-standard-4", "n4-standard-4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			requirements := computeRequirements(&computepb.MachineType{
				Name:      lo.ToPtr(name),
				GuestCpus: lo.ToPtr[int32](4),
				MemoryMb:  lo.ToPtr[int32](16384),
			}, nil, "us-central1", 0, nil)

			for _, diskType := range []string{"pd-balanced", "pd-ssd"} {
				label := "disk-type.gke.io/" + diskType
				assert.Equal(t, corev1.NodeSelectorOpDoesNotExist, requirements.Get(label).Operator())
				assert.Error(t, requirements.Intersects(scheduling.NewRequirements(
					scheduling.NewRequirement(label, corev1.NodeSelectorOpIn, "true"),
				)))
			}
			assert.NoError(t, requirements.Intersects(scheduling.NewRequirements(
				scheduling.NewRequirement("disk-type.gke.io/hyperdisk-balanced", corev1.NodeSelectorOpIn, "true"),
			)))
		})
	}
}

func TestZ4DDiskTypeRequirements(t *testing.T) {
	t.Parallel()

	requirements := computeRequirements(&computepb.MachineType{
		Name:             lo.ToPtr("z4d-highmem-8-highlssd"),
		GuestCpus:        lo.ToPtr[int32](8),
		MemoryMb:         lo.ToPtr[int32](64512),
		BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
	}, nil, "us-central1", 1, nil)

	require.Equal(t, []string{"1"}, requirements.Get(v1alpha1.LabelInstanceLocalSsdCount).Values())
	for _, diskType := range []string{"hyperdisk-balanced", "hyperdisk-balanced-high-availability", "hyperdisk-extreme", "hyperdisk-throughput", "hyperdisk-ml"} {
		volumeRequirement := scheduling.NewRequirements(
			scheduling.NewRequirement("disk-type.gke.io/"+diskType, corev1.NodeSelectorOpIn, "true"),
		)
		require.NoError(t, requirements.Intersects(volumeRequirement), diskType)
	}
	for _, diskType := range []string{"pd-balanced", "pd-ssd", "pd-standard", "pd-extreme"} {
		volumeRequirement := scheduling.NewRequirements(
			scheduling.NewRequirement("disk-type.gke.io/"+diskType, corev1.NodeSelectorOpIn, "true"),
		)
		require.Error(t, requirements.Intersects(volumeRequirement), diskType)
	}
}

func TestZ4MRequirements(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		shape      string
		size       string
		cpus       int32
		memoryMiB  int32
		partitions int32
	}{
		{"z4m-highmem-16", "16", 16, 124928, 1},
		{"z4m-highmem-32", "32", 32, 249856, 2},
		{"z4m-highmem-48", "48", 48, 374784, 3},
		{"z4m-highmem-192", "192", 192, 1523712, 12},
	} {
		t.Run(tc.shape, func(t *testing.T) {
			t.Parallel()
			requirements := computeRequirements(&computepb.MachineType{
				Name: lo.ToPtr(tc.shape), GuestCpus: lo.ToPtr(tc.cpus), MemoryMb: lo.ToPtr(tc.memoryMiB),
				Architecture:     lo.ToPtr("X86_64"),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr(tc.partitions)},
			}, nil, "us-central1", int(tc.partitions), nil)

			require.Equal(t, []string{"amd64"}, requirements.Get(corev1.LabelArchStable).Values())
			require.Equal(t, []string{"z4m"}, requirements.Get(v1alpha1.LabelInstanceFamily).Values())
			require.Equal(t, []string{"4"}, requirements.Get(v1alpha1.LabelInstanceGeneration).Values())
			require.Equal(t, []string{"highmem"}, requirements.Get(v1alpha1.LabelInstanceShape).Values())
			require.Equal(t, []string{tc.size}, requirements.Get(v1alpha1.LabelInstanceSize).Values())
			require.Equal(t, []string{fmt.Sprint(tc.partitions)}, requirements.Get(v1alpha1.LabelInstanceLocalSsdCount).Values())
			for _, diskType := range []string{"hyperdisk-balanced", "hyperdisk-balanced-high-availability", "hyperdisk-throughput", "hyperdisk-ml"} {
				volumeRequirement := scheduling.NewRequirements(
					scheduling.NewRequirement("disk-type.gke.io/"+diskType, corev1.NodeSelectorOpIn, "true"),
				)
				require.NoError(t, requirements.Intersects(volumeRequirement), diskType)
			}
			for _, diskType := range []string{"pd-balanced", "pd-ssd", "pd-standard", "pd-extreme"} {
				volumeRequirement := scheduling.NewRequirements(
					scheduling.NewRequirement("disk-type.gke.io/"+diskType, corev1.NodeSelectorOpIn, "true"),
				)
				require.Error(t, requirements.Intersects(volumeRequirement), diskType)
			}
			extremeRequirement := scheduling.NewRequirements(
				scheduling.NewRequirement("disk-type.gke.io/hyperdisk-extreme", corev1.NodeSelectorOpIn, "true"),
			)
			if tc.cpus < 48 {
				require.Error(t, requirements.Intersects(extremeRequirement))
			} else {
				require.NoError(t, requirements.Intersects(extremeRequirement))
			}
		})
	}
}

func TestBareMetalInstanceRequirements(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	tests := []struct {
		name      string
		bareMetal string
	}{
		{name: "c4a-highmem-96-metal", bareMetal: "true"},
		{name: "c4a-highmem-96", bareMetal: "false"},
		{name: "c4-standard-288-metal", bareMetal: "true"},
		{name: "c4-standard-288", bareMetal: "false"},
		{name: "c4-standard-288-lssd-metal", bareMetal: "true"},
		{name: "c4-standard-288-lssd", bareMetal: "false"},
		{name: "z3-highmem-192-highlssd-metal", bareMetal: "true"},
		{name: "n2-custom-4-16384", bareMetal: "false"},
		{name: "a4x-maxgpu-4g-metal", bareMetal: "true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := &computepb.MachineType{
				Name:      lo.ToPtr(tt.name),
				GuestCpus: lo.ToPtr[int32](96),
				MemoryMb:  lo.ToPtr[int32](768 * 1024),
			}
			it := NewInstanceType(ctx, mt, &v1alpha1.GCENodeClass{}, "us-central1", testOfferings(), 0)
			require.NotNil(t, it)
			require.Equal(t, []string{tt.bareMetal}, it.Requirements.Get(v1alpha1.LabelInstanceBareMetal).Values())
			require.Equal(t, []string{"96"}, it.Requirements.Get(v1alpha1.LabelInstanceCPU).Values(),
				"metal selection must not change the CPU selector")
			require.Equal(t, []string{strings.Split(tt.name, "-")[0]}, it.Requirements.Get(v1alpha1.LabelInstanceFamily).Values())
			require.NoError(t, it.Requirements.Compatible(scheduling.NewRequirements()),
				"pools without a bare-metal requirement must retain both VMs and metal")
			for _, value := range []string{"true", "false"} {
				req := scheduling.NewRequirements(scheduling.NewRequirement(v1alpha1.LabelInstanceBareMetal, corev1.NodeSelectorOpIn, value))
				require.Equal(t, tt.bareMetal == value, it.Requirements.IsCompatible(req))
			}
			excludeMetal := scheduling.NewRequirements(scheduling.NewRequirement(v1alpha1.LabelInstanceBareMetal, corev1.NodeSelectorOpNotIn, "true"))
			require.Equal(t, tt.bareMetal == "false", it.Requirements.IsCompatible(excludeMetal))
		})
	}
}

func TestBareMetalRequirementLegacyCompatibility(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   []bool
	}{
		{name: "legacy node without label", labels: map[string]string{}, want: []bool{false, false, true}},
		{name: "virtual machine", labels: map[string]string{v1alpha1.LabelInstanceBareMetal: "false"}, want: []bool{true, false, true}},
		{name: "bare metal", labels: map[string]string{v1alpha1.LabelInstanceBareMetal: "true"}, want: []bool{false, true, false}},
	}
	selectors := []struct {
		name     string
		operator corev1.NodeSelectorOperator
		value    string
	}{
		{name: "require VM", operator: corev1.NodeSelectorOpIn, value: "false"},
		{name: "require metal", operator: corev1.NodeSelectorOpIn, value: "true"},
		{name: "exclude labeled metal", operator: corev1.NodeSelectorOpNotIn, value: "true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			labels := scheduling.NewLabelRequirements(tt.labels)
			for i, selector := range selectors {
				t.Run(selector.name, func(t *testing.T) {
					req := scheduling.NewRequirements(scheduling.NewRequirement(v1alpha1.LabelInstanceBareMetal, selector.operator, selector.value))
					require.Equal(t, tt.want[i], labels.IsCompatible(req),
						"drift compares persisted labels, so positive selectors reject unlabeled legacy VMs too")
				})
			}
		})
	}
}

func TestComputeRequirements(t *testing.T) {
	tests := []struct {
		name      string
		mt        *computepb.MachineType
		offerings cloudprovider.Offerings
		region    string
		ssdCount  int
		expected  scheduling.Requirements
	}{
		{
			name: "Standard Instance (n1-standard-1)",
			mt: &computepb.MachineType{
				Name:        lo.ToPtr("n1-standard-1"),
				GuestCpus:   lo.ToPtr[int32](1),
				MemoryMb:    lo.ToPtr[int32](3840),
				Zone:        lo.ToPtr("us-central1-a"),
				Description: lo.ToPtr("1 vCPU, 3.75 GB RAM"),
			},
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "n1-standard-1"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "3840"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "n1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "standard"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "0"),
			),
		},
		{
			name: "ARM Instance (t2a-standard-1)",
			mt: &computepb.MachineType{
				Name:         lo.ToPtr("t2a-standard-1"),
				GuestCpus:    lo.ToPtr[int32](1),
				MemoryMb:     lo.ToPtr[int32](4096),
				Architecture: lo.ToPtr("ARM64"),
			},
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeSpot),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "t2a-standard-1"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeSpot),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "4096"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "t2a"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "standard"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "2"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "arm64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "0"),
			),
		},
		{
			name: "GPU Instance (a2-highgpu-1g)",
			mt: &computepb.MachineType{
				Name:      lo.ToPtr("a2-highgpu-1g"),
				GuestCpus: lo.ToPtr[int32](12),
				MemoryMb:  lo.ToPtr[int32](86016),
				Accelerators: []*computepb.Accelerators{
					{
						GuestAcceleratorCount: lo.ToPtr[int32](1),
						GuestAcceleratorType:  lo.ToPtr("nvidia-tesla-a100"),
					},
				},
			},
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "a2-highgpu-1g"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "12"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "86016"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "a2"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "highgpu"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "2"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "1g"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpIn, "nvidia-tesla-a100"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpIn, "1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpIn, "nvidia-tesla-a100"),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "0"),
			),
		},
		{
			name: "E2 Instance (e2-medium)",
			mt: &computepb.MachineType{
				Name:      lo.ToPtr("e2-medium"),
				GuestCpus: lo.ToPtr[int32](2),
				MemoryMb:  lo.ToPtr[int32](4096),
			},
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "e2-medium"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "2"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "4096"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "e2"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "medium"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "2"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "medium"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "0"),
			),
		},
		{
			name: "Offering with ZoneID",
			mt: &computepb.MachineType{
				Name:      lo.ToPtr("n1-standard-1"),
				GuestCpus: lo.ToPtr[int32](1),
				MemoryMb:  lo.ToPtr[int32](3840),
			},
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
						scheduling.NewRequirement(v1alpha1.LabelTopologyZoneID, corev1.NodeSelectorOpIn, "us-central1-a-id"),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "n1-standard-1"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "3840"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "n1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "standard"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "1"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "0"),
			),
		},
		{
			name: "GPU Instance (c3d-highmem-8-lssd)",
			mt: &computepb.MachineType{
				Name:             lo.ToPtr("c3d-highmem-8-lssd"),
				GuestCpus:        lo.ToPtr[int32](8),
				MemoryMb:         lo.ToPtr[int32](65536),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			ssdCount: 1,
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "c3d-highmem-8-lssd"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "8"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "65536"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "c3d"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "highmem"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "3"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "8"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "1"),
			),
		},
		{
			name: "Configurable family with no SSDs (n2d-standard-8)",
			mt: &computepb.MachineType{
				Name:      lo.ToPtr("n2d-standard-8"),
				GuestCpus: lo.ToPtr[int32](8),
				MemoryMb:  lo.ToPtr[int32](32768),
			},
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "n2d-standard-8"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "8"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "32768"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "n2d"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "standard"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "2"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "8"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "0"),
			),
		},
		{
			name: "Mixed-family non-bundled (c4a-standard-4)",
			mt: &computepb.MachineType{
				Name:         lo.ToPtr("c4a-standard-4"),
				GuestCpus:    lo.ToPtr[int32](4),
				MemoryMb:     lo.ToPtr[int32](16384),
				Architecture: lo.ToPtr("ARM64"),
			},
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "c4a-standard-4"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "4"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "16384"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "c4a"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "standard"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "4"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "4"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "arm64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "0"),
			),
		},
		{
			name: "Mixed-family bundled (c4a-standard-4-lssd)",
			mt: &computepb.MachineType{
				Name:             lo.ToPtr("c4a-standard-4-lssd"),
				GuestCpus:        lo.ToPtr[int32](4),
				MemoryMb:         lo.ToPtr[int32](16384),
				Architecture:     lo.ToPtr("ARM64"),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			ssdCount: 1,
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "c4a-standard-4-lssd"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "4"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "16384"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "c4a"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "standard"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "4"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "4"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "arm64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "1"),
			),
		},
		{
			name: "Bundled SSDs (z3-highmem-22-standardlssd)",
			mt: &computepb.MachineType{
				Name:             lo.ToPtr("z3-highmem-22-standardlssd"),
				GuestCpus:        lo.ToPtr[int32](22),
				MemoryMb:         lo.ToPtr[int32](180224),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](2)},
			},
			ssdCount: 2,
			offerings: cloudprovider.Offerings{
				{
					Available: true,
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
						scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
					),
				},
			},
			region: "us-central1",
			expected: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, "z3-highmem-22-standardlssd"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
				scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, "us-central1"),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
				scheduling.NewRequirement(v1alpha1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "22"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "180224"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceFamily, corev1.NodeSelectorOpIn, "z3"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceShape, corev1.NodeSelectorOpIn, "highmem"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGeneration, corev1.NodeSelectorOpIn, "3"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceSize, corev1.NodeSelectorOpIn, "22"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(v1alpha1.LabelGKEAccelerator, corev1.NodeSelectorOpDoesNotExist),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
				scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, "2"),
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.expected.Add(scheduling.NewRequirement(v1alpha1.LabelInstanceBareMetal, corev1.NodeSelectorOpIn, "false"))
			tt.expected.Add(scheduling.NewRequirement(v1alpha1.LabelGKEGPUSharingStrategy, corev1.NodeSelectorOpDoesNotExist))
			tt.expected.Add(scheduling.NewRequirement(v1alpha1.LabelGKEMaxSharedClientsPerGPU, corev1.NodeSelectorOpDoesNotExist))
			got := computeRequirements(tt.mt, tt.offerings, tt.region, tt.ssdCount, nil)

			// Validate keys present in got
			for key := range got {
				if _, ok := tt.expected[key]; !ok {
					// Ignore LabelTopologyZoneID if it wasn't expected (due to auto-generation with random values)
					if key == v1alpha1.LabelTopologyZoneID {
						continue
					}
					if strings.HasPrefix(key, "disk-type.gke.io/") {
						continue
					}
					t.Errorf("Unexpected key in result: %s", key)
				}
			}

			// Validate keys present in expected
			for key, req := range tt.expected {
				gotReq := got.Get(key)
				assert.NotNil(t, gotReq, "requirement %s should exist", key)
				if gotReq != nil {
					assert.Equal(t, req.Operator(), gotReq.Operator(), "operator for %s should match", key)
					if req.Operator() == corev1.NodeSelectorOpIn {
						assert.ElementsMatch(t, req.Values(), gotReq.Values(), "values for %s should match", key)
					}
				}
			}
		})
	}
}

func TestSSDCountVariantsAscending(t *testing.T) {
	cases := []struct {
		name string
		mt   *computepb.MachineType
		want []int
	}{
		{
			name: "configurable n2d at top-of-family vCPU bracket",
			mt:   &computepb.MachineType{Name: lo.ToPtr("n2d-standard-8"), GuestCpus: lo.ToPtr[int32](8)},
			want: []int{0, 1, 2, 4, 8, 16, 24},
		},
		{
			name: "configurable n2 at lower vCPU bracket",
			mt:   &computepb.MachineType{Name: lo.ToPtr("n2-standard-2"), GuestCpus: lo.ToPtr[int32](2)},
			want: []int{0, 1, 2, 4, 8, 16, 24},
		},
		{
			name: "configurable c2 small bracket",
			mt:   &computepb.MachineType{Name: lo.ToPtr("c2-standard-4"), GuestCpus: lo.ToPtr[int32](4)},
			want: []int{0, 1, 2, 4, 8},
		},
		{
			name: "bundled SKU emits the pinned count, no zero",
			mt: &computepb.MachineType{
				Name:             lo.ToPtr("c4d-standard-8-lssd"),
				GuestCpus:        lo.ToPtr[int32](8),
				BundledLocalSsds: &computepb.BundledLocalSsds{PartitionCount: lo.ToPtr[int32](1)},
			},
			want: []int{1},
		},
		{
			name: "no-SSD-only family emits {0}",
			mt:   &computepb.MachineType{Name: lo.ToPtr("e2-medium"), GuestCpus: lo.ToPtr[int32](2)},
			want: []int{0},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ssdCountVariants(tc.mt)
			assert.Equal(t, tc.want, got, "variant slice mismatch")
			for i := 1; i < len(got); i++ {
				assert.Less(t, got[i-1], got[i],
					"emission must be strictly ascending; %v has %d before %d at index %d",
					got, got[i-1], got[i], i)
			}
		})
	}
}

func TestNewInstanceTypeGPUTimeSharing(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	nodeClass := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{GPUSharingConfig: &v1alpha1.GPUSharingConfig{
		Strategy:               v1alpha1.GPUSharingStrategyTimeSharing,
		MaxSharedClientsPerGPU: 4,
	}}}
	offerings := cloudprovider.Offerings{{
		Available: true,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "us-central1-a"),
			scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand),
		),
	}}
	sharedSelector := scheduling.NewRequirements(
		scheduling.NewRequirement(v1alpha1.LabelGKEGPUSharingStrategy, corev1.NodeSelectorOpIn, "time-sharing"),
		scheduling.NewRequirement(v1alpha1.LabelGKEMaxSharedClientsPerGPU, corev1.NodeSelectorOpIn, "4"),
	)

	t.Run("GPU machine advertises shared capacity", func(t *testing.T) {
		mt := &computepb.MachineType{
			Name:      lo.ToPtr("g2-standard-24"),
			GuestCpus: lo.ToPtr[int32](24),
			MemoryMb:  lo.ToPtr[int32](98304),
			Accelerators: []*computepb.Accelerators{{
				GuestAcceleratorType:  lo.ToPtr("nvidia-l4"),
				GuestAcceleratorCount: lo.ToPtr[int32](2),
			}},
		}
		it := NewInstanceType(ctx, mt, nodeClass, "us-central1", offerings, 0)
		require.NotNil(t, it)
		gpuCapacity := it.Capacity[v1alpha1.ResourceNVIDIAGPU]
		assert.Equal(t, int64(8), gpuCapacity.Value())
		assert.Equal(t, "2", it.Requirements.Get(v1alpha1.LabelInstanceGPUCount).Any())
		assert.NoError(t, it.Requirements.Compatible(sharedSelector))
	})

	t.Run("non-GPU machine ignores sharing", func(t *testing.T) {
		mt := &computepb.MachineType{
			Name:      lo.ToPtr("n2-standard-4"),
			GuestCpus: lo.ToPtr[int32](4),
			MemoryMb:  lo.ToPtr[int32](16384),
		}
		it := NewInstanceType(ctx, mt, nodeClass, "us-central1", offerings, 0)
		require.NotNil(t, it)
		gpuCapacity := it.Capacity[v1alpha1.ResourceNVIDIAGPU]
		assert.Equal(t, int64(0), gpuCapacity.Value())
		assert.Equal(t, corev1.NodeSelectorOpDoesNotExist, it.Requirements.Get(v1alpha1.LabelGKEGPUSharingStrategy).Operator())
		assert.Error(t, it.Requirements.Compatible(sharedSelector))
	})
}

func TestListCacheKeyCoversThreadsPerCore(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})

	p := newTestProvider()
	smtOn := &v1alpha1.GCENodeClass{}
	smtOff := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{
		AdvancedMachineFeatures: &v1alpha1.AdvancedMachineFeatures{ThreadsPerCore: lo.ToPtr[int32](1)},
	}}

	_, err := p.List(ctx, smtOn)
	assert.NoError(t, err)
	_, err = p.List(ctx, smtOff)
	assert.NoError(t, err)

	assert.Equal(t, 2, p.staticInstanceTypesCache.ItemCount(),
		"different ThreadsPerCore must produce different static cache entries")
}

func TestNewStaticInstanceTypeThreadsPerCore(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	mt := &computepb.MachineType{Name: lo.ToPtr("n2-standard-16"), GuestCpus: lo.ToPtr[int32](16), MemoryMb: lo.ToPtr[int32](65536)}

	class := func(tpc *int32) *v1alpha1.GCENodeClass {
		nc := &v1alpha1.GCENodeClass{}
		if tpc != nil {
			nc.Spec.AdvancedMachineFeatures = &v1alpha1.AdvancedMachineFeatures{ThreadsPerCore: tpc}
		}
		return nc
	}

	cases := []struct {
		name string
		tpc  *int32
		want int64
	}{
		{name: "unset keeps the machine type's vCPUs", want: 16},
		{name: "two threads keeps the machine type's vCPUs", tpc: lo.ToPtr[int32](2), want: 16},
		{name: "one thread halves the vCPUs the guest sees", tpc: lo.ToPtr[int32](1), want: 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			it := NewStaticInstanceType(ctx, mt, class(tc.tpc), 0)
			require.NotNil(t, it)
			got := it.Capacity[corev1.ResourceCPU]
			assert.Equal(t, tc.want, got.Value())
		})
	}

	t.Run("kube-reserved CPU follows the visible vCPUs", func(t *testing.T) {
		on := NewStaticInstanceType(ctx, mt, class(nil), 0)
		off := NewStaticInstanceType(ctx, mt, class(lo.ToPtr[int32](1)), 0)
		onReserved := on.Overhead.KubeReserved[corev1.ResourceCPU]
		offReserved := off.Overhead.KubeReserved[corev1.ResourceCPU]
		assert.Less(t, offReserved.MilliValue(), onReserved.MilliValue())
	})

	t.Run("a one vCPU type is not halved to zero", func(t *testing.T) {
		tiny := &computepb.MachineType{Name: lo.ToPtr("e2-micro"), GuestCpus: lo.ToPtr[int32](1), MemoryMb: lo.ToPtr[int32](1024)}
		it := NewStaticInstanceType(ctx, tiny, class(lo.ToPtr[int32](1)), 0)
		got := it.Capacity[corev1.ResourceCPU]
		assert.Equal(t, int64(1), got.Value())
	})
}

func withBootDiskSwap(nodeClass *v1alpha1.GCENodeClass, swapGiB int64) *v1alpha1.GCENodeClass {
	out := nodeClass.DeepCopy()
	if nodeClass.Spec.KubeletConfiguration != nil {
		out.Spec.KubeletConfiguration = nodeClass.Spec.KubeletConfiguration.DeepCopy()
	}
	out.Spec.LinuxNodeConfig = &v1alpha1.LinuxNodeConfig{SwapConfig: &v1alpha1.SwapConfig{
		Enabled:         true,
		BootDiskProfile: &v1alpha1.SwapBootDiskProfile{SwapSizeGib: lo.ToPtr(swapGiB)},
	}}
	return out
}

func automaticBootDiskSwap(nodeClass *v1alpha1.GCENodeClass) *v1alpha1.GCENodeClass {
	out := nodeClass.DeepCopy()
	out.Spec.LinuxNodeConfig = &v1alpha1.LinuxNodeConfig{SwapConfig: &v1alpha1.SwapConfig{Enabled: true}}
	return out
}

func ephemeralStorageGiB(quantity resource.Quantity) int64 {
	return quantity.Value() / (1024 * 1024 * 1024)
}

// A boot-disk swap file takes space that the kubelet would otherwise offer to
// pods, so it is reserved from them; the node's capacity is still the disk.
func TestNewStaticInstanceTypeReservesBootDiskSwap(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	n2d := &computepb.MachineType{Name: lo.ToPtr("n2d-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)}
	bootDisk := []v1alpha1.Disk{{Boot: true, SizeGiB: 200, Category: "pd-balanced"}}

	for name, tc := range map[string]struct {
		nodeClass      *v1alpha1.GCENodeClass
		ssdCount       int
		wantWithoutGiB int64
		wantWithGiB    int64
	}{
		// 50GiB of swap leaves 150GiB for pods, whose baseline is 59GiB.
		"boot disk holds ephemeral storage": {
			nodeClass:      &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: bootDisk}},
			wantWithoutGiB: 76,
			wantWithGiB:    109,
		},
		"kubeReserved override is kept and the swap file is added to it": {
			nodeClass: &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: bootDisk, KubeletConfiguration: &v1alpha1.KubeletConfiguration{
				KubeReserved: map[string]v1alpha1.KubeletQuantity{"ephemeral-storage": "20Gi"},
			}}},
			wantWithoutGiB: 20,
			wantWithGiB:    70,
		},
		"raw block Local SSDs leave ephemeral storage on the boot disk": {
			nodeClass:      &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: bootDisk, LocalSsdMode: v1alpha1.LocalSSDModeRawBlock}},
			ssdCount:       2,
			wantWithoutGiB: 76,
			wantWithGiB:    109,
		},
		"ephemeral Local SSDs hold ephemeral storage": {
			nodeClass:      &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: bootDisk, LocalSsdMode: v1alpha1.LocalSSDModeEphemeral}},
			ssdCount:       2,
			wantWithoutGiB: 75,
			// The swap file is on the boot disk, which holds no pod storage.
			wantWithGiB: 75,
		},
	} {
		t.Run(name, func(t *testing.T) {
			without := NewStaticInstanceType(ctx, n2d, tc.nodeClass, tc.ssdCount)
			with := NewStaticInstanceType(ctx, n2d, withBootDiskSwap(tc.nodeClass, 50), tc.ssdCount)

			require.Equal(t, tc.wantWithoutGiB, ephemeralStorageGiB(without.Overhead.KubeReserved[corev1.ResourceEphemeralStorage]))
			require.Equal(t, tc.wantWithGiB, ephemeralStorageGiB(with.Overhead.KubeReserved[corev1.ResourceEphemeralStorage]))
			require.True(t, without.Capacity.StorageEphemeral().Equal(*with.Capacity.StorageEphemeral()),
				"swap must not change the node's ephemeral storage capacity")
		})
	}
}

// TestNewStaticInstanceTypeBootDiskSwapAccounting pins the provider accounting
// for a swap file on the boot disk. The baseline ephemeral-storage reservation
// is resolved against the disk pods can use, and the swap file is then added
// once; the eviction threshold stays on the whole disk. These are provider
// estimates, not measured GKE runtime parity.
func TestNewStaticInstanceTypeBootDiskSwapAccounting(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	n2 := &computepb.MachineType{Name: lo.ToPtr("n2-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)}
	bootDisk := func(sizeGiB int32) []v1alpha1.Disk {
		return []v1alpha1.Disk{{Boot: true, SizeGiB: sizeGiB, Category: "pd-balanced"}}
	}

	for name, tc := range map[string]struct {
		nodeClass        *v1alpha1.GCENodeClass
		wantKubeReserved int64
		wantEviction     int64
		wantUsable       int64
		diskGiB          int64
	}{
		"30GiB disk with 15GiB of swap": {
			nodeClass:        withBootDiskSwap(&v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: bootDisk(30)}}, 15),
			wantKubeReserved: 23, // 8GiB baseline on the remaining 15GiB + 15GiB swap
			wantEviction:     3,  // 10% of the whole disk
			wantUsable:       4,
			diskGiB:          30,
		},
		"50GiB disk with 24GiB of swap": {
			nodeClass:        withBootDiskSwap(&v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: bootDisk(50)}}, 24),
			wantKubeReserved: 37, // 13GiB baseline on the remaining 26GiB + 24GiB swap
			wantEviction:     5,
			wantUsable:       8,
			diskGiB:          50,
		},
		// The half-disk cap keeps a small disk usable: 10GiB of swap leaves
		// 10GiB for pods, whose baseline is 5GiB, so 15GiB reserved.
		"20GiB disk with 10GiB of swap": {
			nodeClass:        withBootDiskSwap(&v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: bootDisk(20)}}, 10),
			wantKubeReserved: 15,
			wantEviction:     2,
			wantUsable:       3,
			diskGiB:          20,
		},
		"explicit 20Gi reservation with 4GiB of swap": {
			nodeClass: withBootDiskSwap(&v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{
				Disks: bootDisk(100),
				KubeletConfiguration: &v1alpha1.KubeletConfiguration{
					KubeReserved: map[string]v1alpha1.KubeletQuantity{"ephemeral-storage": "20Gi"},
				},
			}}, 4),
			wantKubeReserved: 24, // the explicit reservation, then the swap file once
			wantEviction:     10,
			wantUsable:       66,
			diskGiB:          100,
		},
	} {
		t.Run(name, func(t *testing.T) {
			it := NewStaticInstanceType(ctx, n2, tc.nodeClass, 0)
			require.NotNil(t, it)

			require.Equal(t, tc.wantKubeReserved, ephemeralStorageGiB(it.Overhead.KubeReserved[corev1.ResourceEphemeralStorage]))
			require.Equal(t, tc.wantEviction, ephemeralStorageGiB(it.Overhead.EvictionThreshold[corev1.ResourceEphemeralStorage]))
			require.Equal(t, tc.diskGiB, ephemeralStorageGiB(it.Capacity[corev1.ResourceEphemeralStorage]),
				"the swap file does not change the node's capacity")

			usable := ephemeralStorageGiB(it.Capacity[corev1.ResourceEphemeralStorage]) -
				ephemeralStorageGiB(it.Overhead.KubeReserved[corev1.ResourceEphemeralStorage]) -
				ephemeralStorageGiB(it.Overhead.EvictionThreshold[corev1.ResourceEphemeralStorage])
			require.Equal(t, tc.wantUsable, usable)
			require.Positive(t, usable)
		})
	}
}

// TestNewStaticInstanceTypeBootDiskSwapAutomaticSizing checks that the automatic
// size follows each machine's own memory and that the provider materializes the
// default boot disk it estimates with. The baseline reservations are fixed
// values from the documented GKE reservation policy, not recomputed here.
func TestNewStaticInstanceTypeBootDiskSwapAutomaticSizing(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	nodeClass := automaticBootDiskSwap(&v1alpha1.GCENodeClass{})

	for name, tc := range map[string]struct {
		machineType  *computepb.MachineType
		wantBaseline int64
		wantSwapGiB  int64
	}{
		// A 4GiB swap file leaves 96GiB for pods, whose baseline is 40GiB.
		"2GiB machine gets a 4GiB swap file": {
			machineType:  &computepb.MachineType{Name: lo.ToPtr("n2-standard-2"), GuestCpus: lo.ToPtr[int32](2), MemoryMb: lo.ToPtr[int32](2048)},
			wantBaseline: 40,
			wantSwapGiB:  4,
		},
		// A 16GiB swap file leaves 84GiB, whose baseline is 35GiB.
		"8GiB machine gets a 16GiB swap file": {
			machineType:  &computepb.MachineType{Name: lo.ToPtr("n2-standard-2"), GuestCpus: lo.ToPtr[int32](2), MemoryMb: lo.ToPtr[int32](8192)},
			wantBaseline: 35,
			wantSwapGiB:  16,
		},
	} {
		t.Run(name, func(t *testing.T) {
			it := NewStaticInstanceType(ctx, tc.machineType, nodeClass, 0)
			require.NotNil(t, it)
			require.Equal(t, int64(100), ephemeralStorageGiB(it.Capacity[corev1.ResourceEphemeralStorage]),
				"swap nodes without a configured boot disk use the provider's default boot disk")
			require.Equal(t, tc.wantBaseline+tc.wantSwapGiB,
				ephemeralStorageGiB(it.Overhead.KubeReserved[corev1.ResourceEphemeralStorage]))
		})
	}
}

// TestNewStaticInstanceTypeSkipsUnlaunchableBootDiskSwapCandidates protects the
// scheduler from advertising a machine whose swap file the provider cannot size
// or place.
func TestNewStaticInstanceTypeSkipsUnlaunchableBootDiskSwapCandidates(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	tiny := &computepb.MachineType{Name: lo.ToPtr("n2-standard-2"), GuestCpus: lo.ToPtr[int32](2), MemoryMb: lo.ToPtr[int32](1023)}
	n2 := &computepb.MachineType{Name: lo.ToPtr("n2-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)}
	unknownFamily := &computepb.MachineType{Name: lo.ToPtr("madeup-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)}

	require.Nil(t, NewStaticInstanceType(ctx, tiny, automaticBootDiskSwap(&v1alpha1.GCENodeClass{}), 0),
		"memory below 1GiB cannot produce a positive automatic size")
	require.Nil(t, NewStaticInstanceType(ctx, unknownFamily, automaticBootDiskSwap(&v1alpha1.GCENodeClass{}), 0),
		"a family without disk compatibility cannot get a default boot disk")

	oversize := withBootDiskSwap(&v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{
		Disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 20}},
	}}, 11)
	require.Nil(t, NewStaticInstanceType(ctx, n2, oversize, 0), "an oversize swap file must not be scheduled")

	// The same machines still schedule without swap, so the filter applies to
	// the swap configuration rather than to the machine.
	require.NotNil(t, NewStaticInstanceType(ctx, tiny, &v1alpha1.GCENodeClass{}, 0))
	require.NotNil(t, NewStaticInstanceType(ctx, n2, &v1alpha1.GCENodeClass{}, 0))
}

func TestListCacheKeyCoversBootDiskSwap(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()
	base := &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{
		Disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 200, Category: "hyperdisk-balanced"}},
	}}

	reserved := func(nodeClass *v1alpha1.GCENodeClass) int64 {
		its, err := p.List(ctx, nodeClass)
		require.NoError(t, err)
		require.NotEmpty(t, its)
		return ephemeralStorageGiB(its[0].Overhead.KubeReserved[corev1.ResourceEphemeralStorage])
	}

	small, large, automatic := withBootDiskSwap(base, 1), withBootDiskSwap(base, 50), automaticBootDiskSwap(base)
	smallReserved, largeReserved, automaticReserved := reserved(small), reserved(large), reserved(automatic)

	require.NotEqual(t, smallReserved, largeReserved, "a different explicit swap size must not reuse the cached reservation")
	require.NotEqual(t, smallReserved, automaticReserved, "an automatic size must not reuse an explicit size's reservation")
	require.Equal(t, smallReserved, reserved(small), "one configuration keeps returning its own reservation")
}

func TestBuildInstanceTypeOfferings(t *testing.T) {
	types := []*computepb.MachineType{
		{Name: lo.ToPtr("n2-standard-4"), Zone: lo.ToPtr("projects/test/zones/us-east4-a")},
		{Name: lo.ToPtr("n2-standard-4"), Zone: lo.ToPtr("projects/test/zones/us-east4-b")},
		{Name: lo.ToPtr("c2d-highcpu-8"), Zone: lo.ToPtr("us-east4-c")},
		{Name: nil, Zone: lo.ToPtr("us-east4-a")},
		{Name: lo.ToPtr("missing-zone"), Zone: nil},
	}

	offerings := buildInstanceTypeOfferings(types)
	assert.Len(t, offerings, 2)
	assert.ElementsMatch(t, []string{"us-east4-a", "us-east4-b"}, offerings["n2-standard-4"].UnsortedList())
	assert.ElementsMatch(t, []string{"us-east4-c"}, offerings["c2d-highcpu-8"].UnsortedList())
}

func TestWaitForInstanceTypes(t *testing.T) {
	p := &DefaultProvider{firstRefreshDone: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorContains(t, p.waitForInstanceTypes(ctx), "waiting for instance types")

	p.muInstanceTypesInfo.Lock()
	p.instanceTypesByName = map[string]*computepb.MachineType{"n2-standard-4": {Name: lo.ToPtr("n2-standard-4")}}
	p.firstRefreshOnce.Do(func() { close(p.firstRefreshDone) })
	p.muInstanceTypesInfo.Unlock()
	assert.NoError(t, p.waitForInstanceTypes(context.Background()))
}

func newUnrefreshedProvider(t *testing.T, aggregatedList http.HandlerFunc) *DefaultProvider {
	t.Helper()
	srv := httptest.NewServer(aggregatedList)
	t.Cleanup(srv.Close)
	client, err := compute.NewMachineTypesRESTClient(context.Background(), option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	p := newTestProvider()
	p.authOptions.ProjectID = "test"
	p.machineTypesClient = client
	p.kubeClient = &fakeKubeClient{}
	p.instanceTypesByName = nil
	p.instanceTypesOfferings = map[string]sets.Set[string]{}
	p.firstRefreshDone = make(chan struct{})
	return p
}

func listAsync(ctx context.Context, p *DefaultProvider) <-chan listResult {
	listed := make(chan listResult, 1)
	go func() {
		its, err := p.List(ctx, &v1alpha1.GCENodeClass{})
		listed <- listResult{its, err}
	}()
	return listed
}

type listResult struct {
	instanceTypes []*cloudprovider.InstanceType
	err           error
}

func TestListWaitsForFirstRefresh(t *testing.T) {
	p := newUnrefreshedProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"items":{"zones/us-central1-a":{"machineTypes":[{"name":"n2-standard-4","zone":"us-central1-a","guestCpus":4,"memoryMb":16384}]}}}`)
	})

	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	listed := listAsync(ctx, p)

	select {
	case <-listed:
		t.Fatal("List returned before the first refresh")
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, p.UpdateInstanceTypes(ctx))

	select {
	case res := <-listed:
		require.NoError(t, res.err)
		it, ok := lo.Find(res.instanceTypes, func(it *cloudprovider.InstanceType) bool { return it.Name == "n2-standard-4" })
		require.True(t, ok, "List must return the refreshed machine type")
		assert.NotEmpty(t, it.Offerings.Available(), "the refreshed machine type must carry its zonal offerings")
	case <-time.After(5 * time.Second):
		t.Fatal("List did not return after the first refresh")
	}
}

func TestListFailsWhenFirstRefreshFails(t *testing.T) {
	p := newUnrefreshedProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"code":403,"message":"permission denied"}}`, http.StatusForbidden)
	})

	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	listed := listAsync(ctx, p)

	require.Error(t, p.UpdateInstanceTypes(ctx))

	select {
	case res := <-listed:
		require.EqualError(t, res.err, "no instance types found")
	case <-time.After(5 * time.Second):
		t.Fatal("List hung after the first refresh failed")
	}
}

// Core admits a pod to a NodePool that does not define a label only when the
// label is well known, then keeps the offerings compatible with the pod. Both
// steps must hold for a selector on the GKE provisioning labels to choose the
// capacity type that Karpenter launches.
func TestOfferingsFollowGKEProvisioningLabelSelectors(t *testing.T) {
	p := &DefaultProvider{}
	offerings := cloudprovider.Offerings{
		p.createOffering("us-central1-a", karpv1.CapacityTypeSpot, 0.05, true),
		p.createOffering("us-central1-a", karpv1.CapacityTypeOnDemand, 0.2, true),
	}
	nodePool := scheduling.NewRequirements(
		scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeSpot, karpv1.CapacityTypeOnDemand),
	)

	for name, tc := range map[string]struct {
		selector *scheduling.Requirement
		want     []string
	}{
		"gke-spot true": {
			selector: scheduling.NewRequirement(v1alpha1.LabelGKESpot, corev1.NodeSelectorOpIn, "true"),
			want:     []string{karpv1.CapacityTypeSpot},
		},
		"gke-spot exists": {
			selector: scheduling.NewRequirement(v1alpha1.LabelGKESpot, corev1.NodeSelectorOpExists),
			want:     []string{karpv1.CapacityTypeSpot},
		},
		"gke-spot does not exist": {
			selector: scheduling.NewRequirement(v1alpha1.LabelGKESpot, corev1.NodeSelectorOpDoesNotExist),
			want:     []string{karpv1.CapacityTypeOnDemand},
		},
		"gke-spot not true": {
			selector: scheduling.NewRequirement(v1alpha1.LabelGKESpot, corev1.NodeSelectorOpNotIn, "true"),
			want:     []string{karpv1.CapacityTypeOnDemand},
		},
		"gke-provisioning spot": {
			selector: scheduling.NewRequirement(v1alpha1.LabelGKEProvisioning, corev1.NodeSelectorOpIn, "spot"),
			want:     []string{karpv1.CapacityTypeSpot},
		},
		"gke-provisioning standard": {
			selector: scheduling.NewRequirement(v1alpha1.LabelGKEProvisioning, corev1.NodeSelectorOpIn, "standard"),
			want:     []string{karpv1.CapacityTypeOnDemand},
		},
		"gke-provisioning not spot": {
			selector: scheduling.NewRequirement(v1alpha1.LabelGKEProvisioning, corev1.NodeSelectorOpNotIn, "spot"),
			want:     []string{karpv1.CapacityTypeOnDemand},
		},
		"gke-provisioning with a value GKE does not use": {
			selector: scheduling.NewRequirement(v1alpha1.LabelGKEProvisioning, corev1.NodeSelectorOpIn, "on-demand"),
			want:     []string{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			pod := scheduling.NewRequirements(tc.selector)
			require.NoError(t, nodePool.Compatible(pod, scheduling.AllowUndefinedWellKnownLabels))

			nodeClaim := scheduling.NewRequirements(nodePool.Values()...)
			nodeClaim.Add(pod.Values()...)
			got := lo.Map(offerings.Compatible(nodeClaim), func(o *cloudprovider.Offering, _ int) string { return o.CapacityType() })
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestListUsesDiscoveredMemoryCapacity(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()

	const machineMemory = int64(16384) * 1024 * 1024
	totalBytes := float64(machineMemory)
	estimate := machineMemory - int64(totalBytes*0.07)

	nodeClass := func(sourceImage string) *v1alpha1.GCENodeClass {
		return &v1alpha1.GCENodeClass{Status: v1alpha1.GCENodeClassStatus{Images: []v1alpha1.Image{{
			SourceImage: sourceImage,
			Requirements: []corev1.NodeSelectorRequirement{
				{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"amd64"}},
			},
		}}}}
	}
	current := nodeClass("projects/p/global/images/current")

	listedMemory := func(nc *v1alpha1.GCENodeClass) int64 {
		instanceTypes, err := p.List(ctx, nc)
		require.NoError(t, err)
		require.NotEmpty(t, instanceTypes)
		memory := instanceTypes[0].Capacity[corev1.ResourceMemory]
		for _, it := range instanceTypes {
			capacity := it.Capacity[corev1.ResourceMemory]
			require.Equal(t, memory.Value(), capacity.Value())
			reserved := it.Overhead.Total()[corev1.ResourceMemory]
			allocatable := it.Allocatable()[corev1.ResourceMemory]
			require.Equal(t, capacity.Value()-reserved.Value(), allocatable.Value())
		}
		return memory.Value()
	}
	register := func(imageID string, memory int64) {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-4"}},
			Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
				corev1.ResourceMemory: *resource.NewQuantity(memory, resource.BinarySI),
			}},
		}
		nodeClaim := &karpv1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-4"}},
			Status:     karpv1.NodeClaimStatus{ImageID: imageID},
		}
		require.NoError(t, p.UpdateInstanceTypeCapacityFromNode(ctx, node, nodeClaim, current))
	}

	require.Equal(t, estimate, listedMemory(current))

	register("projects/p/global/images/previous", estimate-3000)
	register("", estimate-3000)
	register("projects/p/global/images/current", 0)
	require.Equal(t, estimate, listedMemory(current), "nodes that do not report memory for the selected image are ignored")

	register("https://www.googleapis.com/compute/v1/projects/p/global/images/current", estimate-1000)
	require.Equal(t, estimate-1000, listedMemory(current), "an overestimate is replaced")
	require.Equal(t, estimate, listedMemory(nodeClass("projects/p/global/images/next")), "another image keeps the estimate")

	register("projects/p/global/images/current", estimate+1000)
	require.Equal(t, estimate-1000, listedMemory(current), "the smallest observed capacity is kept")

	register("projects/p/global/images/current", estimate-2000)
	require.Equal(t, estimate-2000, listedMemory(current))
}

func TestListRaisesUnderestimatedMemoryCapacity(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.5})
	p := newTestProvider()
	nodeClass := &v1alpha1.GCENodeClass{Status: v1alpha1.GCENodeClassStatus{Images: []v1alpha1.Image{{SourceImage: "projects/p/global/images/current"}}}}

	require.NoError(t, p.UpdateInstanceTypeCapacityFromNode(ctx,
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-4"}},
			Status:     corev1.NodeStatus{Capacity: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("15Gi")}},
		},
		&karpv1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-4"}},
			Status:     karpv1.NodeClaimStatus{ImageID: "projects/p/global/images/current"},
		},
		nodeClass))

	instanceTypes, err := p.List(ctx, nodeClass)
	require.NoError(t, err)
	require.NotEmpty(t, instanceTypes)
	for _, it := range instanceTypes {
		capacity := it.Capacity[corev1.ResourceMemory]
		require.Equal(t, "15Gi", capacity.String())
	}
}

func registerCapacity(ctx context.Context, t *testing.T, p *DefaultProvider, nodeClass *v1alpha1.GCENodeClass, nodeType string, memory int64) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelInstanceTypeStable: nodeType}},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
			corev1.ResourceMemory: *resource.NewQuantity(memory, resource.BinarySI),
		}},
	}
	nodeClaim := &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-4"}},
		Status:     karpv1.NodeClaimStatus{ImageID: "projects/p/global/images/current"},
	}
	require.NoError(t, p.UpdateInstanceTypeCapacityFromNode(ctx, node, nodeClaim, nodeClass))
}

func TestDiscoveredMemoryCapacityBounds(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	nodeClass := &v1alpha1.GCENodeClass{Status: v1alpha1.GCENodeClassStatus{Images: []v1alpha1.Image{{SourceImage: "projects/p/global/images/current"}}}}

	const machineMemory = int64(16384) * 1024 * 1024
	const lowest = machineMemory / 4 * 3
	totalBytes := float64(machineMemory)
	estimate := machineMemory - int64(totalBytes*0.07)

	for _, tc := range []struct {
		name     string
		observed int64
		want     int64
	}{
		{"almost nothing", 10 * 1024 * 1024, estimate},
		{"below the lowest plausible", lowest - 1, estimate},
		{"the lowest plausible", lowest, lowest},
		{"the machine memory", machineMemory, machineMemory},
		{"above the machine memory", machineMemory + 1, estimate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestProvider()

			registerCapacity(ctx, t, p, nodeClass, "n2-standard-4", tc.observed)

			instanceTypes, err := p.List(ctx, nodeClass)
			require.NoError(t, err)
			require.NotEmpty(t, instanceTypes)
			memory := instanceTypes[0].Capacity[corev1.ResourceMemory]
			require.Equal(t, tc.want, memory.Value())
		})
	}
}

func TestListFiltersInstanceTypesByExplicitDiskCategory(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()
	for _, name := range []string{"n4-standard-4", "e2-standard-4", "zz9-standard-4"} {
		p.instanceTypesByName[name] = &computepb.MachineType{Name: lo.ToPtr(name), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)}
		p.instanceTypesOfferings[name] = sets.New("us-central1-a")
	}

	for _, tc := range []struct {
		name  string
		disks []v1alpha1.Disk
		want  []string
	}{
		{name: "no disks", want: []string{"e2-standard-4", "n2-standard-4", "n4-standard-4", "zz9-standard-4"}},
		{name: "boot disk without category", disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 50}}, want: []string{"e2-standard-4", "n2-standard-4", "n4-standard-4", "zz9-standard-4"}},
		{name: "pd-balanced boot disk", disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 50, Category: "pd-balanced"}}, want: []string{"e2-standard-4", "n2-standard-4", "zz9-standard-4"}},
		{name: "hyperdisk-balanced boot disk", disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 50, Category: "hyperdisk-balanced"}}, want: []string{"e2-standard-4", "n2-standard-4", "n4-standard-4", "zz9-standard-4"}},
		{name: "hyperdisk-extreme data disk", disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 50}, {SizeGiB: 100, Category: "hyperdisk-extreme"}}, want: []string{"n2-standard-4", "zz9-standard-4"}},
		{name: "retired local-ssd disk", disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 50, Category: "pd-balanced"}, {SizeGiB: 375, Category: "local-ssd"}}, want: []string{"e2-standard-4", "n2-standard-4", "zz9-standard-4"}},
		{name: "pd-ssd data disk", disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 50}, {SizeGiB: 100, Category: "pd-ssd"}}, want: []string{"e2-standard-4", "n2-standard-4", "zz9-standard-4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			its, err := p.List(ctx, &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: tc.disks}})
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, lo.Uniq(lo.Map(its, func(it *cloudprovider.InstanceType, _ int) string { return it.Name })))
		})
	}
}

func TestDiscoveredMemoryCapacityFollowsNodeClaimInstanceType(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	nodeClass := &v1alpha1.GCENodeClass{Status: v1alpha1.GCENodeClassStatus{Images: []v1alpha1.Image{{SourceImage: "projects/p/global/images/current"}}}}
	p := newTestProvider()

	registerCapacity(ctx, t, p, nodeClass, "e2-micro", 15*1024*1024*1024)

	instanceTypes, err := p.List(ctx, nodeClass)
	require.NoError(t, err)
	require.NotEmpty(t, instanceTypes)
	memory := instanceTypes[0].Capacity[corev1.ResourceMemory]
	require.Equal(t, "15Gi", memory.String())
}

func TestDiscoveredMemoryCapacityRecomputesEvictionThreshold(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	nodeClass := &v1alpha1.GCENodeClass{
		Spec: v1alpha1.GCENodeClassSpec{KubeletConfiguration: &v1alpha1.KubeletConfiguration{
			EvictionHard: map[string]v1alpha1.KubeletQuantity{"memory.available": "10%"},
		}},
		Status: v1alpha1.GCENodeClassStatus{Images: []v1alpha1.Image{{SourceImage: "projects/p/global/images/current"}}},
	}
	p := newTestProvider()
	evictionFor := func() (int64, int64) {
		instanceTypes, err := p.List(ctx, nodeClass)
		require.NoError(t, err)
		require.NotEmpty(t, instanceTypes)
		capacity := instanceTypes[0].Capacity[corev1.ResourceMemory]
		eviction := instanceTypes[0].Overhead.EvictionThreshold[corev1.ResourceMemory]
		reserved := instanceTypes[0].Overhead.Total()[corev1.ResourceMemory]
		allocatable := instanceTypes[0].Allocatable()[corev1.ResourceMemory]
		require.Equal(t, capacity.Value()-reserved.Value(), allocatable.Value())
		return capacity.Value(), eviction.Value()
	}
	tenPercent := func(v int64) int64 { return int64(math.Ceil(float64(v) * 10 / 100)) }

	estimate, eviction := evictionFor()
	require.Equal(t, tenPercent(estimate), eviction)

	const observed = int64(16000) * 1024 * 1024
	registerCapacity(ctx, t, p, nodeClass, "n2-standard-4", observed)

	capacity, eviction := evictionFor()
	require.Equal(t, observed, capacity)
	require.Equal(t, tenPercent(observed), eviction)
}

func TestDiscoveredMemoryCapacityWaitsForNodeClassImages(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	nodeClass := &v1alpha1.GCENodeClass{}
	p := newTestProvider()
	node := &corev1.Node{Status: corev1.NodeStatus{Capacity: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("15Gi")}}}
	nodeClaim := &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-4"}},
		Status:     karpv1.NodeClaimStatus{ImageID: "projects/p/global/images/current"},
	}

	require.Error(t, p.UpdateInstanceTypeCapacityFromNode(ctx, node, nodeClaim, nodeClass))

	nodeClass.Status.Images = []v1alpha1.Image{{SourceImage: "projects/p/global/images/current"}}
	require.NoError(t, p.UpdateInstanceTypeCapacityFromNode(ctx, node, nodeClaim, nodeClass))
	instanceTypes, err := p.List(ctx, nodeClass)
	require.NoError(t, err)
	require.NotEmpty(t, instanceTypes)
	memory := instanceTypes[0].Capacity[corev1.ResourceMemory]
	require.Equal(t, "15Gi", memory.String())
}

func TestDiscoveredMemoryCapacityWaitsForTheCatalog(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	nodeClass := &v1alpha1.GCENodeClass{Status: v1alpha1.GCENodeClassStatus{Images: []v1alpha1.Image{{SourceImage: "projects/p/global/images/current"}}}}

	for name, catalog := range map[string]map[string]*computepb.MachineType{
		"no instance types":       nil,
		"instance type not in it": {"e2-micro": {Name: lo.ToPtr("e2-micro"), MemoryMb: lo.ToPtr[int32](1024)}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newTestProvider()
			loaded := p.instanceTypesByName
			p.instanceTypesByName = catalog

			require.Error(t, p.UpdateInstanceTypeCapacityFromNode(ctx,
				&corev1.Node{Status: corev1.NodeStatus{Capacity: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("15Gi")}}},
				&karpv1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{corev1.LabelInstanceTypeStable: "n2-standard-4"}},
					Status:     karpv1.NodeClaimStatus{ImageID: "projects/p/global/images/current"},
				},
				nodeClass))

			p.instanceTypesByName = loaded
			registerCapacity(ctx, t, p, nodeClass, "n2-standard-4", 15*1024*1024*1024)
			instanceTypes, err := p.List(ctx, nodeClass)
			require.NoError(t, err)
			require.NotEmpty(t, instanceTypes)
			memory := instanceTypes[0].Capacity[corev1.ResourceMemory]
			require.Equal(t, "15Gi", memory.String())
		})
	}
}

func TestListDisablesOfferingsOfRejectedDiskTypes(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	p := newTestProvider()
	p.instanceTypesByName["n4-standard-4"] = &computepb.MachineType{Name: lo.ToPtr("n4-standard-4"), GuestCpus: lo.ToPtr[int32](4), MemoryMb: lo.ToPtr[int32](16384)}
	p.instanceTypesOfferings["n4-standard-4"] = sets.New("us-central1-a")

	available := func(category v1alpha1.DiskCategory) []string {
		its, err := p.List(ctx, &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 50, Category: category}}}})
		require.NoError(t, err)
		return lo.Uniq(lo.FilterMap(its, func(it *cloudprovider.InstanceType, _ int) (string, bool) {
			return it.Name, len(it.Offerings.Launchable()) > 0
		}))
	}
	require.ElementsMatch(t, []string{"n2-standard-4", "n4-standard-4"}, available("hyperdisk-balanced"))

	p.unavailableOfferings.MarkDiskTypeRejected(ctx, "n2", "hyperdisk-balanced", time.Hour)

	require.Equal(t, []string{"n4-standard-4"}, available("hyperdisk-balanced"))
	its, err := p.List(ctx, &v1alpha1.GCENodeClass{Spec: v1alpha1.GCENodeClassSpec{Disks: []v1alpha1.Disk{{Boot: true, SizeGiB: 50, Category: "hyperdisk-balanced"}}}})
	require.NoError(t, err)
	for _, it := range its {
		for _, offering := range it.Offerings {
			require.Equal(t, it.Name != "n2-standard-4", offering.Compatible,
				"a disk the machine type rejects is a NodeClass incompatibility, not capacity that may return")
		}
	}
	require.Equal(t, []string{"n2-standard-4"}, available("pd-balanced"), "node classes with other disks keep the machine type")
}
