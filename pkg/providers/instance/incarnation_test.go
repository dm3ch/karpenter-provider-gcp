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

package instance

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/utils"
)

const testClaimUID = "8d3b1a4e-1111-4222-8333-444444444444"

var ownershipLabelKey = utils.SanitizeGCELabelValue(utils.LabelNodeClaimUIDKey)

func createClaim(name string) *karpv1.NodeClaim {
	claim := spotOrOnDemandNodeClaim()
	claim.Name = name
	claim.UID = testClaimUID
	return claim
}

func createInstanceTypes() []*cloudprovider.InstanceType {
	return []*cloudprovider.InstanceType{spotAndOnDemandIT("n2-standard-4", 0.05, 0.2)}
}

// TestInstanceIncarnationOwnership covers the decisions Adopt and Create make about
// a same-named VM, without a Compute API: whether it may be used at all, and
// whether its numeric ID may be recorded as the claim's incarnation.
func TestInstanceIncarnationOwnership(t *testing.T) {
	t.Parallel()

	noUID := createClaim("claim")
	noUID.UID = ""

	for _, tt := range []struct {
		name         string
		claim        *karpv1.NodeClaim
		labels       map[string]string
		wantConflict bool
		wantID       uint64
	}{
		{name: "VM launched for this claim", claim: createClaim("claim"), labels: map[string]string{ownershipLabelKey: testClaimUID}, wantID: 999},
		{name: "VM launched before the ownership label existed", claim: createClaim("claim")},
		{name: "claim without a UID never matches an unlabelled VM", claim: noUID},
		{name: "VM launched for another claim", claim: createClaim("claim"), labels: map[string]string{ownershipLabelKey: "another-claim-uid"}, wantConflict: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			vm := &compute.Instance{Name: "karpenter-claim", Id: 999, Labels: tt.labels}

			id, err := ownedNumericID(vm, tt.claim)
			if tt.wantConflict {
				require.ErrorIs(t, err, ErrInstanceOwnershipConflict, "a VM owned by another NodeClaim must not be adopted")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantID, id, "only a VM that carries the claim's own UID supplies a trusted incarnation")
		})
	}
}

// TestSetupInstanceLabelsStampsTheNodeClaimUID guards against a NodeClass label of
// the same key choosing the UID that the ownership checks later trust.
func TestSetupInstanceLabelsStampsTheNodeClaimUID(t *testing.T) {
	t.Parallel()

	inst, _, nodeClass := instanceLabelsFixture()
	nodeClass.Spec.Labels = map[string]string{ownershipLabelKey: "spoofed-claim-uid"}
	inst.Labels = initializeInstanceLabels(nodeClass)

	(&DefaultProvider{}).setupInstanceLabels(inst, createClaim("claim"), nodeClass, "", 0)

	require.Equal(t, testClaimUID, inst.Labels[ownershipLabelKey])
}

// launchDouble serves one Create launch: the Instances.Insert call and the polled
// zone operation.
type launchDouble struct {
	insertTargetID   string // targetId on the insert response; "" omits it
	terminalTargetID string // targetId on the completed operation; "" omits it
}

func (d launchDouble) provider(t *testing.T) *DefaultProvider {
	t.Helper()
	var mu sync.Mutex
	operation := func(targetID string) map[string]any {
		op := map[string]any{"name": "op-1", "status": "DONE"}
		if targetID != "" {
			op["targetId"] = targetID
		}
		return op
	}
	p := newFakeComputeProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/instances"):
			var vm compute.Instance
			if err := json.NewDecoder(r.Body).Decode(&vm); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(w, operation(d.insertTargetID))
		case strings.Contains(r.URL.Path, "/operations/"):
			writeJSON(w, operation(d.terminalTargetID))
		default:
			http.NotFound(w, r)
		}
	}))
	useFakeCreateDependencies(p, "us-central1-a")
	return p
}

// TestCreateRecordsTheLaunchedIncarnation covers where Create takes the incarnation
// from, and that it fails rather than launch a claim whose VM incarnation the
// completed insert operation did not report.
func TestCreateRecordsTheLaunchedIncarnation(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		double launchDouble
		wantID uint64 // 0: Create must fail
	}{
		{name: "completed operation reports the ID", double: launchDouble{terminalTargetID: "1002"}, wantID: 1002},
		{name: "completed operation wins over the insert response", double: launchDouble{insertTargetID: "1001", terminalTargetID: "1002"}, wantID: 1002},
		{name: "insert response alone is not trusted", double: launchDouble{insertTargetID: "1001"}},
		{name: "no ID reported", double: launchDouble{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			instance, err := tt.double.provider(t).Create(context.Background(), imagesReadyNodeClass(), createClaim("launched"), createInstanceTypes())
			if tt.wantID == 0 {
				require.Error(t, err, "a claim must not launch while the VM incarnation is unknown")
				require.Nil(t, instance)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantID, instance.NumericID)
		})
	}
}

