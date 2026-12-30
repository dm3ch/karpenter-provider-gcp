# Migration Guide

> For a full list of changes per release, see [GitHub Releases](https://github.com/karpenter-gcp/karpenter-provider-gcp/releases). This file documents changes an operator can observe after upgrading and the steps required, if any; it does not repeat the release notes.

## Unreleased

### Images follow the bootstrap pool's Kubernetes version, not the control plane's

`channel`, `version: latest`, Ubuntu and opaque image ID selectors now resolve against the Kubernetes version of the bootstrap source pool, read from `KUBELET_VERSION` in its instance template, instead of the control plane's version. New nodes inherit kubelet configuration, feature gates and installables from that template, and a newer kubelet can refuse them: with the control plane on 1.35 and the pool on 1.34, nodes did not register. New nodes now follow the control plane with the same lag as the pool, as before v0.9.0. See [Kubernetes version](docs/image-selection.md#kubernetes-version).

Check these things before upgrading:

- **A bootstrap pool behind the control plane**: the resolved image moves back to the pool's release. Karpenter marks nodes launched on the newer release as drifted and replaces them according to your disruption budgets. To keep the newer release, upgrade the bootstrap pool to the control plane's version before you upgrade Karpenter.
- **Source pool not readable at startup**: until the pool and its template are read, image resolution reports `ImageLookupFailed` and retries. Before, image resolution did not wait for the pool.

### Controller PriorityClass defaults to `system-cluster-critical`

`controller.priorityClassName` now defaults to `system-cluster-critical` instead of `gmp-critical`, and the chart creates a ResourceQuota (`karpenter-critical-pods` for a release named `karpenter`) in the release namespace, because GKE admits `system-*-critical` pods outside `kube-system` only when one exists. The controller no longer depends on Google Managed Service for Prometheus, whose operator creates `gmp-critical`. Anyone who installs the chart with the default class is affected: `helm upgrade` rolls the controller Deployment, and the pods run at priority 2000000000 instead of 1000000000. No action is required, and existing nodes are not changed.

Check these things before upgrading:

- **Your own `controller.priorityClassName`**: it still applies. The ResourceQuota is only needed for `system-node-critical` and `system-cluster-critical`; set `resourceQuota.enabled=false` if you use another class, install into `kube-system`, or manage the quota yourself. If you also enable the optional node-problem-detector outside `kube-system`, keep the quota or create your own one for `system-node-critical`, which its pods use; without it GKE rejects them and early Spot preemption notices stop.
- **Whoever runs `helm upgrade`** needs permission to create a ResourceQuota in the release namespace. If you keep `gmp-critical`, set `controller.priorityClassName=gmp-critical` and `resourceQuota.enabled=false`, with the same node-problem-detector exception.
- **Clusters that created `gmp-critical` by hand** can delete it once nothing uses it; the chart no longer references it.

See [Controller PriorityClass](docs/settings.md#controller-priorityclass).

### Instance type memory follows what registered nodes report

`VM_MEMORY_OVERHEAD_PERCENT` now estimates an instance type's memory only until a node of that type and boot image registers. After that, Karpenter uses the capacity the node reports, including from nodes registered before the upgrade, and computes percentage `evictionHard.memory.available` from it. If you raised the setting as a safety margin, that margin no longer applies to these types. `GCENodeClass`es that use the same image share the value, and the smallest one wins. No action is required, and existing nodes are not changed.

### New nodes carry the GKE provisioning and Spot labels

New nodes get `cloud.google.com/gke-provisioning` (`spot` or `standard`), and Spot nodes get `cloud.google.com/gke-spot=true`, as GKE node pool nodes do. Both are now well-known labels: a pod or NodePool that selects one of them selects the capacity type. The label `gke-provisioning` without the prefix stays. Existing nodes do not get the labels until they are replaced. If no NodePool sets these labels, existing nodes are not changed, replaced or marked as drifted. See [GKE Spot labels](docs/examples/advanced.md#gke-spot-labels).

Check these things before upgrading:

- **NodePools that set one of these labels** in `spec.template.metadata.labels` or in `requirements`: the label now limits the pool to the matching capacity type. An existing NodeClaim whose label does not agree with its capacity type, for example an on-demand NodeClaim with `cloud.google.com/gke-spot: "true"`, is marked as drifted (`InstanceTypeNotFound`). With a value that GKE does not use, the pool launches nothing. Remove the label or make it agree with the capacity type before you upgrade. A change to template labels also marks the pool's NodeClaims as drifted.
- **Pods that select one of these labels**: a NodePool that does not define the labels no longer rejects such a pod. Karpenter launches a node of the matching capacity type for it.
- **Pods that exclude Spot through these labels**: `DoesNotExist` and `NotIn` still match Spot nodes from the earlier release, which have no labels. In a NodePool that allows both capacity types, such pods also prevent replacement of their on-demand node with a cheaper one. Use `karpenter.sh/capacity-type: on-demand` for these pods.

### Launched VMs are recorded by numeric ID and NodeClaim UID

New VMs carry a `karpenter-k8s-gcp-nodeclaim-uid` label with the NodeClaim UID, and the claim records the VM's numeric Compute Engine ID in `karpenter.k8s.gcp/instance-numeric-id`, so a VM recreated under the same name can be told apart from the one Karpenter launched. A same-named VM that belongs to another NodeClaim is no longer adopted. A NodeClaim still mid-launch when you upgrade can find a VM from the earlier release, which has no label, and does not adopt it: its create reports `InstanceIncarnationUnknown` as an insufficient-capacity error, Karpenter deletes the claim at once, and a new claim launches a new VM; see [troubleshooting](docs/troubleshooting.md#nodeclaim-is-replaced-at-launch-with-instanceincarnationunknown). Nodes launched by an earlier release are not changed or replaced, but until they are replaced they carry no VM ID and cannot use the attested enrollment added later in this stack.

### Adopted VMs keep their boot image: `compute.disks.get` required

When a launch is retried and Karpenter adopts the VM from the earlier attempt, it now reads that VM's boot image from its boot disk, because Compute Engine does not return the image on `instances.get` or `instances.list`. Previously the NodeClaim got an empty `status.imageID` and was replaced with `ImageDrift` right after launch. A NodeClaim whose image is unknown is no longer reported as image-drifted.

**Action required:** update the controller's custom IAM role from [`deploy/iam/karpenter-controller-role.yaml`](deploy/iam/karpenter-controller-role.yaml) to add `compute.disks.get` before upgrading. Without it, provisioning still succeeds, but an adopted VM's NodeClaim has no `status.imageID` and is not replaced when its image drifts.

### Kubelet enrollment on clusters with Shielded GKE Nodes disabled

With Shielded GKE Nodes disabled, GKE nodes enroll as the legacy `kubelet` requester without a TPM proof. The controller now approves this only for the initial enrollment of one launched, unregistered NodeClaim whose live VM matches the numeric instance ID recorded on the claim and carries its NodeClaim UID label, only while a fresh read of the cluster setting (existing `container.clusters.get`) says disabled, and only if the original requester is allowed to `create certificatesigningrequests/nodeclient`. This is weaker than a TPM proof: the VM association does not show who sent the request, and a holder of the shared credential can ask for another eligible pending claim. See the [CSR approval contract](docs/security/csr-approval.md#legacy-bootstrap-with-shielded-gke-nodes-disabled).

Nothing changes for clusters with Shielded GKE Nodes enabled: the `kubelet-nodepool-bootstrap`, `kubelet-bootstrap` and self-renewal approvals are unchanged, and no node is replaced.

- The chart adds `create` on `subjectaccessreviews` to the controller's ClusterRole. If you manage RBAC yourself, add it. No GCP IAM change is needed.
- New VMs carry a NodeClaim UID label and the claim records the VM ID in `karpenter.k8s.gcp/instance-numeric-id`. Claims and VMs created earlier have neither, so a legacy request for them stays pending, and an unlabelled VM is no longer adopted by a new claim (`InstanceIncarnationUnknown`). There is no backfill.
- **Not validated** on real GKE: the legacy path (it has unit tests only), certificate rotation and drain-time re-enrollment. See [Proposal 0015](proposals/0015-gce-instance-bound-csr-approval.md).

### Machine types that cannot attach a node class's disk category are no longer offered

A `GCENodeClass` whose boot or data disks set a `category` (for example `pd-balanced`) is no longer offered machine types that cannot attach it (for example `n4`). Earlier releases offered them and the launch failed with HTTP 400 (`pd-balanced disk type cannot be used by n4-standard-2 machine type`), which was not treated as a capacity error, so Karpenter could keep choosing the same type. Disks without a `category` and machine families with no known disk compatibility are not affected.

- **Check NodePools** whose machine types are all incompatible with their node class's disks: they now have no instance types instead of failing at launch. Change the disk `category` or the NodePool requirements.
- **Hyperdisk Balanced on C2D, E2, N1, N2 and N2D** needs [enablement by Google](https://docs.cloud.google.com/compute/docs/disks/hyperdisks) that the API does not report, so these types stay offered. If Compute Engine refuses the disk, Karpenter skips that machine family and disk type for `UNSUPPORTED_CONFIGURATION_TTL` (`controller.settings.unsupportedConfigurationTTL`, default 1h) and tries the next type. For other disk types it skips only that machine type. The refusal counts as insufficient capacity, so the Spot to on-demand fallback still works.

No configuration change is required.

### Source pool metadata is reused for 30 seconds

The controller now reuses the metadata it reads from the bootstrap source pool's instance template for 30 seconds per pool, and concurrent launches share one lookup. A node launched within 30 seconds after GKE changes the template, for example after a node pool upgrade or a credential rotation, can get the earlier metadata, including the earlier cluster CA certificate. This affects every cluster, but no action is required: the next launch after the 30 seconds reads the current template. If you rotate credentials, wait 30 seconds before you rely on new nodes to carry the rotated CA. Failed lookups are not cached, and existing nodes are not changed or replaced. See [Bootstrap pool selection](docs/bootstrap-pool.md).

### Karpenter core v1.16: repair budgets, offerings, metrics and DRA startup check

This release embeds karpenter-core v1.16. Its NodePool CRD defaults `spec.disruption.budgets[].reasons` to `Empty`, `Drifted` and `Underutilized`, so a budget with no `reasons` no longer applies to `Unhealthy` (node repair). This reverses the [core v1.15](#karpenter-core-v115-node-repair-and-disruption-metrics) behavior, where such a budget, including an all-reason `nodes: "0"`, also limited repair. The controller alone does not change this: upgrading the CRD does, and stored NodePools take the default when they are read.

- **Affected:** NodePools with `NodeRepair` enabled (and `legacyNodeRepair` off) that rely on a budget without `reasons`, typically `nodes: "0"`, to hold back repair. Repairs they held back can now proceed once the CRD is upgraded.
- **Before upgrading the CRD:** to keep a budget limiting repair, list `Unhealthy` together with the reasons it already covers. A `nodes: "0"` freeze that blocks every disruption needs `reasons: [Empty, Drifted, Underutilized, Unhealthy]`; `reasons: [Unhealthy]` alone would stop it blocking the other three. Budgets that only list `Empty`, `Drifted` and `Underutilized` are unchanged. See [Node repair](docs/node-repair.md#interaction-with-disruption-budgets).
- **Only if you enable `terminateFirstDrift` or `terminateFirstRepair`:** machine types the NodeClass cannot launch (no usable image yet, or a disk category the machine type rejects) are now reported as incompatible, not just unavailable. A static NodePool whose types are all incompatible is held back from drift and repair, with a `DisruptionBlocked` event about full capacity reservations, instead of being replaced first. Resolve the NodeClass image or disk problem. Nothing changes with the gates off.
- **Metrics:** core no longer emits the deprecated generic `operator_status_condition_*` and `operator_termination_*` metrics. The `method` label of the cloud provider metrics reports `GetDriftStatus` instead of `IsDrifted`. `karpenter_scheduler_unschedulable_pods_count` loses its `controller` label, so queries that filter on it stop matching. `karpenter_voluntary_disruption_consolidation_timeouts_total` gains a `timeout_scope` label (`candidate_loop` or `scheduling_simulation`), which splits each series in two; use `sum by (consolidation_type) (...)` to keep per-type totals. Update dashboards and alerts that use them.
- **Clusters that set `controller.settings.ignoreDRARequests: false`** now fail at startup, with an explanatory error, unless the API server serves `resource.k8s.io/v1` (Kubernetes 1.34 and later). The default, `true`, is unaffected. The chart now grants `get`, `list` and `watch` on `deviceclasses`, `resourceclaims`, `resourceclaimtemplates` and `resourceslices` in `resource.k8s.io`, which DRA needs; custom RBAC must grant them too. Core v1.16 also reads `resourceclaimtemplates` for CapacityBuffers that reference one.

Two new alpha feature gates, both off by default, are available as `controller.featureGates.nodePoolDriftBackoff` and `controller.featureGates.predictionEnabled` (VPA-informed node sizing). Enabling `predictionEnabled` also grants the controller read access to `verticalpodautoscalers` and `jobs`; custom RBAC must grant it too. See [Settings](docs/settings.md#feature-gates).

The [Terraform module](deploy/terraform/README.md#vertical-pod-autoscaling) has a new `vpa_enabled` input that enables GKE vertical Pod autoscaling, which `predictionEnabled` needs for the `VerticalPodAutoscaler` CRD. Leaving it unset changes nothing and keeps whatever setting the cluster has.

No new GCP IAM permissions are required. Kubernetes RBAC changes only for `predictionEnabled` and for DRA, as above. Existing nodes are not changed.

## v0.9.0

### Upgrading from v0.8.0 or earlier: CSR approval is restricted

v0.8.2 fixed a security issue in kubelet client CSR approval ([GHSA-54c4-fghw-84cc](https://github.com/karpenter-gcp/karpenter-provider-gcp/security/advisories/GHSA-54c4-fghw-84cc)). The controller approves a `kube-apiserver-client-kubelet` CSR only for a node that belongs to a Karpenter NodeClaim. It does not approve `kubelet-serving` CSRs. The chart ClusterRole keeps only `get`, `list` and `watch` on `certificatesigningrequests`, `update` on `certificatesigningrequests/approval`, and `approve` for the `kube-apiserver-client-kubelet` signer. If you manage this ClusterRole outside the chart, or if you relied on Karpenter to approve CSRs for other nodes, update your setup before you upgrade. See [CSR approval](docs/security/csr-approval.md).

### Default memory and CPU reservations follow the GKE density-aware formula

New nodes whose selected bootstrap release is `1.36.6-gke.1146000` or later, including every 1.37 release, reserve memory as the lower of the earlier tiered reservation and `15 MiB × maxPods + BaseOverhead` (500 MiB on COS, 700 MiB on Ubuntu), and cap the CPU reservation at 1000m, matching GKE node pools. On a 16 GiB COS node with 110 pods the memory reservation falls from 2662 MiB to 2150 MiB, so nodes report more allocatable memory and workloads may pack onto fewer nodes. Existing nodes are unchanged until replaced. Node classes with the `Custom` image family keep the earlier formula.

To keep the earlier values, set `spec.kubeletConfiguration.kubeReserved` `cpu` and `memory` explicitly. See [Default CPU and memory reservations](docs/examples/advanced.md#default-cpu-and-memory-reservations).

### System memory protection follows each node's `kubeReserved` memory

On GKE `1.36.6-gke.1146000` and later, nodes set `memory.min` on `system.slice` from the `MEMORY_RESERVED_MB` value in their bootstrap configuration, which protects that much memory for system services from reclaim. Karpenter copied that value from the source node pool, so every node got the source pool's reservation regardless of its size (for example, 1819 MiB from an `n2-standard-2` pool), and nodes with 2 GiB of memory ran out of memory during boot. Karpenter now sets it to each node's own `kubeReserved` `memory`, so the protected amount matches what the kubelet withholds from pods. Existing nodes are unchanged until replaced.

If you set a low `spec.kubeletConfiguration.kubeReserved` `memory`, the container runtime and other system services get that lower protection instead of the source pool's value. Karpenter does not cap the value; a reservation close to the machine's memory can make the node run out of memory during boot. See [Default CPU and memory reservations](docs/examples/advanced.md#default-cpu-and-memory-reservations).

### Karpenter creates the Node on GKE control plane node creation clusters

On clusters with `nodeCreationConfig.nodeCreationMode = VIA_CONTROL_PLANE`, GKE does not create a `Node` for Karpenter VMs, so NodeClaims never registered. The controller now creates the `Node` for NodeClaims whose kubelet certificate it approved. The chart adds `create` to the `nodes` rule of the core ClusterRole; operators who manage that ClusterRole themselves must add it. `VIA_KUBELET` clusters see no change: Karpenter never creates a `Node` there. See [Node creation](docs/node-creation.md).

### Core node bootstrap follows the selected release, not the source pool

**Upgrade CRDs before the controller**, using the separate `karpenter-crd` release or the project's CRD upgrade procedure. Helm does not upgrade CRDs from the controller chart's `crds/` directory. The additive `status.images[].kubernetesVersion` field must be preserved by the schema; otherwise, new launches keep waiting for complete image status. Allow normal NodeClass reconciliation to refresh old rows. Existing VM adoption remains available during that refresh or an artifact outage.

New COS nodes use the GKE release of their selected official image/channel. Ubuntu and opaque custom image IDs use an exact API-server version snapshot captured during image resolution, instead of the source pool's kubelet release. Image/date pins and explicit source-pool preference remain unchanged; custom images must support the captured release. The Ubuntu image-catalog migration for GKE1.36 is not included.

Allow controller HTTPS access to `https://storage.googleapis.com/gke-release/kubernetes/release/` for scripts and checksum sidecars; nodes continue to need required archives unless matching preloads exist. Source URLs/hashes/scripts no longer select or override the core release. No new mirror setting is provided. Inherited installables/runtime policy remain unchanged under the accepted compatibility assumption; no matching-version source pool is created automatically.

Existing nodes are not upgraded in place, and a release-only status change with the same image is not a new drift trigger. See [Bootstrap release](docs/image-selection.md#bootstrap-release).

### `kubeletConfiguration.maxPods` is limited to 512

`spec.kubeletConfiguration.maxPods` now accepts at most 512, GKE Standard's limit, and values from 257 to 512 get a `/22` Pod alias range per node instead of `/23`. Upgrade CRDs before the controller. A NodeClass with a larger value is rejected on its next update; lower it first. No other action is required: values up to 256 keep their ranges. A `/22` per node needs a Pod secondary range with room for it. See [Pod density](docs/examples/advanced.md#pod-density).

### Ubuntu images follow the GKE 1.36 image project; `family: Ubuntu` takes `osVersion`

On GKE 1.36 and later, Ubuntu images come from `gke-ubuntu-node-images` instead of `ubuntu-os-gke-cloud`; earlier minors are unchanged. Allow the new project in the controller's trusted-image-project policy and any VPC Service Controls perimeter. The move replaces no existing node: GKE uses the same image names in both projects.

**Upgrade CRDs before the controller.** `imageSelectorTerms[].osVersion` selects the Ubuntu release for `family: Ubuntu` (`"22.04"`, `"24.04"`, `"26.04"`, or `default`, GKE's release for the cluster version; omitted means `default`) and is rejected for other families. `default` can change the release, and drift nodes, when a cluster upgrade crosses a version where GKE moves its default (1.32.1: 22.04 to 24.04).

**Deprecation:** the families `Ubuntu2404` and `Ubuntu2204` are deprecated and will be removed in a future release, announced here first. They resolve exactly like `Ubuntu` with `osVersion: "24.04"`/`"22.04"`, so switching drifts no node; please switch now. Ubuntu 26.04 is available only through `family: Ubuntu`.

```yaml
# Before
imageSelectorTerms:
  - family: Ubuntu2404
    version: latest

# After
imageSelectorTerms:
  - family: Ubuntu
    osVersion: "24.04"
    version: latest
```

**Faster startup on 1.36+.** Karpenter prefers the per-patch image GKE boots its own Ubuntu pools with (components preloaded): nodes were Ready in about 80 seconds instead of 204. Its base build can be older than the newest plain build, so the first reconciliation can replace `latest` Ubuntu nodes once; use NodePool disruption budgets or pin `version: vYYYYMMDD`. The per-patch image is 12 GiB and GCE rejects a smaller boot disk, so raise an explicit Ubuntu boot disk of 10 or 11 GiB (`spec.disks[].sizeGiB`) to at least 12 before upgrading a cluster to 1.36+. See [Ubuntu per-patch images](docs/image-selection.md#ubuntu-per-patch-images).

GKE publishes each Ubuntu release only for some minors, and Karpenter never substitutes another (November 2026: 22.04 through 1.31, 24.04 for 1.31–1.37, 26.04 for 1.37 and 1.38 alpha). A NodeClass whose release has no image for the cluster's minor reports `ImagesReady=False` / `ImageResolutionFailed`; change `osVersion` (nodes then drift) before upgrading the cluster. See [OS families](docs/image-selection.md#os-families).

### Release distribution moves to GHCR OCI

Controller images use `ghcr.io/karpenter-gcp/karpenter-provider-gcp:vX.Y.Z`. Helm charts use `oci://ghcr.io/karpenter-gcp/karpenter-provider-gcp/charts/karpenter` and `/karpenter-crd` with version `X.Y.Z`. Use Helm 3.8+ or Helm 4; replace indexed chart references in Helm automation and allow GHCR image pulls in registry policies. Keep existing release names, namespaces and configured values; upgrade CRDs before the controller. A pinned `controller.image.repository` still overrides the new default and must be updated explicitly.

Use GHCR for all release versions, including backfilled historical releases; replace Pages chart-repository URLs in existing automation with the OCI references above. See the [installation guide](docs/getting-started/installation.md) for installation and verification, and the [upgrade guide](docs/getting-started/upgrading.md) for version selection.

Development images use `ghcr.io/karpenter-gcp/karpenter-provider-gcp`, tagged `sha-<full-commit-sha>` and mutable `main`, alongside the `vX.Y.Z` release tags. Development builds do not publish `latest`. They are not supported production releases; prefer a verified digest rather than a mutable tag.

## v0.8.0

### Source-pool swap and zswap settings are no longer inherited

New nodes no longer inherit swap or zswap settings from the GKE bootstrap source pool, even when `linuxNodeConfig.swapConfig` is omitted. Existing nodes are unchanged. If you relied on inherited boot-disk swap, configure `spec.linuxNodeConfig.swapConfig.enabled: true` before provisioning replacement nodes. Other swap profiles and zswap are not supported by this field. See [Swap](docs/examples/advanced.md#swap).

### On-demand shutdown settings no longer depend on the source pool

New on-demand nodes use `0s` for both kubelet shutdown grace periods instead of inheriting shutdown settings from the bootstrap source node pool. Priority-based shutdown periods from the source are also discarded. Spot defaults remain `30s` total and `15s` for critical pods.

If you relied on source-pool graceful shutdown, set the desired values explicitly on each affected GCENodeClass before provisioning replacement nodes:

```yaml
spec:
  kubeletConfiguration:
    shutdownGracePeriod: 30s
    shutdownGracePeriodCriticalPods: 15s
```

This changes newly provisioned nodes only; existing nodes are not reconfigured in place. Changing NodeClass settings can trigger normal drift replacement. No hash-version bump or forced rollout is introduced for the default-policy change. See [Graceful node shutdown](docs/examples/advanced.md#graceful-node-shutdown).

### Telemetry is off by default

The controller no longer sends resource totals and Spot interruption events to CloudPilot AI unless `TELEMETRY` is `true` (Helm: `controller.settings.telemetry`). To keep sending them, set it to `true`. See [Telemetry](docs/settings.md#telemetry).

### Instance types that hit GCE quota are skipped for 30 minutes

A launch can fail because a GCE project quota, such as `N2_CPUS` or `NVIDIA_L4_GPUS`, is exhausted (`QUOTA_EXCEEDED`). Karpenter now marks that instance type unavailable for the same capacity type in every zone of the region for 30 minutes. New NodeClaims try other instance types instead of retrying the quota-blocked one. A Spot NodeClaim whose Spot attempts all fail for capacity or quota can fall back to on-demand. Previously, every new NodeClaim retried the same instance type.

No action required. To change the backoff, set `QUOTA_EXCEEDED_TTL` (Helm: `controller.settings.quotaExceededTTL`), for example to `1h`. To keep the previous behavior, set it to `0s`. Negative values stop the controller at startup. After you raise a quota, the instance type stays unavailable until the TTL expires or the controller restarts. See [Quota exhaustion](docs/settings.md#quota-exhaustion).

### Container-Optimized OS images are ranked per variant

COS `latest` now selects the newest usable image independently for amd64 CPU, arm64 CPU, and NVIDIA, falling back to older compatible catalog entries during publication. `ImagesReady=True` can contain a partial set: only supported instance types launch, and image drift waits for a compatible replacement. Channel and version pins remain exact; Ubuntu selection is unchanged.

No API changes or migration action required. See [COS image selection](docs/image-selection.md#container-optimized-os-variants) and [readiness conditions](docs/troubleshooting.md#gcenodeclass-not-becoming-ready), including the new `ImageUnavailable` and `ImageLookupFailed` reasons.

### Default node service account lookup failures now stop startup

When `DEFAULT_NODEPOOL_SERVICE_ACCOUNT` is unset, the controller now exits if the Compute Engine project lookup fails, rather than continuing with an unresolved default service account. Pod restarts retry the lookup. This also applies when every `GCENodeClass` sets `spec.serviceAccount`.

Ensure the controller can reach the Compute Engine API and has the existing `compute.projects.get` permission, or set `DEFAULT_NODEPOOL_SERVICE_ACCOUNT` (Helm: `controller.settings.defaultNodepoolServiceAccount`) to skip this lookup. NodeClass-level service accounts still take precedence. No new IAM permission is required.

### New IAM permission required for resource manager tags: `compute.instances.createTagBinding`

Setting the new `GCENodeClass.spec.resourceManagerTags` field requires the controller's service account to have `compute.instances.createTagBinding` on the project, which is now included in [`deploy/iam/karpenter-controller-role.yaml`](deploy/iam/karpenter-controller-role.yaml). If you created the `karpenter_controller` custom role from an earlier version of that file, update it with `gcloud iam roles update` before you set `resourceManagerTags`; without it, instance creation fails for that NodeClass. The service account also needs `roles/resourcemanager.tagUser` on the tag values, their tag key, or a parent resource. No action is required if you don't use `resourceManagerTags`. See [Resource manager tags](docs/examples/networking.md#resource-manager-tags).

### Persistent disks now carry Karpenter ownership labels: `compute.disks.setLabels` required for all NodeClasses

New persistent disks created from `spec.disks`, including the boot disk, now carry the same Karpenter labels as their VM: `karpenter-sh-nodepool`, `karpenter-k8s-gcp-gcenodeclass`, `goog-k8s-cluster-name`, and `goog-k8s-cluster-location`. Use them to attribute disk costs or find disks by NodePool, NodeClass, or cluster. These labels take precedence over `spec.labels` entries with the same keys. Existing disks are not relabeled.

**Action required:** every NodeClass now creates labeled disks, so the controller's service account needs `compute.disks.setLabels` even when `spec.labels` is empty. If you created the `karpenter_controller` custom role without it, update the role from [`deploy/iam/karpenter-controller-role.yaml`](deploy/iam/karpenter-controller-role.yaml) before upgrading; otherwise, provisioning fails.

### `deploy/terraform/` module: Dataplane V2, system node pool, and release channel

If you manage a cluster with [`deploy/terraform/`](deploy/terraform/), review `terraform plan` before you apply this version. Three changes affect clusters the module already created:

- **Dataplane V2 by default.** `datapath_provider` defaults to `ADVANCED_DATAPATH` (GKE Dataplane V2), which routes Services with Cilium/eBPF instead of kube-proxy and always enforces NetworkPolicy. GKE sets the datapath only at cluster creation, so applying the new default replaces an existing cluster. To keep your cluster, set `datapath_provider = "LEGACY_DATAPATH"`.
- **New system node pool.** The module now creates a node pool named `${common_name}-system` for Karpenter and essential cluster workloads. Karpenter doesn't manage it. It defaults to one `n2-standard-2` node per zone, so a regional cluster gets one node in each of its zones. To run fewer nodes, set `system_node_locations` to a single zone. Adjust size with `system_machine_type`, `system_node_count`, and `system_disk_size_gb`.
- **Explicit release channel.** The cluster is enrolled in `release_channel`, which defaults to `STABLE`. If your cluster uses another channel, set `release_channel` to that channel to keep it.

The module also no longer declares its own `provider "google"` block. Configure the provider in your root configuration when you call it as a module. Resource names, CIDR ranges, and the logging and monitoring settings keep their previous defaults. See [`deploy/terraform/README.md`](deploy/terraform/README.md) for all inputs.

### Karpenter core v1.15: node repair and disruption metrics

`NodeRepair` remains disabled by default. If you already enable it, repair now uses the modern voluntary disruption method: initialized-node repairs respect budgets applying to `Unhealthy` (including budgets with no `reasons`), the Node's `karpenter.sh/do-not-repair` annotation, and replacement feasibility. An all-reason `nodes: "0"` budget now blocks these repairs. Replacement capacity is initialized before the unhealthy NodeClaim is deleted; unavailable capacity or scheduling constraints can delay repair. GCP's condition tolerations and forceful, zero-grace termination after staging are unchanged.

To retain the previous forceful repair controller, explicitly set:

```yaml
controller:
  featureGates:
    nodeRepair: true
  settings:
    legacyNodeRepair: true
```

Otherwise, review your disruption budgets before upgrading. Restrict consolidation-only budgets to `Empty`, `Underutilized` and `Drifted`, and adjust any remaining restrictive budgets applying to repair. You may then add an appropriate `Unhealthy` budget. The most restrictive matching budget wins: an `Unhealthy` budget cannot override an all-reason `nodes: "0"` budget. See [Node repair](docs/node-repair.md).

Upgrade the Karpenter CRDs alongside the controller before using `Unhealthy` budget reasons. Helm does not upgrade CRDs in the controller chart's `crds/` directory; use the project's CRD upgrade procedure or upgrade the separate `karpenter-crd` release. Custom Kubernetes RBAC must now permit `get`, `list` and `watch` on Services; opting into `podDeletionCostManagement` also requires `patch` on Pods. No new GCP IAM permissions are required.

Disruption metrics now use lowercase reason values and add `consolidation_policy` and `termination_mode` dimensions. Update dashboards, alerts and recording rules that filter old reason values or depend on the previous label set. Metric reason values are lowercase; NodePool budget reasons remain capitalized.

`spec.disruption.consolidateAfter` is now optional and defaults to `0s`. Existing explicit values are unchanged. When adopting manifests that omit it, set a delay or `Never` if immediate consolidation eligibility is not intended.

The new terminate-first and pod deletion-cost gates remain disabled by default. Dynamic terminate-first still requires reserved capacity, which GCP does not support; static NodePool node-limit handling is available. Native reboot and pre-registration CSI attachment-limit predictions are not implemented by this migration. See [Settings](docs/settings.md) for opt-in behavior and limitations.

### Corrected disk compatibility for C4A and N4

New C4A and N4 nodes no longer advertise `disk-type.gke.io/pd-balanced` or `disk-type.gke.io/pd-ssd`. Karpenter excludes these families when workloads require either label.

Existing Nodes and NodeClaims retain their old labels. Replace affected nodes or remove both unsupported labels from affected Nodes and NodeClaims before relying on disk topology for placement. This change does not migrate disks or add disk affinity to existing PersistentVolumes.

### Adopting the bare-metal selector

No configuration changes are required when upgrading. The new `karpenter.k8s.gcp/instance-bare-metal` label does not change instance selection or cause drift unless you add requirements that use it.

The following caveats apply only when adopting the new label on an existing pool. Existing Nodes and NodeClaims do not receive the label automatically.

Use `In ["false"]` to require VMs, or `In ["true"]` to require bare metal. Both reject unlabeled legacy nodes. Adding either requirement to a NodePool marks unlabeled legacy NodeClaims as drifted. Replacement follows normal disruption controls. Pods that explicitly select this label cannot use unlabeled existing Nodes. Karpenter may provision a new matching node even when those existing Nodes have spare capacity.

## v0.7.0

### Multiple pod CIDR ranges on GCENodeClass

`GCENodeClass` now accepts `spec.subnetRangeNames`, a list of GKE secondary IPv4 range names for pod alias IPs. When more than one name is eligible, Karpenter prefers the range with the most Compute-reported free IPv4 addresses and retries remaining names if Compute returns IP space exhausted. Resolved names and optional integer `totalFreeIP` counts are published on `status.subnetRanges`.

`spec.subnetRangeName` is deprecated but remains supported for backward compatibility. Use `spec.subnetRangeNames` instead, even for a single range. The two fields are mutually exclusive. Either field completely replaces the discovered range list; overrides are not merged with cluster ranges. If neither is set, Karpenter now considers the cluster default plus additional pod ranges reported by GKE on the primary subnetwork.

**Recommended migration:** replace `subnetRangeName: pods` with `subnetRangeNames: [pods]`, using your existing range name, and remove `subnetRangeName`. No immediate action is required; removal of the deprecated field will be announced separately. Migrating from `subnetRangeName` to `subnetRangeNames` marks existing nodes as drifted and may cause Karpenter to replace them.

**Default behavior change:** NodeClasses with both fields omitted can now allocate from additional cluster pod ranges. To retain default-range-only allocation, set `subnetRangeNames: [CLUSTER_DEFAULT_RANGE_NAME]`. Otherwise, omit both fields to use all cluster-level ranges, or set `subnetRangeNames` to restrict allocation to specific ranges. Ranges on separate additional subnetworks are not discovered.

**Capacity reporting:** `status.subnetRanges[].totalFreeIP` is optional. Zero is a reported count; an omitted count means unknown capacity. Counts are cached for one minute and do not guarantee an allocatable contiguous pod CIDR block. A failed or timed-out capacity read leaves launch order unchanged and clears status counts; allocation still relies on Compute insertion and range fallback.

The controller now reads `subnetworks.get` with `WITH_UTILIZATION` for capacity. The custom role already includes `compute.subnetworks.get`; ensure the controller also has that permission in any Shared VPC host project containing the target subnetwork. No new IAM permission is added.

### New IAM permission required: `compute.machineTypes.get`

Registering a `GCECustomMachineType` requires the controller's service account to have `compute.machineTypes.get`, in addition to the existing `compute.machineTypes.list`. Add it to your controller's IAM role before upgrading; see [`deploy/iam/karpenter-controller-role.yaml`](deploy/iam/karpenter-controller-role.yaml). Without it, every `GCECustomMachineType` registration is treated as a transient failure and retried rather than marked `Ready=False` — it stays stuck at `Ready=Unknown` indefinitely instead of surfacing a clear error, so check the controller logs for `PermissionDenied` if a registration never becomes `Ready`.

### NodeClass labels now apply to newly provisioned persistent disks

`GCENodeClass.spec.labels` now applies to the VM instance and all persistent disks created from `spec.disks`, including the boot disk. Existing disks are not relabeled by this change, and local SSDs and CSI-managed volumes are outside its scope.

**Action required:** update the controller's custom IAM role from [`deploy/iam/karpenter-controller-role.yaml`](deploy/iam/karpenter-controller-role.yaml) before upgrading. Compute Engine requires `compute.disks.setLabels` when creating a disk with labels through `instances.insert`; without it, provisioning fails for NodeClasses with non-empty `spec.labels`.

### Replace the non-working local SSD disk category

`GCENodeClass.spec.disks[].category: local-ssd` never provisioned local SSDs successfully and is no longer accepted by the CRD. If your NodeClass uses it, remove that disk entry before upgrading the CRD. To provision local SSDs, use `spec.localSsdMode` (`RawBlock` by default; set `Ephemeral` for kubelet storage). For configurable machine families (`n1`, `n2`, `n2d`, `c2`, `c2d`), declare `karpenter.k8s.gcp/instance-local-ssd-count` on the NodePool and select one exact count through the NodePool or Pod requirements. Fixed-count local SSD machine types, such as `c4d-standard-8-lssd`, do not need a Pod count selector. See [Proposal 0003](proposals/0003-local-ssd-support.md#migration) for examples.

---

## v0.6.0

### CapacityBuffer requires the CRD to already be installed; the CRD is not installed by this provider

This provider does not ship the `CapacityBuffer` CRD in either the `karpenter` or `karpenter-crd` chart. GKE provides it natively starting at `1.35.2-gke.1842000`. Setting `controller.featureGates.capacityBuffer: true` now checks the cluster for the CRD (`autoscaling.x-k8s.io/v1beta1/CapacityBuffer`) at Helm template time and fails the install/upgrade if it isn't present, instead of silently enabling a feature the controller can't back with a CRD.

### Unsupported instance labels removed

The provider no longer registers or exposes the following GCP instance labels:

- `karpenter.k8s.gcp/instance-category`
- `karpenter.k8s.gcp/instance-cpu-model`

`instance-category` was derived from the leading letters of the machine family, but those letters do not match GCP's machine categories. For example, `c2` and `c2d` are compute-optimized, while `c3`, `c3d`, and `c4` are general-purpose. `instance-cpu-model` was registered but never populated.

**Action required:** remove these labels from NodePool requirements and workload scheduling constraints before upgrading. Use `karpenter.k8s.gcp/instance-family` when you need to target specific GCP machine families.

---

## v0.5.0

### Empty-node disruption now follows upstream Karpenter NodePool rules

The provider no longer runs its separate empty-node cleanup controller. Empty nodes are now removed only through Karpenter's standard disruption controller, so NodePool `spec.disruption.consolidateAfter`, `consolidationPolicy`, and disruption budgets are honored consistently.

A node that only contains a GKE `konnectivity-agent` Deployment pod is not considered empty by Karpenter core because the pod is Deployment-owned, not DaemonSet-owned. This avoids provider-induced delete/provision churn, but it can leave a lightly used node in place until normal underutilized consolidation can safely remove or replace it. First-class handling for non-DaemonSet system workloads should be revisited after upstream Karpenter support matures.

**Action required:** review NodePool disruption settings if you relied on immediate provider-side empty-node deletion:

```bash
kubectl get nodepools -o yaml
```

Use `WhenEmptyOrUnderutilized` when you want Karpenter to consider consolidating lightly loaded nodes, including nodes that only run reschedulable system Deployment pods.

### Reserved `GCENodeClass.spec.metadata` keys are rejected

`GCENodeClass.spec.metadata` remains available for custom Compute Engine instance metadata, but it now rejects keys reserved by GKE bootstrap metadata.

The following keys are rejected:

- `cluster-location`
- `cluster-name`
- `cluster-uid`
- `common-psm1`
- `configure-sh`
- `containerd-configure-sh`
- `disable-address-manager`
- `enable-os-login`
- `gci-ensure-gke-docker`
- `gci-metrics-enabled`
- `gci-update-strategy`
- `instance-template`
- `install-ssh-psm1`
- `k8s-node-setup-psm1`
- `kube-env`
- `kube-labels`
- `kubeconfig`
- `kubelet-config`
- `startup-script`
- `user-data`
- `user-profile-psm1`
- `windows-startup-script-ps1`

**Action required:** audit existing `GCENodeClass` objects and remove these keys from `spec.metadata` before upgrading the CRD:

```bash
kubectl get gcenodeclasses -o yaml
```

Non-reserved custom metadata keys continue to work.

---

## v0.4.0

### `kubeletConfiguration` fields now take effect

`spec.kubeletConfiguration` fields on `GCENodeClass` that were previously accepted by the CRD but silently dropped at provisioning time are now applied to the kubelet on every Karpenter-provisioned node and to Karpenter's scheduler bin-packing. The previously honoured fields (`maxPods`) are unchanged.

Newly honoured fields:

- `systemReserved`, `kubeReserved` — reservations passed to the kubelet via `--config` and used by the scheduler to compute allocatable.
- `evictionHard`, `evictionSoft`, `evictionSoftGracePeriod`, `evictionMaxPodGracePeriod` — passed to the kubelet. For the scheduler's overhead, only `evictionHard.memory.available` and `evictionHard.nodefs.available` are modelled (matches `aws/karpenter-provider-aws` and the [Kubernetes node-pressure-eviction docs](https://kubernetes.io/docs/tasks/administer-cluster/reserve-compute-resources/#eviction-thresholds)). `evictionSoft` is a warning threshold and is enforced by the kubelet at runtime but does not reduce scheduler allocatable.
- `imageGCHighThresholdPercent`, `imageGCLowThresholdPercent`, `cpuCFSQuota`, `clusterDNS`, `podsPerCore` — passed to the kubelet. `podsPerCore` additionally caps `node.status.capacity.pods` at `podsPerCore × cpus`.

**Action required:** audit existing `GCENodeClass` objects that set any of these fields. The values will now take effect on the next node provision, and a change to any field triggers Karpenter's standard drift-driven node rotation.

The CRD value schema for `systemReserved`, `kubeReserved`, `evictionHard`, and `evictionSoft` is now validated against the `resource.Quantity` regex (and percentage syntax for the eviction fields). Existing values that already parsed as `resource.Quantity` are unaffected.

---

### GPU node provisioning (`gpuDriverVersion`)

Karpenter now automatically sets the two node labels required by the GKE GPU software stack at boot time:

- `cloud.google.com/gke-accelerator=<type>` — required by the NVIDIA device plugin DaemonSet.
- `cloud.google.com/gke-gpu-driver-version=<value>` — read by the GKE GPU driver installer.

The driver version is controlled by the new `spec.gpuDriverVersion` field on `GCENodeClass` (default: `"default"`, matching GKE's native behaviour).

**Action required if you set `cloud.google.com/gke-gpu-driver-version` via NodePool `spec.template.spec.labels`:** remove the label from the NodePool and set `spec.gpuDriverVersion` on `GCENodeClass` instead — it is now injected at boot time, before the driver installer runs.

```yaml
# Before — NodePool:
spec:
  template:
    spec:
      labels:
        cloud.google.com/gke-gpu-driver-version: default

# After — remove the NodePool label; set in GCENodeClass:
spec:
  gpuDriverVersion: default
```

**Node rotation on upgrade:** `GCENodeClassHashVersion` is bumped to `v4`. On upgrade, Karpenter detects that all existing `GCENodeClass` objects carry a stale hash version and triggers a rolling node replacement for every affected NodePool. This is a one-time, controlled rotation — nodes are replaced gradually, not all at once.

### Image selection redesigned — `alias` deprecated

`imageSelectorTerms` now supports structured `family`, `channel`, and `version` fields. The old `alias` string field is deprecated and will be removed in a future release — **migrate at your own pace, but do not leave it in place indefinitely.**

Replace `alias` with the equivalent structured form:

```yaml
# Before
imageSelectorTerms:
  - alias: ContainerOptimizedOS@latest

# After — follow the cluster's enrolled GKE release channel
imageSelectorTerms:
  - family: ContainerOptimizedOS
    channel: cluster
```

```yaml
# Before
imageSelectorTerms:
  - alias: ContainerOptimizedOS@125.19216.104.126

# After — pin to a specific COS milestone
imageSelectorTerms:
  - family: ContainerOptimizedOS
    version: "125.19216.104.126"
```

```yaml
# Before
imageSelectorTerms:
  - alias: Ubuntu@v20260416

# After — pin to a specific Ubuntu 24.04 date build
imageSelectorTerms:
  - family: Ubuntu2404
    version: "v20260416"
```

See [Image selection](docs/image-selection.md) for the full field reference and [Image management](docs/image-management.md#legacy-image-alias-format) for the complete migration table.

**IAM note:** GKE release-channel image resolution calls the `projects.locations.getServerConfig` API method. Custom IAM roles must include `container.clusters.list`; update your controller role before using the `channel:` term.

---

### Image alias version pinning (`imageSelectorTerms[].alias`)

> **For new configurations, prefer the `family`/`channel`/`version` structured fields over the `alias` field.** See [Image selection](docs/image-selection.md) and [Image management](docs/image-management.md#legacy-image-alias-format) for the migration table.

**If you use `@latest` aliases:** Karpenter now reliably updates `GCENodeClass.status.images` whenever a new GKE node image is published. Combined with Karpenter's Drift mechanism, this means **all nodes using `@latest` will be replaced automatically when GKE releases a new image.** If you want to control when image updates roll out, pin to a specific version using the new structured fields:

```yaml
# ContainerOptimizedOS — milestone.build.build.build format
imageSelectorTerms:
  - family: ContainerOptimizedOS
    version: "125.19216.104.126"

# Ubuntu — vYYYYMMDD format
imageSelectorTerms:
  - family: Ubuntu2404
    version: "v20260416"
```

See [docs/image-management.md](docs/image-management.md) for commands to discover available versions.

**If you use pinned alias versions:** Invalid version formats (e.g. `ContainerOptimizedOS@125`) are now rejected at admission by the CRD webhook. Update any aliases that use partial or incorrectly formatted version strings before upgrading.

**If a pinned version does not exist in GCP:** The `GCENodeClass` `ImagesReady` condition now shows `False` with reason `ImageResolutionFailed` and a descriptive message within one minute, instead of failing silently.

### Bootstrap pool discovery (template pool elimination)

Karpenter no longer creates `karpenter-default`, `karpenter-ubuntu`, `karpenter-cos-arm64`, or `karpenter-ubuntu-arm64` node pools. Instead, it discovers an existing RUNNING cluster pool to read bootstrap metadata. The upgrade itself requires no action.

After confirming provisioning works correctly with the new version, delete the legacy pools at your own pace:

```bash
for pool in karpenter-ubuntu karpenter-cos-arm64 karpenter-ubuntu-arm64 karpenter-default; do
  gcloud container node-pools delete "$pool" \
    --cluster=CLUSTER_NAME \
    --location=CLUSTER_LOCATION \
    --quiet
done
```

The new last-resort fallback pool is named `karpenter-fallback` (not `karpenter-default`), so deleting the four legacy names is safe and unambiguous.

Rolling back to the previous version will re-create the legacy pools automatically.

See [Bootstrap pool selection](docs/bootstrap-pool.md) for configuration options and troubleshooting.

---

### Replace `roles/compute.admin` + `roles/container.admin` with a minimal custom role

**Action required for all existing installations.**

Previous installation instructions granted two broad predefined roles to the controller SA:

- `roles/compute.admin` — full write access to all Compute Engine resources in the project
- `roles/container.admin` — full admin access to all GKE resources in the project

These are far broader than required. Create a minimal custom role instead:

```sh
export PROJECT_ID=<your-project-id>
export GSA_NAME=karpenter-gsa   # the name of your Karpenter controller GCP service account

curl -fsSL https://raw.githubusercontent.com/karpenter-gcp/karpenter-provider-gcp/main/deploy/iam/karpenter-controller-role.yaml \
    -o karpenter-controller-role.yaml
gcloud iam roles create karpenter_controller --project=$PROJECT_ID --file=karpenter-controller-role.yaml 2>/dev/null || \
gcloud iam roles update karpenter_controller --project=$PROJECT_ID --file=karpenter-controller-role.yaml

gcloud projects add-iam-policy-binding $PROJECT_ID \
    --member="serviceAccount:$GSA_NAME@$PROJECT_ID.iam.gserviceaccount.com" \
    --role="projects/$PROJECT_ID/roles/karpenter_controller"
```

Then remove the old broad bindings:

```sh
gcloud projects remove-iam-policy-binding $PROJECT_ID \
    --member="serviceAccount:$GSA_NAME@$PROJECT_ID.iam.gserviceaccount.com" \
    --role="roles/compute.admin"

gcloud projects remove-iam-policy-binding $PROJECT_ID \
    --member="serviceAccount:$GSA_NAME@$PROJECT_ID.iam.gserviceaccount.com" \
    --role="roles/container.admin"
```

**Using Terraform?** The [`deploy/terraform/`](deploy/terraform/) module handles all of the above automatically — it creates the controller SA, the minimal custom role (sourced from `deploy/iam/karpenter-controller-role.yaml`), and the project IAM binding in one apply:

```hcl
module "karpenter_iam" {
  source     = "./deploy/terraform"
  project_id = "<your-project-id>"
}
```

Run `terraform apply` and then remove the old broad bindings with the `gcloud` commands above.

### Scope `iam.serviceAccountUser` to the node SA (not project-wide)

**Action required if you followed the previous installation guide.**

The previous guide granted `roles/iam.serviceAccountUser` at project level (actAs any SA in the project). This should be scoped to only the SA(s) Karpenter attaches to nodes. Add the scoped binding before removing the broad one to avoid a permission gap:

```sh
# Add the SA-scoped binding first to avoid a permission gap.
# Use the Compute Engine default SA or your custom node SA — see install guide Step 1.
export NODE_SA_EMAIL=<your-node-sa>@<your-project-id>.iam.gserviceaccount.com
gcloud iam service-accounts add-iam-policy-binding $NODE_SA_EMAIL \
    --role roles/iam.serviceAccountUser \
    --member "serviceAccount:$GSA_NAME@$PROJECT_ID.iam.gserviceaccount.com" \
    --project $PROJECT_ID

# Remove the broad project-wide binding.
gcloud projects remove-iam-policy-binding $PROJECT_ID \
    --member="serviceAccount:$GSA_NAME@$PROJECT_ID.iam.gserviceaccount.com" \
    --role="roles/iam.serviceAccountUser"
```

If you override the node SA via `GCENodeClass.spec.serviceAccount` or `--node-pool-service-account`, repeat the `add-iam-policy-binding` step for each SA you use.

### Use a dedicated minimal-privilege node service account (recommended)

**No immediate action required.** This section documents the recommended hardening step for new and existing installations. Karpenter continues to work with the Compute Engine default SA if you skip it.

By default, Karpenter attaches the Compute Engine default SA (`<project-number>-compute@developer.gserviceaccount.com`) to provisioned nodes. This SA carries broad `roles/editor`-equivalent permissions. Creating a dedicated node SA with only the permissions GKE nodes actually need reduces blast radius if a node is compromised.

Create and configure the dedicated SA:

```sh
export PROJECT_ID=<your-project-id>
export GSA_NAME=karpenter-gsa          # your Karpenter controller SA name
export NODE_SA_NAME=karpenter-node

gcloud iam service-accounts create $NODE_SA_NAME --project=$PROJECT_ID
export NODE_SA_EMAIL=$NODE_SA_NAME@$PROJECT_ID.iam.gserviceaccount.com

# Minimal GKE node permissions (logging, monitoring, stackdriver metadata).
gcloud projects add-iam-policy-binding $PROJECT_ID \
    --member="serviceAccount:$NODE_SA_EMAIL" \
    --role="roles/container.nodeServiceAccount"

# If nodes pull images from Artifact Registry:
# gcloud projects add-iam-policy-binding $PROJECT_ID \
#     --member="serviceAccount:$NODE_SA_EMAIL" \
#     --role="roles/artifactregistry.reader"

# Grant iam.serviceAccountUser on the new SA so the controller can attach it to VMs.
# (If you already have iam.serviceAccountUser scoped to the Compute Engine default SA
# from the section above, keep that binding until you confirm the new SA works.)
gcloud iam service-accounts add-iam-policy-binding $NODE_SA_EMAIL \
    --role roles/iam.serviceAccountUser \
    --member "serviceAccount:$GSA_NAME@$PROJECT_ID.iam.gserviceaccount.com" \
    --project $PROJECT_ID
```

Tell Karpenter to use the new SA. Choose one of:

- **Cluster-wide default** — set via Helm or the `--default-nodepool-service-account` flag:

  ```sh
  helm upgrade karpenter ... \
    --set "controller.settings.defaultNodepoolServiceAccount=$NODE_SA_EMAIL"
  ```

- **Per-NodeClass** — set `spec.serviceAccount` on each `GCENodeClass`:

  ```yaml
  spec:
    serviceAccount: karpenter-node@<project-id>.iam.gserviceaccount.com
  ```

Once nodes are rolling with the new SA, optionally revoke `iam.serviceAccountUser` from the Compute Engine default SA to close the broad binding:

```sh
gcloud iam service-accounts remove-iam-policy-binding \
    $(gcloud projects describe $PROJECT_ID --format='value(projectNumber)')-compute@developer.gserviceaccount.com \
    --role roles/iam.serviceAccountUser \
    --member "serviceAccount:$GSA_NAME@$PROJECT_ID.iam.gserviceaccount.com" \
    --project $PROJECT_ID
```

### Node service account

The service account resolution order is now:

1. `spec.serviceAccount` in GCENodeClass
2. `--default-nodepool-service-account` operator flag / `DEFAULT_NODEPOOL_SERVICE_ACCOUNT` env var
3. No explicit SA — GCE uses the project's Compute Engine default service account (`<project-number>-compute@developer.gserviceaccount.com`), the same default GKE applies when no SA is specified at node pool creation

The fallback to the template's service account list has been removed. If your NodeClass and operator flag are both unset, provisioned nodes will use the Compute Engine default SA. This matches GKE's own default, but GKE recommends using a dedicated SA with minimal permissions ([`roles/container.nodeServiceAccount`](https://cloud.google.com/kubernetes-engine/docs/how-to/hardening-your-cluster#use_least_privilege_sa)) for production clusters. Set `DEFAULT_NODEPOOL_SERVICE_ACCOUNT` or `spec.serviceAccount` accordingly.

---

## v0.3.0

### CRDs moved to a separate Helm chart (`karpenter-crd`)

CRDs are now managed via a dedicated `karpenter-crd` Helm chart. Users upgrading from v0.2.x must install this chart and, if CRDs were previously installed by the single `karpenter` chart, adopt them into the new release first.

See [Upgrading](docs/getting-started/upgrading.md) for the full procedure.

---

### Network config and tags

#### Network interfaces

Karpenter now builds the primary network interface from the cluster API (`cluster.NetworkConfig`) instead of copying it from a GKE node pool template. The network, subnetwork, and pod CIDR range are read directly from the cluster.

The `networkConfig` API has been redesigned to mirror the `network_config` block in Terraform's `google_container_node_pool` resource, making it immediately familiar to operators who configure GKE node pools with Terraform:

- `networkConfig.enablePrivateNodes` — whether provisioned nodes have internal IPs only (mirrors `network_config.enable_private_nodes`)
- `networkConfig.subnetwork` — primary subnetwork override (mirrors `network_config.subnetwork`)
- `networkConfig.additionalNetworkInterfaces` — secondary interfaces, each requiring a `subnetwork` and optionally a `network` (mirrors `network_config.additional_node_network_configs`)

**Action required if you used `networkConfig.networkInterfaces` (this field existed only in unreleased `main` builds — no released version ever shipped it):**

```yaml
# Before
networkConfig:
  networkInterfaces:
    - enableExternalIPAccess: false
      subnetwork: regions/us-central1/subnetworks/my-subnet

# After
networkConfig:
  enablePrivateNodes: true
  subnetwork: regions/us-central1/subnetworks/my-subnet
```

For secondary interfaces (previously `networkInterfaces[1+]`):

```yaml
# Before
networkConfig:
  networkInterfaces:
    - {}
    - subnetwork: regions/us-central1/subnetworks/secondary

# After
networkConfig:
  additionalNetworkInterfaces:
    - subnetwork: regions/us-central1/subnetworks/secondary
```

**Action required if you used `networkConfig.networkInterface` (the intermediate wrapper form — also only in unreleased `main` builds):**

```yaml
# Before
networkConfig:
  networkInterface:
    enableExternalIPAccess: false
    subnetwork: regions/us-central1/subnetworks/my-subnet

# After
networkConfig:
  enablePrivateNodes: true
  subnetwork: regions/us-central1/subnetworks/my-subnet
```

**Cluster-level private nodes** (`EnablePrivateNodes: true`) are now detected automatically — no NodeClass override is needed.

#### New IAM permission: `container.clusters.get`

Karpenter now reads the cluster API at provisioning time (`container.projects.locations.clusters.get`) to derive network configuration. This requires the `container.clusters.get` IAM permission on the Karpenter service account.

**Action required if you use a custom minimal IAM role** (not `roles/container.admin`): add `container.clusters.get` to the role. No action is needed if you use the predefined `roles/container.admin` role, which already includes this permission.

#### Network tags

Previously, Karpenter merged all tags from the bootstrap node pool template with `spec.networkTags` in NodeClass. Now only two sources are used:

- The cluster-wide GKE tag `gke-<cluster-name>-node` (always present)
- `spec.networkTags` from NodeClass

**Action required:** If your GKE node pool template carried additional tags used in firewall rules (e.g. pool-specific tags), add them explicitly to `spec.networkTags` in the relevant NodeClass.

---

### GC controller and cluster identity labels

#### Background

This release introduces a garbage-collection controller that automatically deletes GCE VM instances with no corresponding NodeClaim (orphaned instances that accumulate after missed deletes, controller restarts, or direct NodeClaim deletions).

Karpenter identifies instances that belong to this cluster using two GCE labels:

- `goog-k8s-cluster-name` — already present on all Karpenter-managed instances; used as a server-side filter in GCE API calls.
- `goog-k8s-cluster-location` — new in this release; stamped on every instance at creation time and checked in-process to distinguish clusters that share the same name in different GCP locations.

Instances with `goog-k8s-cluster-location` present are eligible for automatic GC. Instances without it — created by an older Karpenter version — remain in the instance cache (so Karpenter retains control of them) but are **never** touched by the GC controller. This means upgrading is safe: no nodes are deleted on upgrade, and existing nodes stay fully managed until they are naturally replaced by a newer Karpenter version that stamps the label.

The upgrade itself requires no action. The steps below are **optional** and only relevant if you want to clean up orphaned instances that may have accumulated before this release (see #242). Future orphaned instances on new-style nodes are handled automatically.

#### Step 1 (optional) — rotate live nodes

Trigger a rolling replacement of your NodePools so that every replacement instance is stamped with `goog-k8s-cluster-location`. After this step, any remaining instance that still lacks the label is confirmed to have no live workload and is safe to treat as an orphan.

```bash
kubectl annotate nodepool <NODEPOOL_NAME> "karpenter.k8s.gcp/force-rollout=$(date +%s)" --overwrite
```

Repeat for each NodePool. Wait for all nodes to finish replacing before proceeding.

#### Step 2 (optional) — find and delete orphaned instances

List all instances with `goog-k8s-cluster-name` but without `goog-k8s-cluster-location`:

```bash
gcloud compute instances list \
  --project=PROJECT_ID \
  --filter="labels.goog-k8s-cluster-name=CLUSTER_NAME AND -labels.goog-k8s-cluster-location:*" \
  --format="table(name,zone,status,creationTimestamp)"
```

If step 1 completed successfully, every instance in this list is an orphan. Delete them:

```bash
gcloud compute instances list \
  --project=PROJECT_ID \
  --filter="labels.goog-k8s-cluster-name=CLUSTER_NAME AND -labels.goog-k8s-cluster-location:*" \
  --format="value(name,zone)" | \
while IFS=$'\t' read -r name zone; do
  gcloud compute instances delete "$name" --zone="$zone" --project=PROJECT_ID --quiet
done
```

---

## v0.2.0

### Breaking Changes

- `karpenter.k8s.gcp/instance-family` requirements now match the **machine type prefix** (the part before the first `-`), not the full family+shape.
  - **Before** (worked): `["n4-standard", "n2-standard"]`
  - **Now** (required): `["n4", "n2"]`
  - `e2` is unchanged (e.g. `e2-medium` still has family `e2`).

If you upgrade to v0.2.0 and Karpenter suddenly stops finding instance types, check any existing NodePools that constrain `karpenter.k8s.gcp/instance-family` and update values accordingly.

### Upgrade guide

Update any NodePool `requirements` that use `karpenter.k8s.gcp/instance-family` to use the prefix (e.g. `n4`, `n2`), not the combined family+shape (e.g. `n4-standard`, `n2-standard`).

Before:

```yaml
requirements:
  - key: "karpenter.k8s.gcp/instance-family"
    operator: In
    values: ["n4-standard", "n2-standard", "e2"]
```

After:

```yaml
requirements:
  - key: "karpenter.k8s.gcp/instance-family"
    operator: In
    values: ["n4", "n2", "e2"]
```
