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

package cloudprovider

import (
	"context"
	"fmt"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpcloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/events"
	karpopts "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/operator/options"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/instance"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/instancetype"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/utils"
)

func TestInstanceToNodeClaimPropagatesBareMetalLabel(t *testing.T) {
	ctx := options.ToContext(context.Background(), &options.Options{VMMemoryOverheadPercent: 0.07})
	for _, tt := range []struct {
		name      string
		bareMetal string
	}{
		{name: "c4a-highmem-96-metal", bareMetal: "true"},
		{name: "c4a-highmem-96", bareMetal: "false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mt := &computepb.MachineType{
				Name:      lo.ToPtr(tt.name),
				GuestCpus: lo.ToPtr[int32](96),
				MemoryMb:  lo.ToPtr[int32](768 * 1024),
			}
			it := instancetype.NewInstanceType(ctx, mt, &v1alpha1.GCENodeClass{}, "us-central1", karpcloudprovider.Offerings{}, 0)
			require.NotNil(t, it)
			nc := (&CloudProvider{}).instanceToNodeClaim(&instance.Instance{Type: tt.name, Location: "us-central1-a"}, it)
			require.Equal(t, tt.bareMetal, nc.Labels[v1alpha1.LabelInstanceBareMetal],
				"the computed selector must reach the NodeClaim so core can copy it to the Node")
		})
	}
}

// Core matches pending pods against a launched NodeClaim by its labels until the
// Node registers, so a pod that selects a GKE provisioning label must find it there.
func TestInstanceToNodeClaim_SetsGKEProvisioningLabels(t *testing.T) {
	t.Parallel()

	spot := (&CloudProvider{}).instanceToNodeClaim(&instance.Instance{CapacityType: karpv1.CapacityTypeSpot}, nil)
	require.Equal(t, "spot", spot.Labels[v1alpha1.LabelGKEProvisioning])
	require.Equal(t, "true", spot.Labels[v1alpha1.LabelGKESpot])

	onDemand := (&CloudProvider{}).instanceToNodeClaim(&instance.Instance{CapacityType: karpv1.CapacityTypeOnDemand}, nil)
	require.Equal(t, "standard", onDemand.Labels[v1alpha1.LabelGKEProvisioning])
	require.NotContains(t, onDemand.Labels, v1alpha1.LabelGKESpot)
}

func TestInstanceToNodeClaim_PropagatesClusterLocationLabel(t *testing.T) {
	t.Parallel()

	inst := &instance.Instance{
		Name:      "test-node",
		ProjectID: "my-project",
		Location:  "us-central1-f",
		Labels:    map[string]string{utils.LabelClusterLocationKey: "us-central1-f"},
	}

	nc := (&CloudProvider{}).instanceToNodeClaim(inst, nil)

	require.Equal(t, "us-central1-f", nc.Labels[utils.LabelClusterLocationKey],
		"cluster-location label must be propagated from instance to NodeClaim so the GC controller can inspect it")
}

func TestInstanceToNodeClaim_AbsentClusterLocationLabelNotInvented(t *testing.T) {
	t.Parallel()

	// Legacy instances (created before this label was introduced) must not have
	// the label invented in their synthetic NodeClaim — the GC controller relies
	// on label absence to identify and skip these pre-migration nodes.
	inst := &instance.Instance{
		Name:         "legacy-node",
		ProjectID:    "my-project",
		Location:     "us-central1-f",
		CreationTime: time.Now().Add(-5 * time.Minute),
		Labels:       map[string]string{},
	}

	nc := (&CloudProvider{}).instanceToNodeClaim(inst, nil)

	_, hasLabel := nc.Labels[utils.LabelClusterLocationKey]
	require.False(t, hasLabel,
		"NodeClaim built from a label-less instance must not carry cluster-location; GC skip depends on its absence")
}