// TestCreateStopsWhenARegionalInstanceBelongsToAnotherClaim guards regional
// adoption: an ownership conflict is not a discovery failure that may be ignored,
// because the next selected zone would otherwise launch a duplicate VM.
func TestCreateStopsWhenARegionalInstanceBelongsToAnotherClaim(t *testing.T) {
	t.Parallel()

	inserts := 0
	p := newFakeComputeProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/zones/us-central1-a/instances/karpenter-conflict"):
			writeJSON(w, &compute.Instance{
				Name:   "karpenter-conflict",
				Id:     999,
				Zone:   "zones/us-central1-a",
				Labels: map[string]string{ownershipLabelKey: "another-claim-uid"},
			})
		case r.Method == http.MethodPost:
			inserts++
			writeJSON(w, map[string]any{"name": "op-1", "status": "DONE", "targetId": "1001"})
		default:
			http.NotFound(w, r)
		}
	}))
	// Scheduling would select us-central1-b, while the conflicting VM is found by
	// the region-wide adoption lookup in us-central1-a, outside the cluster's zones.
	useFakeCreateDependencies(p, "us-central1-b")

	instance, err := p.Create(context.Background(), imagesReadyNodeClass(), createClaim("conflict"), createInstanceTypes())
	require.ErrorIs(t, err, ErrInstanceOwnershipConflict, "the conflict must stay distinguishable from transient discovery errors")
	require.True(t, cloudprovider.IsInsufficientCapacityError(err), "core must replace the claim instead of leaving it unlaunched")
	require.Nil(t, instance)
	require.Zero(t, inserts, "no VM may be inserted while a same-name VM belongs to another NodeClaim")
}

// TestCreateStopsWhenAZonalInstanceBelongsToAnotherClaim covers the check of the
// selected zone, which must catch the VM when the region-wide lookup failed.
func TestCreateStopsWhenAZonalInstanceBelongsToAnotherClaim(t *testing.T) {
	t.Parallel()

	inserts := 0
	p := newFakeComputeProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/regions/us-central1"):
			http.Error(w, "backend error", http.StatusServiceUnavailable)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/karpenter-conflict"):
			writeJSON(w, &compute.Instance{
				Name:   "karpenter-conflict",
				Id:     999,
				Labels: map[string]string{ownershipLabelKey: "another-claim-uid"},
			})
		case r.Method == http.MethodPost:
			inserts++
			writeJSON(w, map[string]any{"name": "op-1", "status": "DONE", "targetId": "1001"})
		default:
			http.NotFound(w, r)
		}
	}))
	useFakeCreateDependencies(p, "us-central1-a")
	p.regionZonesExpires = time.Time{}

	instance, err := p.Create(context.Background(), imagesReadyNodeClass(), createClaim("conflict"), createInstanceTypes())
	require.ErrorIs(t, err, ErrInstanceOwnershipConflict)
	require.True(t, cloudprovider.IsInsufficientCapacityError(err), "core must replace the claim instead of leaving it unlaunched")
	require.Nil(t, instance)
	require.Zero(t, inserts, "no VM may be inserted while a same-name VM belongs to another NodeClaim")
}

// TestAdoptLooksInEveryRegionZone covers a VM and an unreadable zone in every position, because
// the lookup reads the zones concurrently.
func TestAdoptLooksInEveryRegionZone(t *testing.T) {
	t.Parallel()

	const a, b, c = "us-central1-a", "us-central1-b", "us-central1-c"
	for name, tt := range map[string]struct {
		vmZone, unreadableZone string
		wantErr                bool
	}{
		"VM in the first zone":                  {vmZone: a},
		"VM in the last zone":                   {vmZone: c},
		"no VM":                                 {},
		"VM found despite an unreadable zone":   {vmZone: c, unreadableZone: a},
		"no VM, so an unreadable zone may hide": {unreadableZone: b, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var regionReads atomic.Int32
			p := newFakeComputeProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/regions/us-central1"):
					regionReads.Add(1)
					writeJSON(w, &compute.Region{Zones: []string{"zones/" + a, "zones/" + b, "zones/" + c}})
				case tt.unreadableZone != "" && strings.Contains(r.URL.Path, "/zones/"+tt.unreadableZone+"/"):
					http.Error(w, "backend error", http.StatusServiceUnavailable)
				case tt.vmZone != "" && strings.HasSuffix(r.URL.Path, "/zones/"+tt.vmZone+"/instances/karpenter-claim"):
					writeJSON(w, &compute.Instance{Name: "karpenter-claim", Id: 42, Zone: "zones/" + tt.vmZone, Labels: map[string]string{ownershipLabelKey: testClaimUID}})
				default:
					http.NotFound(w, r)
				}
			}))
			useFakeCreateDependencies(p, a)
			p.regionZonesExpires = time.Time{}

			for range 2 {
				instance, err := p.Adopt(context.Background(), createClaim("claim"))
				if tt.wantErr {
					require.Error(t, err)
					continue
				}
				require.NoError(t, err)
				if tt.vmZone == "" {
					require.Nil(t, instance)
					continue
				}
				require.Equal(t, tt.vmZone, instance.Location)
			}
			require.Equal(t, int32(1), regionReads.Load(), "the region's zones are reused")
		})
	}
}

