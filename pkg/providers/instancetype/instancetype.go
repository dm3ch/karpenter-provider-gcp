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
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"github.com/awslabs/operatorpkg/status"
	"github.com/mitchellh/hashstructure/v2"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"google.golang.org/api/iterator"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/utils/pretty"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/auth"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/gke"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/imagefamily"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/offerings/unavailableofferings"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/pricing"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/utils/localssd"
)

const (
	// StaticInstanceTypesCacheTTL bounds cached NodeClass-derived instance type shapes.
	// Dynamic offerings are injected on each List call and are not stored here.
	StaticInstanceTypesCacheTTL     = 30 * time.Hour
	staticInstanceTypesCacheCleanup = time.Minute
	discoveredCapacityCacheTTL      = 60 * 24 * time.Hour
	minDiscoveredMemoryPercent      = 75
)

// ZoneData contains information about a GCE zone and its availability
type ZoneData struct {
	ID            string
	Available     bool
	SpotAvailable bool
}

type Provider interface {
	LivenessProbe(*http.Request) error
	List(ctx context.Context, nodeClass *v1alpha1.GCENodeClass) ([]*cloudprovider.InstanceType, error)
	UpdateInstanceTypes(ctx context.Context) error
	// GetMachineType returns a cached GCE machine type, if present.
	GetMachineType(name string) *computepb.MachineType
	UpdateInstanceTypeCapacityFromNode(ctx context.Context, node *corev1.Node, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.GCENodeClass) error
}

type DefaultProvider struct {
	authOptions        *auth.Credential
	machineTypesClient *compute.MachineTypesClient
	pricingProvider    pricing.Provider
	gkeProvider        gke.Provider
	kubeClient         client.Client

	// We assume that all instance types with spot are available in all zones.
	// Reference: https://cloud.google.com/compute/docs/instances/provisioning-models

	muInstanceTypesInfo    sync.RWMutex
	instanceTypesByName    map[string]*computepb.MachineType
	instanceTypesOfferings map[string]sets.Set[string]
	instanceTypesSeqNum    uint64
	firstRefreshDone       chan struct{}
	firstRefreshOnce       sync.Once
	cm                     *pretty.ChangeMonitor

	// customMachineTypePrices holds the operator-supplied prices for Ready
	// v1alpha1.GCECustomMachineType registrations, keyed by their real GCE machine type name.
	// GCP does not publish prices for custom shapes, so these come from the registration
	// itself rather than the regular pricing provider. See proposals/0009.
	customMachineTypePrices map[string]customMachineTypePrice

	unavailableOfferings *unavailableofferings.UnavailableOfferings

	staticInstanceTypesCache   *cache.Cache
	muStaticInstanceTypesCache sync.Mutex

	discoveredCapacityCache *cache.Cache
}

type staticInstanceType struct {
	machineType  *computepb.MachineType
	instanceType *cloudprovider.InstanceType
	// densityAware is the instance type with the density-aware reservation
	// formula, used for nodes whose image selects a release at or after
	// utils.DensityAwareReservationMinRelease. It is nil when no image does.
	densityAware *cloudprovider.InstanceType
	ssdCount     int
	gpuSharing   *v1alpha1.GPUSharingConfig
}

func NewDefaultProvider(ctx context.Context, authOptions *auth.Credential, pricingProvider pricing.Provider,
	gkeProvider gke.Provider, unavailableOfferingsCache *unavailableofferings.UnavailableOfferings, kubeClient client.Client) *DefaultProvider {
	machineTypesClient, err := compute.NewMachineTypesRESTClient(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to create default provider for node pool template")
		os.Exit(1)
	}
	return &DefaultProvider{
		authOptions:              authOptions,
		machineTypesClient:       machineTypesClient,
		pricingProvider:          pricingProvider,
		gkeProvider:              gkeProvider,
		kubeClient:               kubeClient,
		staticInstanceTypesCache: cache.New(StaticInstanceTypesCacheTTL, staticInstanceTypesCacheCleanup),
		discoveredCapacityCache:  cache.New(discoveredCapacityCacheTTL, staticInstanceTypesCacheCleanup),
		instanceTypesOfferings:   make(map[string]sets.Set[string]),
		firstRefreshDone:         make(chan struct{}),
		unavailableOfferings:     unavailableOfferingsCache,
		cm:                       pretty.NewChangeMonitor(),
		instanceTypesSeqNum:      0,
	}
}

