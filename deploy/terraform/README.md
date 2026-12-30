# GKE infrastructure for Karpenter

Use this directory as a Terraform root or module. It creates a VPC, subnet, GKE cluster, controller/node identities and a persistent system node pool. Install Karpenter separately using the controller identity output; the system pool provides capacity for Karpenter and essential cluster workloads.

Controller permissions come from `../iam/karpenter-controller-role.yaml`. The system pool uses the node service account and Workload Identity metadata. Permissions for an existing node service account remain caller-managed.

## System pool

| Input                 | Default         | Meaning                                |
|-----------------------|-----------------|----------------------------------------|
| `system_machine_type` | `n2-standard-2` | Machine type                           |
| `system_node_count`   | `1`             | Nodes per zone, not the regional total |
| `system_disk_size_gb` | `30`            | Boot disk size per node                |
| `system_node_pool_name` | `${common_name}-system` | Pool name                     |
| `system_node_locations` | Cluster defaults | Pool zones; pin one for one total node |
| `system_pod_range` | GKE's choice | Secondary range for the pool's pods |

The pool is not managed by Karpenter. Regional clusters multiply the node count by the pool's zones. Set `system_node_locations` independently of the cluster's `node_locations` to avoid multiplying persistent capacity.

GKE assigns the pool a pod range when the pool is created. If the cluster carries additional pod ranges, set `system_pod_range` to the cluster's own pod range so the pool cannot take one that other workloads are meant to use; changing it later replaces the pool, and an already-pinned additional range cannot be resized or removed until the pool moves off it.

`cluster_location` accepts a zone or region. `node_locations` selects default worker zones; omitted values retain GKE defaults. `controller_role_id` overrides the custom-role ID, which otherwise defaults to `${common_name}` with hyphens replaced by underscores, suffixed with `_controller`.

Cluster deletion protection is configurable; the system pool has no hard-coded destruction guard.

## Cluster version and node creation

`min_master_version` sets a minimum control plane version, such as `1.37` or `1.37.1-gke.1552000`. It is a floor, not a pin: GKE keeps auto-upgrading within `release_channel`. Creating or updating the cluster fails if the channel does not offer that version. Leave it unset to let the channel choose. Raising it on an existing cluster upgrades the control plane on the next apply.

`node_creation_mode` selects how GKE creates `Node` objects: `VIA_KUBELET` (the kubelet registers the node) or `VIA_CONTROL_PLANE` (GKE creates the `Node`). It requires GKE `1.35.3-gke.1189000` or later and affects only nodes created after the change. Leave it unset to keep the GKE default. Karpenter supports both modes; see [Node creation](../../docs/node-creation.md).

The module requires the `hashicorp/google` provider `7.46.2`.

## Observability

`cloud_observability_enabled` (default `false`) controls GKE-managed Cloud Logging and Cloud Monitoring components and managed Prometheus. When disabled the cluster reports no logs or metrics and the managed Prometheus operator is not deployed; enable it, or run your own stack, when the deployment needs cluster telemetry. GKE addons keep their platform defaults.

## Vertical Pod autoscaling

`vpa_enabled` controls GKE vertical Pod autoscaling, which installs the `VerticalPodAutoscaler` CRD and the VPA recommender, updater and admission controller. Karpenter's `predictionEnabled` feature gate sizes nodes with VPA recommendations and needs the CRD, so set `true` when you use it. Unset (the default) leaves the setting to GKE, so a VPA enabled outside this module stays enabled; `false` disables it. Changing the value updates the cluster in place.

## Datapath

`datapath_provider` selects the cluster datapath and defaults to `ADVANCED_DATAPATH`: GKE Dataplane V2 routes Services with Cilium/eBPF instead of kube-proxy and always enforces NetworkPolicy. Set `LEGACY_DATAPATH` to keep the iptables datapath. GKE can only choose the datapath when it creates a cluster, so an existing cluster is replaced when this value changes — review the plan before applying to an installation that already exists.

## Resource Manager tags

The controller role grants instance-side tag-binding permission. To use `spec.resourceManagerTags`, separately grant access to the chosen tag keys or values. This module creates no tags or tag-user grants; test fixtures belong to the [e2e root](../terraform-e2e/README.md).

## Offline validation

```sh
terraform fmt -check
terraform init -backend=false -input=false
terraform validate
```

Review a plan and obtain approval before applying infrastructure changes.