func TestDelete_ReturnsNodeClaimNotFoundWhenProviderIDEmpty(t *testing.T) {
	t.Parallel()

	// Without the guard in Delete, the call reaches parseGCEProviderID("") which errors,
	// causing karpenter to retry termination forever so the finalizer never clears.
	nc := &karpv1.NodeClaim{Status: karpv1.NodeClaimStatus{ProviderID: ""}}

	err := (&CloudProvider{}).Delete(context.Background(), nc)

	require.True(t, karpcloudprovider.IsNodeClaimNotFoundError(err),
		"empty providerID must signal NotFound so karpenter clears the finalizer; got %v", err)
}

func variantInstanceType(name string, count string) *karpcloudprovider.InstanceType {
	return &karpcloudprovider.InstanceType{
		Name: name,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(v1alpha1.LabelInstanceLocalSsdCount, corev1.NodeSelectorOpIn, count),
		),
	}
}

func instanceWithSSDLabel(instanceType, count string) *instance.Instance {
	return &instance.Instance{
		Type:      instanceType,
		NumericID: 4321,
		Labels: map[string]string{
			utils.SanitizeGCELabelValue(v1alpha1.LabelInstanceLocalSsdCount): count,
		},
	}
}

func TestInstanceTypesForScheduling(t *testing.T) {
	t.Parallel()

	catalog := []*karpcloudprovider.InstanceType{
		variantInstanceType("n2d-standard-8", "0"),
		variantInstanceType("n2d-standard-8", "2"),
		variantInstanceType("n2d-standard-8", "4"),
		variantInstanceType("c4-standard-4-lssd", "1"),
		variantInstanceType("e2-standard-4", "0"),
	}
	counts := func(instanceTypes []*karpcloudprovider.InstanceType) []string {
		result := make([]string, 0, len(instanceTypes))
		for _, instanceType := range instanceTypes {
			result = append(result, instanceType.Name+":"+instanceType.Requirements.Get(v1alpha1.LabelInstanceLocalSsdCount).Any())
		}
		return result
	}

	t.Run("key absent exposes configurable count zero and keeps fixed shapes", func(t *testing.T) {
		t.Parallel()
		got := instanceTypesForScheduling(&karpv1.NodePool{}, catalog)
		require.Equal(t, []string{"n2d-standard-8:0", "c4-standard-4-lssd:1", "e2-standard-4:0"}, counts(got))
		require.Len(t, catalog, 5, "the cached full catalog must not be mutated")
	})

	t.Run("spec requirement declares configurable SSD opt in", func(t *testing.T) {
		t.Parallel()
		pool := &karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{
			Key: v1alpha1.LabelInstanceLocalSsdCount, Operator: corev1.NodeSelectorOpGt, Values: []string{"0"},
		}}}}}}
		got := instanceTypesForScheduling(pool, catalog)
		require.Equal(t, counts(catalog), counts(got))
	})

	t.Run("template label declares configurable SSD opt in", func(t *testing.T) {
		t.Parallel()
		pool := &karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{
			ObjectMeta: karpv1.ObjectMeta{Labels: map[string]string{v1alpha1.LabelInstanceLocalSsdCount: "4"}},
		}}}
		got := instanceTypesForScheduling(pool, catalog)
		require.Equal(t, counts(catalog), counts(got))
	})
}

func TestMatchVariantForInstance_ByGCELabel(t *testing.T) {
	t.Parallel()
	its := []*karpcloudprovider.InstanceType{
		variantInstanceType("n2d-standard-8", "0"),
		variantInstanceType("n2d-standard-8", "1"),
		variantInstanceType("n2d-standard-8", "2"),
		variantInstanceType("n2d-standard-8", "4"),
	}
	got, ok := matchVariantForInstance(its, instanceWithSSDLabel("n2d-standard-8", "2"))
	require.True(t, ok)
	req := got.Requirements.Get(v1alpha1.LabelInstanceLocalSsdCount)
	require.Equal(t, "2", req.Any(),
		"must pick the variant whose ssd-count requirement matches the instance's GCE label")
}