func (p *DefaultProvider) LivenessProbe(req *http.Request) error {
	return p.pricingProvider.LivenessProbe(req)
}

func (p *DefaultProvider) GetMachineType(name string) *computepb.MachineType {
	p.muInstanceTypesInfo.RLock()
	defer p.muInstanceTypesInfo.RUnlock()
	return p.instanceTypesByName[name]
}

func (p *DefaultProvider) validateState() error {
	if len(p.instanceTypesByName) == 0 {
		return fmt.Errorf("no instance types found")
	}

	return nil
}

func (p *DefaultProvider) List(ctx context.Context, nodeClass *v1alpha1.GCENodeClass) ([]*cloudprovider.InstanceType, error) {
	if err := p.waitForInstanceTypes(ctx); err != nil {
		return nil, err
	}

	p.muInstanceTypesInfo.RLock()
	defer p.muInstanceTypesInfo.RUnlock()

	if err := p.validateState(); err != nil {
		return nil, err
	}

	zones, err := p.gkeProvider.ResolveClusterZones(ctx)
	if err != nil {
		return nil, err
	}

	staticInstanceTypes, err := p.getStaticInstanceTypes(ctx, nodeClass)
	if err != nil {
		return nil, err
	}

	instanceTypes := p.injectOfferings(ctx, staticInstanceTypes, zones, nodeClass)
	p.disableRejectedDiskTypes(instanceTypes, nodeClass)
	return instanceTypes, nil
}

func (p *DefaultProvider) UpdateInstanceTypeCapacityFromNode(ctx context.Context, node *corev1.Node, nodeClaim *karpv1.NodeClaim, nodeClass *v1alpha1.GCENodeClass) error {
	instanceType := nodeClaim.Labels[corev1.LabelInstanceTypeStable]
	observed := node.Status.Capacity[corev1.ResourceMemory]
	if instanceType == "" || observed.IsZero() || nodeClaim.Status.ImageID == "" {
		log.FromContext(ctx).V(1).Info("skipping memory capacity discovery, the instance type, memory report or boot image is missing",
			"node", node.Name, "nodeClaim", nodeClaim.Name, "instanceType", instanceType, "imageID", nodeClaim.Status.ImageID, "memory", observed.String())
		return nil
	}
	// An empty list means the image controller has not resolved the images (yet, or
	// again). Nodes that are already registered raise no further event, so the report
	// is retried instead of dropped.
	if len(nodeClass.Status.Images) == 0 {
		return fmt.Errorf("nodeclass %s has no resolved images", nodeClass.Name)
	}
	image, ok := lo.Find(nodeClass.Status.Images, func(image v1alpha1.Image) bool {
		return imagefamily.SameImage(nodeClaim.Status.ImageID, image.SourceImage)
	})
	if !ok {
		log.FromContext(ctx).V(1).Info("skipping memory capacity discovery, the boot image is not in the NodeClass status",
			"node", node.Name, "nodeClaim", nodeClaim.Name, "nodeClass", nodeClass.Name, "imageID", nodeClaim.Status.ImageID)
		return nil
	}
	plausible, err := p.isPlausibleMemory(ctx, instanceType, observed)
	if err != nil {
		return err
	}
	if !plausible {
		log.FromContext(ctx).V(1).Info("ignoring implausible memory capacity", "instanceType", instanceType, "node", node.Name, "memory", observed.String())
		return nil
	}
	key := discoveredCapacityKey(instanceType, image.SourceImage)
	if cached, ok := p.discoveredCapacityCache.Get(key); ok {
		smallest := cached.(resource.Quantity)
		if observed.Cmp(smallest) >= 0 {
			p.discoveredCapacityCache.SetDefault(key, smallest)
			return nil
		}
	}
	p.discoveredCapacityCache.SetDefault(key, observed.DeepCopy())
	log.FromContext(ctx).V(1).Info("discovered memory capacity", "instanceType", instanceType, "image", image.SourceImage, "memory", observed.String())
	return nil
}

