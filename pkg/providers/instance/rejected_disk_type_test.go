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
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
)

// newRejectingDiskProvider returns a provider whose fake GCE API refuses "<machine>/<disk type>" pairs, where
// machine is a machine type or family, and the inserts it received.
func newRejectingDiskProvider(t *testing.T, rejected ...string) (*DefaultProvider, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var inserts []string
	p := newFakeComputeProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			var inst compute.Instance
			if err := json.NewDecoder(r.Body).Decode(&inst); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			instanceType, diskType := lastPathSegment(inst.MachineType), lastPathSegment(inst.Disks[0].InitializeParams.DiskType)
			family, _, _ := strings.Cut(instanceType, "-")
			mu.Lock()
			inserts = append(inserts, instanceType+"/"+diskType+"/"+resolveCapacityType(inst.Scheduling))
			mu.Unlock()
			if slices.Contains(rejected, family+"/"+diskType) || slices.Contains(rejected, instanceType+"/"+diskType) {
				message := fmt.Sprintf("%s disk type cannot be used by %s machine type.", diskType, instanceType)
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": map[string]any{
					"code": http.StatusBadRequest, "message": message,
					"errors": []map[string]string{{"message": message, "domain": "global", "reason": "badRequest"}},
				}})
				return
			}
			writeJSON(w, map[string]any{"name": "op-1", "status": "DONE", "targetId": "1001"})
		case strings.Contains(r.URL.Path, "/operations/"):
			writeJSON(w, map[string]any{"name": "op-1", "status": "DONE", "targetId": "1001"})
		case strings.HasSuffix(r.URL.Path, "/aggregated/instances"):
			writeJSON(w, map[string]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	useFakeCreateDependencies(p, "us-central1-a")
	return p, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := inserts
		inserts = nil
		return out
	}
}

func nodeClassWithBootDisk(category v1alpha1.DiskCategory) *v1alpha1.GCENodeClass {
	nodeClass := imagesReadyNodeClass()
	nodeClass.Spec.Disks = []v1alpha1.Disk{{Boot: true, SizeGiB: 50, Category: category}}
	return nodeClass
}

func TestCreate_TriesADiskTypeThatNeedsEnablementOncePerFamily(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	p, inserts := newRejectingDiskProvider(t, "e2/hyperdisk-balanced")
	launch := func(category v1alpha1.DiskCategory) string {
		nodeClaim := spotOrOnDemandNodeClaim()
		nodeClaim.Name = "disk"
		instance, err := p.Create(ctx, nodeClassWithBootDisk(category), nodeClaim, []*cloudprovider.InstanceType{
			spotAndOnDemandIT("e2-standard-2", 0.02, 0.08), spotAndOnDemandIT("e2-standard-4", 0.04, 0.16), spotAndOnDemandIT("n4-standard-4", 0.06, 0.24),
		})
		require.NoError(t, err)
		return instance.Type
	}

	require.Equal(t, "n4-standard-4", launch("hyperdisk-balanced"))
	require.Equal(t, []string{"e2-standard-2/hyperdisk-balanced/spot", "n4-standard-4/hyperdisk-balanced/spot"}, inserts())

	require.Equal(t, "n4-standard-4", launch("hyperdisk-balanced"))
	require.Equal(t, []string{"n4-standard-4/hyperdisk-balanced/spot"}, inserts(), "a rejected family is not tried again")

	require.Equal(t, "e2-standard-2", launch("pd-balanced"), "node classes with other disks keep the family")
}

func TestCreate_LaunchesADiskTypeTheProjectIsEnabledFor(t *testing.T) {
	t.Parallel()

	p, inserts := newRejectingDiskProvider(t)
	nodeClaim := spotOrOnDemandNodeClaim()
	nodeClaim.Name = "enabled"

	instance, err := p.Create(context.Background(), nodeClassWithBootDisk("hyperdisk-balanced"), nodeClaim, []*cloudprovider.InstanceType{
		spotAndOnDemandIT("n2-standard-4", 0.05, 0.2), spotAndOnDemandIT("n4-standard-4", 0.06, 0.24),
	})

	require.NoError(t, err)
	require.Equal(t, "n2-standard-4", instance.Type)
	require.Len(t, inserts(), 1)
}

func TestCreate_RemembersASizeDependentRejectionForThatTypeOnly(t *testing.T) {
	t.Parallel()

	p, inserts := newRejectingDiskProvider(t, "c3-standard-4/hyperdisk-extreme")
	nodeClaim := spotOrOnDemandNodeClaim()
	nodeClaim.Name = "size"

	instance, err := p.Create(context.Background(), nodeClassWithBootDisk("hyperdisk-extreme"), nodeClaim, []*cloudprovider.InstanceType{
		spotAndOnDemandIT("c3-standard-4", 0.05, 0.2), spotAndOnDemandIT("c3-standard-88", 1, 4),
	})

	require.NoError(t, err)
	require.Equal(t, "c3-standard-88", instance.Type)
	require.Len(t, inserts(), 2)
}

func TestCreate_ReportsInsufficientCapacityWhenEveryTypeRejectsTheDisk(t *testing.T) {
	t.Parallel()

	p, inserts := newRejectingDiskProvider(t, "e2/hyperdisk-balanced")
	nodeClaim := spotOrOnDemandNodeClaim()
	nodeClaim.Name = "rejected"

	_, err := p.Create(context.Background(), nodeClassWithBootDisk("hyperdisk-balanced"), nodeClaim, []*cloudprovider.InstanceType{
		spotAndOnDemandIT("e2-standard-2", 0.02, 0.08), spotAndOnDemandIT("e2-standard-4", 0.04, 0.16),
	})

	require.True(t, cloudprovider.IsInsufficientCapacityError(err))
	require.Equal(t, []string{"e2-standard-2/hyperdisk-balanced/" + karpv1.CapacityTypeSpot}, inserts(), "the on-demand fallback must not repeat the rejection")
}

func TestRejectedDiskType(t *testing.T) {
	t.Parallel()

	const message = "hyperdisk-balanced disk type cannot be used by n2-standard-2 machine type."
	require.Equal(t, "hyperdisk-balanced", rejectedDiskType(&googleapi.Error{Code: http.StatusBadRequest, Message: message}))
	require.Empty(t, rejectedDiskType(&googleapi.Error{Code: http.StatusInternalServerError, Message: message}))
	require.Empty(t, rejectedDiskType(&googleapi.Error{Code: http.StatusBadRequest, Message: "Invalid value for field 'resource.disks[0]'"}))
	require.Empty(t, rejectedDiskType(nil))
}