// TestAdoptedNumericIDKeepsTheRecordedIncarnation guards the retried launch: core
// overwrites the recorded ID with the one Create returns, so an adopted VM must be
// the recorded one.
func TestAdoptedNumericIDKeepsTheRecordedIncarnation(t *testing.T) {
	t.Parallel()

	owned := func(id uint64) *compute.Instance {
		return &compute.Instance{Name: "karpenter-claim", Id: id, Labels: map[string]string{ownershipLabelKey: testClaimUID}}
	}
	recorded := func(value string) *karpv1.NodeClaim {
		claim := createClaim("claim")
		if value != "" {
			claim.Annotations = map[string]string{v1alpha1.AnnotationInstanceNumericID: value}
		}
		return claim
	}

	id, err := adoptedNumericID(owned(999), recorded("999"))
	require.NoError(t, err)
	require.Equal(t, uint64(999), id)

	id, err = adoptedNumericID(owned(999), recorded(""))
	require.NoError(t, err, "nothing recorded yet")
	require.Equal(t, uint64(999), id)

	_, err = adoptedNumericID(owned(5678), recorded("999"))
	require.ErrorIs(t, err, ErrInstanceOwnershipConflict, "a same-named VM must not replace the recorded incarnation")

	_, err = adoptedNumericID(owned(999), recorded("not-a-number"))
	require.ErrorIs(t, err, ErrInstanceOwnershipConflict)

	id, err = adoptedNumericID(&compute.Instance{Name: "karpenter-claim", Id: 5678}, recorded("999"))
	require.NoError(t, err, "an unlabelled VM is handled by the launch check, not here")
	require.Zero(t, id)
}

// TestCreateIgnoresAStaleRecordedIDForANewVM guards the other side: a claim that
// arrives with an ID annotation (NodePool template, restored manifest) but has no
// VM still launches, because the ID of a VM this call inserted comes from the
// insert operation and core overwrites the annotation.
func TestCreateIgnoresAStaleRecordedIDForANewVM(t *testing.T) {
	t.Parallel()

	claim := createClaim("fresh")
	claim.Annotations = map[string]string{v1alpha1.AnnotationInstanceNumericID: "424242"}
	instance, err := launchDouble{terminalTargetID: "1002"}.provider(t).Create(context.Background(), imagesReadyNodeClass(), claim, createInstanceTypes())
	require.NoError(t, err)
	require.Equal(t, uint64(1002), instance.NumericID)
}

// TestCreateStopsWhenAnAdoptedInstanceIsNotTheRecordedOne covers the retried launch
// against a same-named VM with the claim's label but another ID.
func TestCreateStopsWhenAnAdoptedInstanceIsNotTheRecordedOne(t *testing.T) {
	t.Parallel()

	inserts := 0
	p := newFakeComputeProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/zones/us-central1-a/instances/karpenter-replaced"):
			writeJSON(w, &compute.Instance{
				Name:   "karpenter-replaced",
				Id:     5678,
				Zone:   "zones/us-central1-a",
				Labels: map[string]string{ownershipLabelKey: testClaimUID},
			})
		case r.Method == http.MethodPost:
			inserts++
			writeJSON(w, map[string]any{"name": "op-1", "status": "DONE", "targetId": "1001"})
		default:
			http.NotFound(w, r)
		}
	}))
	useFakeCreateDependencies(p, "us-central1-a")

	claim := createClaim("replaced")
	claim.Annotations = map[string]string{v1alpha1.AnnotationInstanceNumericID: "1234"}
	instance, err := p.Create(context.Background(), imagesReadyNodeClass(), claim, createInstanceTypes())
	require.ErrorIs(t, err, ErrInstanceOwnershipConflict)
	require.True(t, cloudprovider.IsInsufficientCapacityError(err), "core must replace the claim instead of leaving it unlaunched")
	require.Nil(t, instance)
	require.Zero(t, inserts, "no VM may be inserted while a same-name VM exists")
}