func (p *DefaultProvider) isPlausibleMemory(ctx context.Context, instanceType string, observed resource.Quantity) (bool, error) {
	if err := p.waitForInstanceTypes(ctx); err != nil {
		return false, err
	}
	p.muInstanceTypesInfo.RLock()
	defer p.muInstanceTypesInfo.RUnlock()
	if err := p.validateState(); err != nil {
		return false, err
	}
	machineType, ok := p.instanceTypesByName[instanceType]
	if !ok {
		return false, fmt.Errorf("instance type %s not found", instanceType)
	}
	machineMemory := int64(machineType.GetMemoryMb()) * 1024 * 1024
	return observed.Value() <= machineMemory && observed.Value() >= machineMemory*minDiscoveredMemoryPercent/100, nil
}

func (p *DefaultProvider) applyDiscoveredCapacity(it *cloudprovider.InstanceType, nodeClass *v1alpha1.GCENodeClass) {
	image, ok := imagefamily.FindImage(nodeClass.Status.Images, it.Requirements)
	if !ok {
		return
	}
	cached, ok := p.discoveredCapacityCache.Get(discoveredCapacityKey(it.Name, image.SourceImage))
	if !ok {
		return
	}
	discovered := cached.(resource.Quantity)
	memory := discovered.DeepCopy()
	it.Capacity[corev1.ResourceMemory] = memory
	storage := it.Capacity[corev1.ResourceEphemeralStorage]
	it.Overhead.EvictionThreshold = evictionThreshold(&memory, &storage, it.Overhead.EvictionThreshold, nodeClass.Spec.KubeletConfiguration)
}

func discoveredCapacityKey(instanceType, sourceImage string) string {
	return instanceType + "|" + sourceImage
}

// disableRejectedDiskTypes makes the offerings of machine types unlaunchable when GCE recently refused to
// attach one of the node class's disks to them. The node class, not capacity, is what cannot launch, so the
// offerings are also incompatible.
func (p *DefaultProvider) disableRejectedDiskTypes(instanceTypes []*cloudprovider.InstanceType, nodeClass *v1alpha1.GCENodeClass) {
	for _, instanceType := range instanceTypes {
		rejected := lo.SomeBy(nodeClass.Spec.Disks, func(disk v1alpha1.Disk) bool {
			return disk.Category != "" && p.unavailableOfferings.IsDiskTypeRejected(instanceType.Name, string(disk.Category))
		})
		if !rejected {
			continue
		}
		for _, offering := range instanceType.Offerings {
			offering.Available = false
			offering.Compatible = false
		}
	}
}

// waitForInstanceTypes blocks List until the first refresh finishes, successfully or not.
func (p *DefaultProvider) waitForInstanceTypes(ctx context.Context) error {
	p.muInstanceTypesInfo.RLock()
	initialized := len(p.instanceTypesByName) > 0
	p.muInstanceTypesInfo.RUnlock()
	if initialized || p.firstRefreshDone == nil {
		return nil
	}

	select {
	case <-p.firstRefreshDone:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for instance types: %w", ctx.Err())
	}
}