func TestMatchVariantForInstance_AbsentLabelFallsBackToFirstNameMatch(t *testing.T) {
	t.Parallel()
	its := []*karpcloudprovider.InstanceType{
		variantInstanceType("n2d-standard-8", "0"),
		variantInstanceType("n2d-standard-8", "2"),
	}
	inst := &instance.Instance{Type: "n2d-standard-8"}
	got, ok := matchVariantForInstance(its, inst)
	require.True(t, ok)
	req := got.Requirements.Get(v1alpha1.LabelInstanceLocalSsdCount)
	require.Equal(t, "0", req.Any(),
		"missing SSD-count label must fall back to the first Name-match variant")
}

func TestMatchVariantForInstance_UnknownLabelValueFallsBack(t *testing.T) {
	t.Parallel()
	its := []*karpcloudprovider.InstanceType{
		variantInstanceType("n2d-standard-8", "0"),
		variantInstanceType("n2d-standard-8", "2"),
	}
	got, ok := matchVariantForInstance(its, instanceWithSSDLabel("n2d-standard-8", "99"))
	require.True(t, ok)
	req := got.Requirements.Get(v1alpha1.LabelInstanceLocalSsdCount)
	require.Equal(t, "0", req.Any())
}

type existingInstanceProvider struct {
	instance.Provider
	inst *instance.Instance
}

func (p existingInstanceProvider) Create(context.Context, *v1alpha1.GCENodeClass, *karpv1.NodeClaim, []*karpcloudprovider.InstanceType) (*instance.Instance, error) {
	return p.inst, nil
}

func TestCreateMatchesAdoptedCountOutsideFilteredCandidates(t *testing.T) {
	t.Parallel()

	zero := variantInstanceType("n2d-standard-8", "0")
	two := variantInstanceType("n2d-standard-8", "2")
	for _, it := range []*karpcloudprovider.InstanceType{zero, two} {
		it.Overhead = &karpcloudprovider.InstanceTypeOverhead{}
		it.Offerings = karpcloudprovider.Offerings{&karpcloudprovider.Offering{Available: true, Compatible: true, Requirements: scheduling.NewRequirements()}}
	}
	zero.Capacity = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("50Gi")}
	two.Capacity = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("700Gi")}

	nodeClass := &v1alpha1.GCENodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	nodeClass.StatusConditions().SetTrue(v1alpha1.ConditionTypeImagesReady)
	nodeClass.StatusConditions().SetTrue(v1alpha1.ConditionTypeNodePoolTemplateReady)
	claim := &karpv1.NodeClaim{Spec: karpv1.NodeClaimSpec{
		NodeClassRef: &karpv1.NodeClassReference{Group: "karpenter.k8s.gcp", Kind: "GCENodeClass", Name: "default"},
		Resources:    karpv1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("80Gi")}},
	}}

	for _, tc := range []struct {
		name, count string
		wantError   bool
	}{
		{name: "count filtered by current resources", count: "0"},
		{name: "count absent from full catalog", count: "99", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inst := instanceWithSSDLabel("n2d-standard-8", tc.count)
			inst.Name = "karpenter-claim"
			provider := New(reproClient{nodeClass: nodeClass}, reproEvents{}, reproTypes{variants: []*karpcloudprovider.InstanceType{zero, two}}, existingInstanceProvider{inst: inst}, nil)
			got, err := provider.Create(karpopts.ToContext(context.Background(), &karpopts.Options{}), claim)
			if tc.wantError {
				require.ErrorContains(t, err, "local SSD count")
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "0", got.Labels[v1alpha1.LabelInstanceLocalSsdCount], "adoption must use the VM's count even when the current NodeClass filters its variant")
		})
	}
}

type failingInstanceProvider struct {
	instance.Provider
	err error
}

func (p failingInstanceProvider) Create(context.Context, *v1alpha1.GCENodeClass, *karpv1.NodeClaim, []*karpcloudprovider.InstanceType) (*instance.Instance, error) {
	return nil, p.err
}

type capturingEvents struct{ published []events.Event }

