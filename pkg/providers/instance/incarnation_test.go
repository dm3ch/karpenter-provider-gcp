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
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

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

			err := checkInstanceOwnership(vm, tt.claim)
			if tt.wantConflict {
				require.ErrorIs(t, err, ErrInstanceOwnershipConflict, "a VM owned by another NodeClaim must not be adopted")
				return
			}
			require.NoError(t, err)
			adopted := (&DefaultProvider{}).adoptExistingInstance(context.Background(), vm, tt.claim, "on-demand")
			require.Equal(t, tt.wantID, adopted.NumericID, "only a VM that carries the claim's own UID supplies a trusted incarnation")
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

// launchDouble serves one Create launch: the Instances.Insert call, the polled zone
// operation and a later same-name read. The VM does not exist until it is inserted.
type launchDouble struct {
	insertTargetID   string            // targetId on the insert response; "" omits it
	terminalTargetID string            // targetId on the completed operation; "" omits it
	laterRead        *compute.Instance // answer to a same-name read after the insert; nil is 404
}

func (d launchDouble) provider(t *testing.T) *DefaultProvider {
	t.Helper()
	var mu sync.Mutex
	inserted := false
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
			inserted = true
			writeJSON(w, operation(d.insertTargetID))
		case strings.Contains(r.URL.Path, "/operations/"):
			writeJSON(w, operation(d.terminalTargetID))
		case strings.HasSuffix(r.URL.Path, "/aggregated/instances"):
			writeJSON(w, map[string]any{})
		case inserted && d.laterRead != nil && strings.Contains(r.URL.Path, "/instances/"):
			writeJSON(w, d.laterRead)
		default:
			http.NotFound(w, r)
		}
	}))
	useFakeCreateDependencies(p, "us-central1-a")
	return p
}

// TestCreateRecordsTheLaunchedIncarnation covers where Create takes the incarnation
// from, in order of trust, and that it fails rather than launch a claim whose VM
// incarnation it cannot vouch for.
func TestCreateRecordsTheLaunchedIncarnation(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		double launchDouble
		wantID uint64 // 0: Create must fail
	}{
		{
			name:   "completed operation wins over the insert response and a later read",
			double: launchDouble{insertTargetID: "1001", terminalTargetID: "1002", laterRead: &compute.Instance{Id: 2002, Labels: map[string]string{ownershipLabelKey: testClaimUID}}},
			wantID: 1002,
		},
		{name: "insert response when the completed operation omits it", double: launchDouble{insertTargetID: "1001"}, wantID: 1001},
		{
			name:   "read of the VM when neither operation reports an ID",
			double: launchDouble{laterRead: &compute.Instance{Id: 2002, Labels: map[string]string{ownershipLabelKey: testClaimUID}}},
			wantID: 2002,
		},
		{
			name:   "a same-named VM without the claim's UID is not trusted",
			double: launchDouble{laterRead: &compute.Instance{Id: 2002}},
		},
		{name: "no ID and no readable VM", double: launchDouble{}},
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
		case strings.HasSuffix(r.URL.Path, "/aggregated/instances"):
			writeJSON(w, &compute.InstanceAggregatedList{Items: map[string]compute.InstancesScopedList{
				"zones/us-central1-a": {Instances: []*compute.Instance{{
					Name:   "karpenter-conflict",
					Id:     999,
					Zone:   "zones/us-central1-a",
					Labels: map[string]string{ownershipLabelKey: "another-claim-uid"},
				}}},
			}})
		case r.Method == http.MethodPost:
			inserts++
			writeJSON(w, map[string]any{"name": "op-1", "status": "DONE", "targetId": "1001"})
		default:
			http.NotFound(w, r)
		}
	}))
	// Scheduling would select us-central1-b, while the conflicting VM is found by
	// the region-wide adoption lookup in us-central1-a.
	useFakeCreateDependencies(p, "us-central1-b")

	instance, err := p.Create(context.Background(), imagesReadyNodeClass(), createClaim("conflict"), createInstanceTypes())
	require.ErrorIs(t, err, ErrInstanceOwnershipConflict, "the conflict must stay distinguishable from transient discovery errors")
	require.Nil(t, instance)
	require.Zero(t, inserts, "no VM may be inserted while a same-name VM belongs to another NodeClaim")
}