func (p *DefaultProvider) getStaticInstanceTypes(ctx context.Context, nodeClass *v1alpha1.GCENodeClass) ([]staticInstanceType, error) {
	kcHash, _ := hashstructure.Hash(nodeClass.Spec.KubeletConfiguration, hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})
	disksHash, _ := hashstructure.Hash(nodeClass.Spec.Disks, hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})
	gpuSharingHash, _ := hashstructure.Hash(nodeClass.Spec.GPUSharingConfig, hashstructure.FormatV2, nil)
	// ThreadsPerCore changes the vCPUs a node reports, so it changes cached capacity.
	var threadsPerCore int32
	if amf := nodeClass.Spec.AdvancedMachineFeatures; amf != nil && amf.ThreadsPerCore != nil {
		threadsPerCore = *amf.ThreadsPerCore
	}
	// Boot-disk swap changes the ephemeral storage reserved from pods, and its
	// automatic size depends on each machine's memory, so the configuration
	// rather than one resolved size identifies the cached shapes.
	swapHash, _ := hashstructure.Hash(nodeClass.BootDiskSwapConfig(), hashstructure.FormatV2, nil)
	// The release of the selected image decides which reservation formula a node
	// uses, and the image family decides that formula's base overhead, so both
	// identify the cached shapes. Zero keeps the earlier formula for every type.
	densityBase := densityAwareBaseOverheadMiB(nodeClass)
	key := fmt.Sprintf("%d-%d-%d-%s-%d-%d-%d-%d", atomic.LoadUint64(&p.instanceTypesSeqNum), kcHash, disksHash, nodeClass.Spec.LocalSsdMode, gpuSharingHash, threadsPerCore, swapHash, densityBase)

	if item, ok := p.staticInstanceTypesCache.Get(key); ok {
		return item.([]staticInstanceType), nil
	}

	p.muStaticInstanceTypesCache.Lock()
	defer p.muStaticInstanceTypesCache.Unlock()
	if item, ok := p.staticInstanceTypesCache.Get(key); ok {
		return item.([]staticInstanceType), nil
	}

	instanceTypes := []staticInstanceType{}
	for _, name := range slices.Sorted(maps.Keys(p.instanceTypesByName)) {
		mt := p.instanceTypesByName[name]
		instanceType := lo.FromPtr(mt.Name)
		if instanceType == "" || mt.MemoryMb == nil || mt.GuestCpus == nil {
			continue
		}

		for _, ssdCount := range ssdCountVariants(mt) {
			if static, ok := newStaticInstanceTypeVariants(ctx, mt, nodeClass, ssdCount, densityBase); ok {
				instanceTypes = append(instanceTypes, static)
			}
		}
	}
	p.staticInstanceTypesCache.SetDefault(key, instanceTypes)
	return instanceTypes, nil
}

// newStaticInstanceTypeVariants builds the cached shapes of one machine type:
// the earlier reservation formula and, when densityBase is positive, the
// density-aware one. It reports false for a machine the node class cannot use.
func newStaticInstanceTypeVariants(ctx context.Context, mt *computepb.MachineType, nodeClass *v1alpha1.GCENodeClass, ssdCount int, densityBase int64) (staticInstanceType, bool) {
	it := NewStaticInstanceType(ctx, mt, nodeClass, ssdCount)
	if it == nil {
		return staticInstanceType{}, false
	}
	static := staticInstanceType{machineType: mt, instanceType: it, ssdCount: ssdCount, gpuSharing: nodeClass.Spec.GPUSharingConfig}
	if densityBase > 0 {
		static.densityAware = newStaticInstanceType(ctx, mt, nodeClass, ssdCount, reservationFormula{densityBaseOverheadMiB: densityBase})
	}
	return static, true
}

func (p *DefaultProvider) injectOfferings(ctx context.Context, staticInstanceTypes []staticInstanceType, zones []string, nodeClass *v1alpha1.GCENodeClass) []*cloudprovider.InstanceType {
	instanceTypes := []*cloudprovider.InstanceType{}
	for _, cached := range staticInstanceTypes {
		instanceType := cached.instanceType.Name
		zoneData := p.buildZoneData(instanceType, zones)
		offerings := p.createOfferings(ctx, cached.machineType, zoneData)
		if len(offerings) == 0 {
			continue
		}

		requirements := computeRequirements(cached.machineType, offerings, p.authOptions.Region, cached.ssdCount, cached.gpuSharing)
		static := cached.instanceType
		if cached.densityAware != nil && usesDensityAwareReservation(nodeClass.Status.Images, requirements) {
			static = cached.densityAware
		}
		it := static.DeepCopy()
		it.Offerings = offerings
		it.Requirements = requirements
		p.applyDiscoveredCapacity(it, nodeClass)
		instanceTypes = append(instanceTypes, it)
	}
	return instanceTypes
}