func (c *capturingEvents) Publish(evts ...events.Event) { c.published = append(c.published, evts...) }

// TestCreatePublishesBootDiskTooSmallEvent protects the operator signal for a boot disk GCE rejects
// as smaller than its image: a Warning event on the NodeClaim, and none for other launch failures.
func TestCreatePublishesBootDiskTooSmallEvent(t *testing.T) {
	t.Parallel()

	it := variantInstanceType("n2d-standard-8", "0")
	it.Overhead = &karpcloudprovider.InstanceTypeOverhead{}
	it.Offerings = karpcloudprovider.Offerings{&karpcloudprovider.Offering{Available: true, Compatible: true, Requirements: scheduling.NewRequirements()}}
	nodeClass := &v1alpha1.GCENodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	nodeClass.StatusConditions().SetTrue(v1alpha1.ConditionTypeImagesReady)
	nodeClass.StatusConditions().SetTrue(v1alpha1.ConditionTypeNodePoolTemplateReady)
	claim := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", UID: "uid"}, Spec: karpv1.NodeClaimSpec{
		NodeClassRef: &karpv1.NodeClassReference{Group: "karpenter.k8s.gcp", Kind: "GCENodeClass", Name: "default"},
	}}

	for _, tc := range []struct {
		name      string
		err       error
		wantEvent bool
	}{
		{name: "boot disk too small", err: karpcloudprovider.NewCreateError(fmt.Errorf("size"), instance.BootDiskTooSmallReason, "raise sizeGiB"), wantEvent: true},
		{name: "other create error", err: karpcloudprovider.NewCreateError(fmt.Errorf("x"), "ResourceNotReady", "not ready")},
		{name: "plain error", err: fmt.Errorf("boom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recorder := &capturingEvents{}
			provider := New(reproClient{nodeClass: nodeClass}, recorder, reproTypes{variants: []*karpcloudprovider.InstanceType{it}}, failingInstanceProvider{err: tc.err}, nil)
			_, err := provider.Create(karpopts.ToContext(context.Background(), &karpopts.Options{}), claim)
			require.Error(t, err)
			if !tc.wantEvent {
				require.Empty(t, recorder.published)
				return
			}
			require.Len(t, recorder.published, 1)
			require.Equal(t, corev1.EventTypeWarning, recorder.published[0].Type)
			require.Equal(t, "BootDiskTooSmall", recorder.published[0].Reason)
			require.Same(t, claim, recorder.published[0].InvolvedObject)
		})
	}
}

func TestRecordNodeLabels(t *testing.T) {
	t.Parallel()
	c := &CloudProvider{}
	t.Run("records the launched set without the registration labels", func(t *testing.T) {
		t.Parallel()
		nc := &karpv1.NodeClaim{}
		c.recordNodeLabels(nc, &instance.Instance{KubeLabels: map[string]string{
			"karpenter.sh/nodepool":        "default",
			"disk-type.gke.io/pd-ssd":      "true",
			karpv1.NodeRegisteredLabelKey:  "true",
			karpv1.NodeInitializedLabelKey: "true",
		}})
		require.Equal(t, "disk-type.gke.io/pd-ssd=true,karpenter.sh/nodepool=default", nc.Annotations[v1alpha1.AnnotationNodeLabels],
			"core copies NodeClaim annotations onto the Node; registered/initialized there would end race protection early")
	})

	t.Run("empty set is recorded as an empty value", func(t *testing.T) {
		t.Parallel()
		nc := &karpv1.NodeClaim{}
		c.recordNodeLabels(nc, &instance.Instance{KubeLabels: map[string]string{}})
		value, ok := nc.Annotations[v1alpha1.AnnotationNodeLabels]
		require.True(t, ok)
		require.Empty(t, value)
	})

	t.Run("no usable set records nothing", func(t *testing.T) {
		t.Parallel()
		for name, inst := range map[string]*instance.Instance{
			"item absent": {},
		} {
			nc := &karpv1.NodeClaim{}
			c.recordNodeLabels(nc, inst)
			require.NotContains(t, nc.Annotations, v1alpha1.AnnotationNodeLabels, name)
		}
	})
}

