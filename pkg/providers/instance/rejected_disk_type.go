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
	"net/http"
	"regexp"

	"github.com/samber/lo"
	"google.golang.org/api/googleapi"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/operator/options"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/disktype"
)

var rejectedDiskTypeMessage = regexp.MustCompile(`\b([a-z][a-z0-9-]*) disk type cannot be used by [a-z0-9-]+ machine type`)

// rejectedDiskType returns the disk type in GCE's synchronous rejection of a disk the machine type cannot
// attach: "hyperdisk-balanced disk type cannot be used by n2-standard-2 machine type."
func rejectedDiskType(err error) string {
	apiErr, ok := errors.AsType[*googleapi.Error](err)
	if !ok || apiErr.Code != http.StatusBadRequest {
		return ""
	}
	match := rejectedDiskTypeMessage.FindStringSubmatch(apiErr.Message)
	if match == nil {
		return ""
	}
	return match[1]
}

func isDiskTypeRejected(err error) bool {
	return rejectedDiskType(err) != ""
}

// markDiskTypeRejected keeps later launches from repeating the rejection. Enablement is per machine family,
// while other rejections can depend on the machine size.
func (p *DefaultProvider) markDiskTypeRejected(ctx context.Context, instanceType string, err error) error {
	diskType, machine := rejectedDiskType(err), instanceType
	if disktype.NeedsEnablement(instanceType, diskType) {
		machine = disktype.Family(instanceType)
	}
	ttl := lo.CoalesceOrEmpty(lo.FromPtr(options.FromContext(ctx)).UnsupportedConfigurationTTL, options.DefaultUnsupportedConfigurationTTL)
	p.unavailableOfferings.MarkDiskTypeRejected(ctx, machine, diskType, ttl)
	return cloudprovider.NewInsufficientCapacityError(fmt.Errorf("%s cannot attach %s disks, skipping it for %s: %w", machine, diskType, ttl, err))
}

// rejectedDiskTypeError returns an error when GCE recently refused to attach one of the node class's disks
// to the machine type.
func (p *DefaultProvider) rejectedDiskTypeError(nodeClass *v1alpha1.GCENodeClass, instanceType string) error {
	for _, disk := range nodeClass.Spec.Disks {
		if disk.Category != "" && p.unavailableOfferings.IsDiskTypeRejected(instanceType, string(disk.Category)) {
			return cloudprovider.NewInsufficientCapacityError(fmt.Errorf("GCE recently refused to attach %s disks to %s", disk.Category, instanceType))
		}
	}
	return nil
}