func ssdCountVariants(mt *computepb.MachineType) []int {
	name := lo.FromPtr(mt.Name)
	if localssd.FamilySupportsConfigurableLocalSSDs(name) {
		allowed := localssd.AllowedLocalSSDCounts(name, mt.GetGuestCpus())
		return append([]int{0}, allowed...)
	}
	// Skip bundled-SSD types with no partition count rather than advertising them without SSDs.
	if bls := mt.GetBundledLocalSsds(); bls != nil {
		if bls.PartitionCount != nil && *bls.PartitionCount > 0 {
			return []int{int(*bls.PartitionCount)}
		}
		return nil
	}
	return []int{0}
}

// buildZoneData checks zonal availability from cached offerings while keeping spot
// availability enabled for all zones per GCP spot provisioning behavior.
func (p *DefaultProvider) buildZoneData(instanceType string, zones []string) []ZoneData {
	ofs, ok := p.instanceTypesOfferings[instanceType]
	return lo.Map(zones, func(zoneID string, _ int) ZoneData {
		ret := ZoneData{ID: zoneID, Available: true, SpotAvailable: true}
		if !ok || !ofs.Has(zoneID) {
			ret.Available = false
		}
		return ret
	})
}

// createOfferings creates a set of mutually exclusive offerings for a given instance type. This provider maintains an
// invariant that each offering is mutually exclusive. Specifically, there is an offering for each permutation of zone
// and capacity type. ZoneID is also injected into the offering requirements, when available, but there is a 1-1
// mapping between zone and zoneID so this does not change the number of offerings.
//
// Each requirement on the offering is guaranteed to have a single value. To get the value for a requirement on an
// offering, you can do the following thanks to this invariant:
//
//	offering.Requirements.Get(v1.TopologyLabelZone).Any()
func (p *DefaultProvider) createOfferings(_ context.Context, mt *computepb.MachineType, zones []ZoneData) []*cloudprovider.Offering {
	instanceType := lo.FromPtr(mt.Name)
	var offerings []*cloudprovider.Offering
	for _, zone := range zones {
		if !zone.Available {
			continue
		}

		odPrice, odOK := p.pricingProvider.OnDemandPrice(instanceType)
		spotPrice, spotOK := p.pricingProvider.SpotPrice(instanceType, zone.ID)
		if custom, ok := p.customMachineTypePrices[instanceType]; ok {
			// A registered GCE custom machine type: GCP does not publish a price for it, so
			// the operator-supplied price on its GCECustomMachineType registration is
			// authoritative, not the regular pricing provider. See proposals/0009.
			odPrice, odOK = custom.onDemand, true
			spotPrice, spotOK = custom.spot, true
		}

		if odOK {
			isUnavailable := p.unavailableOfferings.IsUnavailable(instanceType, zone.ID, karpv1.CapacityTypeOnDemand)
			offeringAvailable := !isUnavailable && zone.Available

			offerings = append(offerings, p.createOffering(zone.ID, karpv1.CapacityTypeOnDemand, odPrice, offeringAvailable))
		}

		if spotOK && zone.SpotAvailable {
			isUnavailable := p.unavailableOfferings.IsUnavailable(instanceType, zone.ID, karpv1.CapacityTypeSpot)
			offeringAvailable := !isUnavailable && zone.Available

			offerings = append(offerings, p.createOffering(zone.ID, karpv1.CapacityTypeSpot, spotPrice, offeringAvailable))
		}
	}

	return offerings
}

func (p *DefaultProvider) createOffering(zone, capacityType string, price float64, available bool) *cloudprovider.Offering {
	requirements := scheduling.NewRequirements(
		scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, capacityType),
		scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zone),
		scheduling.NewRequirement(v1alpha1.LabelTopologyZoneID, corev1.NodeSelectorOpIn, zone),
	)
	requirements.Add(GKEProvisioningRequirements(capacityType)...)
	return &cloudprovider.Offering{
		Requirements: requirements,
		Price:        price,
		Available:    available,
		// Core treats an offering as launchable only if it is Available and Compatible. Zones where the machine
		// type is not offered never get an offering, so every offering emitted here can launch.
		Compatible: true,
	}
}

