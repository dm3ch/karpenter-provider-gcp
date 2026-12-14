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
	"errors"
	"fmt"
	"strconv"

	"google.golang.org/api/compute/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/utils"
)

// ErrInstanceOwnershipConflict reports a same-named VM that is not the one
// launched for this NodeClaim: it belongs to another NodeClaim, or it is not the VM
// whose ID the claim recorded. Launching a second VM for the name would create a duplicate.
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

// adoptedNumericID is ownedNumericID for a VM found by name instead of inserted by
// this call. Core merges the ID Create returns over the one recorded on the
// NodeClaim, so a retried launch must not adopt a VM whose ID differs from the
// recorded one: the label is readable by anyone who can read the NodeClaim, so a
// same-named VM carrying it could otherwise replace the recorded incarnation. A VM
// this call inserted takes its ID from the insert operation and is not checked, so
// a stale annotation on a new claim does not block its launch.
func adoptedNumericID(instance *compute.Instance, nodeClaim *karpv1.NodeClaim) (uint64, error) {
	id, err := ownedNumericID(instance, nodeClaim)
	if err != nil || id == 0 {
		return id, err
	}
	if recorded := nodeClaim.Annotations[v1alpha1.AnnotationInstanceNumericID]; recorded != "" && recorded != strconv.FormatUint(id, 10) {
		return 0, fmt.Errorf("%w: instance %q has ID %d, but NodeClaim %q recorded %s", ErrInstanceOwnershipConflict, instance.Name, id, nodeClaim.Name, recorded)
	}
	return id, nil
}