func TestMatchVariantForInstance_BundledSKUSingleVariant(t *testing.T) {
	t.Parallel()
	its := []*karpcloudprovider.InstanceType{
		variantInstanceType("c4d-standard-8-lssd", "1"),
	}
	got, ok := matchVariantForInstance(its, instanceWithSSDLabel("c4d-standard-8-lssd", "1"))
	require.True(t, ok)
	require.Equal(t, "c4d-standard-8-lssd", got.Name)
}

func TestMatchVariantForInstance_NoNameMatch(t *testing.T) {
	t.Parallel()
	its := []*karpcloudprovider.InstanceType{
		variantInstanceType("n2d-standard-8", "0"),
	}
	got, ok := matchVariantForInstance(its, instanceWithSSDLabel("x9-standard-2", "0"))
	require.False(t, ok)
	require.Nil(t, got)
}

func TestRepairPoliciesAreValidForCoreRepair(t *testing.T) {
	t.Parallel()
	ctx := karpopts.ToContext(context.Background(), &karpopts.Options{FeatureGates: karpopts.FeatureGates{NodeRepair: true}})
	matcher, err := health.NewRepairPolicyMatcher(ctx, &CloudProvider{})
	require.NoError(t, err, "the controller refuses to start when core rejects the repair policies")
	require.NotNil(t, matcher)
}

func TestRepairPolicies(t *testing.T) {
	t.Parallel()
	policies := (&CloudProvider{}).RepairPolicies()
	require.Len(t, policies, 6)
	for _, tc := range []struct {
		condition  corev1.NodeConditionType
		status     corev1.ConditionStatus
		toleration time.Duration
	}{
		{corev1.NodeReady, corev1.ConditionFalse, 10 * time.Minute},
		{corev1.NodeReady, corev1.ConditionUnknown, 10 * time.Minute},
		{"KernelDeadlock", corev1.ConditionTrue, 5 * time.Minute},
		{"ReadonlyFilesystem", corev1.ConditionTrue, 5 * time.Minute},
		{"FrequentKubeletRestart", corev1.ConditionTrue, 30 * time.Minute},
		{"FrequentContainerdRestart", corev1.ConditionTrue, 30 * time.Minute},
	} {
		t.Run(string(tc.condition)+"/"+string(tc.status), func(t *testing.T) {
			t.Parallel()
			policy, found := lo.Find(policies, func(p karpcloudprovider.RepairPolicy) bool {
				return p.ConditionType == tc.condition && p.ConditionStatus == tc.status
			})
			require.True(t, found, "missing repair policy")
			require.Equal(t, tc.toleration, policy.TolerationDuration)
			require.Equal(t, karpcloudprovider.ReplaceNode, policy.Action)
			require.NotNil(t, policy.TerminationGracePeriod)
			require.Zero(t, *policy.TerminationGracePeriod)
		})
	}
}

func TestInstanceToNodeClaim_RecordsNumericInstanceID(t *testing.T) {
	t.Parallel()

	nc := (&CloudProvider{}).instanceToNodeClaim(&instance.Instance{Name: "test-node", NumericID: 123456789}, nil)
	require.Equal(t, "123456789", nc.Annotations[v1alpha1.AnnotationInstanceNumericID],
		"the launched VM incarnation must be recorded on the NodeClaim so later checks can tell VM incarnations apart")

	legacy := (&CloudProvider{}).instanceToNodeClaim(&instance.Instance{Name: "legacy-node"}, nil)
	_, recorded := legacy.Annotations[v1alpha1.AnnotationInstanceNumericID]
	require.False(t, recorded, "an unknown incarnation must not be recorded as zero")
}