// GKEProvisioningRequirements returns the offering requirements for the GKE
// provisioning labels a node of capacityType carries, so that a selector on those
// labels chooses the capacity type. An on-demand offering states that
// LabelGKESpot does not exist: a selector for its absence must not match Spot.
func GKEProvisioningRequirements(capacityType string) []*scheduling.Requirement {
	labels := v1alpha1.GKEProvisioningLabels(capacityType)
	requirements := scheduling.NewLabelRequirements(labels).Values()
	if _, ok := labels[v1alpha1.LabelGKESpot]; !ok {
		requirements = append(requirements, scheduling.NewRequirement(v1alpha1.LabelGKESpot, corev1.NodeSelectorOpDoesNotExist))
	}
	return requirements
}

// buildInstanceTypeOfferings maps each machine type name to the zones it is offered in.
func buildInstanceTypeOfferings(types []*computepb.MachineType) map[string]sets.Set[string] {
	offerings := make(map[string]sets.Set[string])
	for _, mt := range types {
		if mt.Name == nil || mt.Zone == nil {
			continue
		}
		ofs, ok := offerings[*mt.Name]
		if !ok {
			ofs = sets.New[string]()
		}
		zone := *mt.Zone
		if lastSlash := strings.LastIndex(zone, "/"); lastSlash != -1 {
			zone = zone[lastSlash+1:]
		}
		offerings[*mt.Name] = ofs.Insert(zone)
	}
	return offerings
}

func (p *DefaultProvider) UpdateInstanceTypes(ctx context.Context) error {
	p.muInstanceTypesInfo.Lock()
	defer p.muInstanceTypesInfo.Unlock()
	if p.firstRefreshDone != nil {
		defer p.firstRefreshOnce.Do(func() { close(p.firstRefreshDone) })
	}

	types, err := p.getInstanceTypes(ctx)
	if err != nil {
		return fmt.Errorf("getting instance types: %w", err)
	}
	customTypes, customPrices, err := p.listCustomMachineTypes(ctx)
	if err != nil {
		return fmt.Errorf("getting custom machine types: %w", err)
	}
	types = append(types, customTypes...)

	byName := indexInstanceTypesByName(types)
	if p.cm.HasChanged("instance-types", byName) {
		atomic.AddUint64(&p.instanceTypesSeqNum, 1)
		p.staticInstanceTypesCache.Flush()
	}
	p.instanceTypesByName = byName
	p.instanceTypesOfferings = buildInstanceTypeOfferings(types)
	p.customMachineTypePrices = customPrices

	log.FromContext(ctx).
		WithValues("instanceTypes count", len(p.instanceTypesOfferings)).
		Info("updated instance types and offerings from aggregated list", "region", p.authOptions.Region)

	return nil
}

func indexInstanceTypesByName(types []*computepb.MachineType) map[string]*computepb.MachineType {
	byName := make(map[string]*computepb.MachineType, len(types))
	for _, mt := range types {
		if name := lo.FromPtr(mt.Name); name != "" {
			byName[name] = mt
		}
	}
	return byName
}

func (p *DefaultProvider) getInstanceTypes(ctx context.Context) ([]*computepb.MachineType, error) {
	vmFilter := fmt.Sprintf("(zone eq .*%s-.*)", p.authOptions.Region)
	req := &computepb.AggregatedListMachineTypesRequest{
		Project: p.authOptions.ProjectID,
		Filter:  &vmFilter,
	}

	it := p.machineTypesClient.AggregatedList(ctx, req)

	var vmTypes []*computepb.MachineType
	for {
		resp, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}

		if err != nil {
			return nil, err
		}

		vmTypes = append(vmTypes, resp.Value.MachineTypes...)
	}

	return vmTypes, nil
}

