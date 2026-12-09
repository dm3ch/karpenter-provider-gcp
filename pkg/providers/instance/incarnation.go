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
	"errors"
	"fmt"

	"google.golang.org/api/compute/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/utils"
)

// ErrInstanceOwnershipConflict reports a same-named VM that belongs to another
// NodeClaim. Launching a second VM for the name would create a duplicate.
var ErrInstanceOwnershipConflict = errors.New("instance is owned by another NodeClaim")

// ownedNumericID checks a same-named VM against the NodeClaim and returns the
// numeric instance ID that may be recorded as its incarnation:
//   - the VM's ID when it carries this NodeClaim's UID label;
//   - 0 and no error for a VM launched before the ownership label existed, which
//     stays adoptable by name but supplies no trusted incarnation;
//   - ErrInstanceOwnershipConflict when the VM was launched for another UID.
func ownedNumericID(instance *compute.Instance, nodeClaim *karpv1.NodeClaim) (uint64, error) {
	uid := instance.Labels[utils.SanitizeGCELabelValue(utils.LabelNodeClaimUIDKey)]
	switch uid {
	case "":
		return 0, nil
	case string(nodeClaim.UID):
		return instance.Id, nil
	}
	return 0, fmt.Errorf("%w: instance %q belongs to NodeClaim UID %q, not %q", ErrInstanceOwnershipConflict, instance.Name, uid, nodeClaim.UID)
}

// readCreatedInstanceID reads the numeric instance ID of a VM whose insert
// operations did not report one. The fetched VM must carry this NodeClaim's
// ownership label, because a same-named replacement must never supply the
// incarnation that later checks rely on.
func (p *DefaultProvider) readCreatedInstanceID(ctx context.Context, nodeClaim *karpv1.NodeClaim, zone, name string) (uint64, error) {
	created, err := p.computeService.Instances.Get(p.projectID, zone, name).Context(ctx).Do()
	if err != nil {
		return 0, fmt.Errorf("reading the created instance: %w", err)
	}
	id, err := ownedNumericID(created, nodeClaim)
	if err != nil {
		return 0, fmt.Errorf("reading the created instance: %w", err)
	}
	if id == 0 {
		return 0, fmt.Errorf("created instance %q has no numeric instance ID owned by NodeClaim %q", name, nodeClaim.Name)
	}
	return id, nil
}