func TestCheckLaunchableIncarnation(t *testing.T) {
	t.Parallel()

	ownerLabels := map[string]string{utils.SanitizeGCELabelValue(utils.LabelNodeClaimUIDKey): "claim-uid"}
	claim := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}

	require.NoError(t, checkLaunchableIncarnation(claim, &instance.Instance{Name: "karpenter-test-node", NumericID: 1234}))

	// Core overwrites a recorded annotation with the returned one, so a stale value must not fail the launch.
	stale := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{
		Name:        "test-node",
		Annotations: map[string]string{v1alpha1.AnnotationInstanceNumericID: "9999"},
	}}
	require.NoError(t, checkLaunchableIncarnation(stale, &instance.Instance{Name: "karpenter-test-node", NumericID: 1234}))

	// A legacy VM adopted by name has no ownership label, so the claim is replaced
	// at once rather than left unlaunched, which would block provisioning.
	err := checkLaunchableIncarnation(claim, &instance.Instance{Name: "karpenter-test-node"})
	require.True(t, karpcloudprovider.IsInsufficientCapacityError(err))
	require.Contains(t, err.Error(), "InstanceIncarnationUnknown")

	// An owned VM whose ID is not known yet is retried.
	err = checkLaunchableIncarnation(claim, &instance.Instance{Name: "karpenter-test-node", Labels: ownerLabels})
	var createErr *karpcloudprovider.CreateError
	require.ErrorAs(t, err, &createErr)
	require.Equal(t, "InstanceIncarnationUnknown", createErr.ConditionReason)
}

// TestLegacyInstanceStillServedForCleanup distinguishes the launch refusal above
// from Get/List continuity: a VM launched before incarnation tracking is still
// reported (without an incarnation) so it can be cleaned up and keep renewing.
func TestLegacyInstanceStillServedForCleanup(t *testing.T) {
	t.Parallel()

	legacy := &instance.Instance{Name: "legacy-node", ProjectID: "test-project", Location: "us-central1-a"}
	nodeClaim := (&CloudProvider{}).instanceToNodeClaim(legacy, nil)
	require.Equal(t, "gce://test-project/us-central1-a/legacy-node", nodeClaim.Status.ProviderID)
	_, recorded := nodeClaim.Annotations[v1alpha1.AnnotationInstanceNumericID]
	require.False(t, recorded, "a legacy VM must not gain an invented incarnation")

	err := checkLaunchableIncarnation(&karpv1.NodeClaim{}, legacy)
	require.Error(t, err, "the launch path must refuse the same legacy VM")
}

// TestCreateRefusesLegacyAdoptedInstanceWithoutIncarnation guards the launch
// boundary: adopting a VM that predates incarnation tracking must fail with an
// actionable error instead of returning a NodeClaim that core marks Launched and
// that can never be bound to a VM incarnation.
func TestCreateRefusesLegacyAdoptedInstanceWithoutIncarnation(t *testing.T) {
	t.Parallel()

	class := &v1alpha1.GCENodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	class.StatusConditions().SetFalse(v1alpha1.ConditionTypeImagesReady, "ImageLookupFailed", "lookup failed")
	it := launchableInstanceType("n2-standard-2", "amd64", "")
	provider := New(reproClient{nodeClass: class}, reproEvents{}, reproTypes{variants: []*karpcloudprovider.InstanceType{it}},
		adoptOnlyInstanceProvider{vm: &instance.Instance{Name: "karpenter-claim", Type: it.Name, ProjectID: "test", Location: "us-central1-a"}}, nil)

	claim := &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim"},
		Spec: karpv1.NodeClaimSpec{NodeClassRef: &karpv1.NodeClassReference{
			Group: "karpenter.k8s.gcp", Kind: "GCENodeClass", Name: "default",
		}},
	}
	got, err := provider.Create(karpopts.ToContext(context.Background(), &karpopts.Options{}), claim)
	require.Nil(t, got, "a legacy VM without a trusted incarnation must not be returned as a launched NodeClaim")
	require.True(t, karpcloudprovider.IsInsufficientCapacityError(err), "core must replace the claim instead of waiting out the launch timeout")
	require.Contains(t, err.Error(), "InstanceIncarnationUnknown")
}