// customMachineTypePrice is the operator-supplied price for a registered
// v1alpha1.GCECustomMachineType, since GCP does not publish one.
type customMachineTypePrice struct {
	onDemand float64
	spot     float64
}

// listCustomMachineTypes merges Ready v1alpha1.GCECustomMachineType registrations into the
// catalog, synthesizing one machineType entry per zone the gcecustommachinetype controller
// confirmed the shape available in (matching machineTypes.aggregatedList's own
// one-entry-per-zone shape), so the rest of this provider treats a registered custom shape
// exactly like a predefined one. Pricing for these names comes from the registration itself,
// since GCP does not publish custom-shape prices. See proposals/0009.
func (p *DefaultProvider) listCustomMachineTypes(ctx context.Context) ([]*computepb.MachineType, map[string]customMachineTypePrice, error) {
	list := &v1alpha1.GCECustomMachineTypeList{}
	if err := p.kubeClient.List(ctx, list); err != nil {
		return nil, nil, fmt.Errorf("listing GCECustomMachineTypes: %w", err)
	}

	// winners tracks, per machine type name, the highest-ranked Ready registration seen so far.
	// Nothing prevents two objects from registering the same spec.machineType; the
	// gcecustommachinetype controller resolves that within one reconcile of each object by
	// setting Ready=False on the outranked one, but a brief window where both still read
	// Ready=True is possible. Applying the same deterministic tie-break here (rather than
	// letting whichever is iterated last silently win) keeps that window from producing an
	// arbitrary price.
	winners := make(map[string]*v1alpha1.GCECustomMachineType, len(list.Items))
	for i := range list.Items {
		obj := &list.Items[i]
		if !obj.StatusConditions().Get(status.ConditionReady).IsTrue() {
			continue
		}
		if existing, ok := winners[obj.Spec.MachineType]; ok {
			winner, loser := existing, obj
			if outranksCustomMachineType(obj, existing) {
				winner, loser = obj, existing
			}
			log.FromContext(ctx).Error(nil, "multiple Ready GCECustomMachineType registrations for the same machine type; using the higher-ranked one",
				"machineType", obj.Spec.MachineType, "kept", winner.Name, "dropped", loser.Name)
			winners[obj.Spec.MachineType] = winner
			continue
		}
		winners[obj.Spec.MachineType] = obj
	}

	var machineTypes []*computepb.MachineType
	prices := make(map[string]customMachineTypePrice, len(winners))
	for machineType, obj := range winners {
		onDemand, err := strconv.ParseFloat(obj.Spec.Prices.OnDemand, 64)
		if err != nil {
			log.FromContext(ctx).Error(err, "invalid onDemand price on GCECustomMachineType, skipping", "name", obj.Name)
			continue
		}
		spot, err := strconv.ParseFloat(obj.Spec.Prices.Spot, 64)
		if err != nil {
			log.FromContext(ctx).Error(err, "invalid spot price on GCECustomMachineType, skipping", "name", obj.Name)
			continue
		}

		for _, zone := range obj.Status.Zones {
			machineTypes = append(machineTypes, &computepb.MachineType{
				Name:      lo.ToPtr(machineType),
				GuestCpus: lo.ToPtr(obj.Status.GuestCpus),
				MemoryMb:  lo.ToPtr(obj.Status.MemoryMb),
				Zone:      lo.ToPtr(zone),
			})
		}
		prices[machineType] = customMachineTypePrice{onDemand: onDemand, spot: spot}
	}
	return machineTypes, prices, nil
}

// outranksCustomMachineType mirrors the tie-break the gcecustommachinetype controller uses to
// pick a single winner among GCECustomMachineType objects registering the same machine type:
// earliest creation wins; ties fall back to the lexicographically smaller name.
func outranksCustomMachineType(a, b *v1alpha1.GCECustomMachineType) bool {
	at, bt := a.CreationTimestamp.Time, b.CreationTimestamp.Time
	if !at.Equal(bt) {
		return at.Before(bt)
	}
	return a.Name < b.Name
}
