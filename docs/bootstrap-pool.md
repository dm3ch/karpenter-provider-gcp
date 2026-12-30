# Bootstrap Pool Selection

Karpenter requires a GKE node pool to read bootstrap metadata (instance templates and kubelet settings). Rather than creating dedicated template pools, Karpenter discovers and reuses an existing cluster pool automatically.

## How it works

On startup and every 12 minutes, Karpenter runs pool discovery:

1. **Pinned pool** (if `DEFAULT_NODEPOOL_TEMPLATE_NAME` is set): Use that pool exclusively. Return an error if it does not exist or is not RUNNING.
2. **default-pool**: If the cluster's `default-pool` exists and is RUNNING or RUNNING_WITH_ERROR, use it.
3. **Alphabetical fallback**: Sort all remaining RUNNING or RUNNING_WITH_ERROR pools by name and use the first one.
4. **No eligible pool**: If no pool passes the above checks, Karpenter creates a minimal `karpenter-fallback` pool and polls every 15 seconds until it becomes RUNNING.

A pool is eligible when its status is `RUNNING` or `RUNNING_WITH_ERROR`. Pools in `PROVISIONING`, `STOPPING`, `ERROR`, or `RECONCILING` states are skipped.

Each `GCENodeClass` reports this dependency through its status conditions:

- `NodePoolTemplateReady=True` means discovery has an eligible source pool. Transient GKE API errors (server errors, rate limits, network errors) leave the condition unchanged while an earlier pool is selected.
- `NodePoolTemplateReady=False` means discovery has no usable pool: the pinned pool is missing or not `RUNNING` or `RUNNING_WITH_ERROR`, no pool is eligible, a non-transient API error occurred, or the API failed before any pool was selected. The message holds the error, including a failed fallback pool creation, cut to 256 characters.
- Until the first discovery after the controller starts, NodeClass status is not updated. A later discovery failure shows on the NodeClass at its next status refresh, within 5 minutes; while the condition is not `True`, each NodeClass rechecks every 15 seconds.
- `Ready` aggregates `NodePoolTemplateReady` and `ImagesReady`. Karpenter launches new nodes from the NodeClass only while `Ready` is `True`; a NodeClaim whose VM already exists is still adopted.

## Pinning a specific pool

Set the `DEFAULT_NODEPOOL_TEMPLATE_NAME` environment variable or Helm value to lock Karpenter to a specific pool:

```yaml
controller:
  settings:
    defaultNodePoolTemplateName: "my-system-pool"
```

When set, Karpenter uses only that pool and returns an error if it is not RUNNING. This is useful when:

- Your cluster has multiple pools and you want deterministic bootstrap metadata.
- Org policies require a pre-approved pool configuration.
- You want to avoid the alphabetical fallback behaviour.

## The fallback pool

When no RUNNING pool exists, Karpenter creates a zero-node pool named `karpenter-fallback`. This pool is hardened against common GCP org policy constraints:

| Constraint                                             | Fallback pool setting                                    |
|--------------------------------------------------------|----------------------------------------------------------|
| `compute.requireShieldedVm`                            | Shielded VM enabled (Secure Boot + Integrity Monitoring) |
| `container.managed.enablePrivateNodes`                 | Mirrors cluster's private-node setting                   |
| `container.managed.disableInsecureKubeletReadOnlyPort` | Insecure read-only port disabled                         |
| `container.managed.enableWorkloadIdentityFederation`   | GKE_METADATA mode when Workload Identity is active       |
| `compute.managed.blockProjectSshKeys`                  | block-project-ssh-keys metadata set                      |

The `gcp.restrictNonCmekServices` constraint cannot be auto-satisfied because it requires a customer-managed KMS key. On clusters with this policy, pre-create a RUNNING pool that meets your org's requirements and set `DEFAULT_NODEPOOL_TEMPLATE_NAME`.

## Core bootstrap release and architecture

The selected pool supplies credentials, cluster context, inherited kubelet configuration and runtime policy. It does **not** choose the core Kubernetes release. Each resolved image carries `status.images[].kubernetesVersion`; new nodes use that release's server archive/hash, manifests archive/hash, kubelet version override and verified configure script/entrypoint. The binary archive always matches the target machine architecture, including when source and target architectures are the same.

COS uses the selected official image's GKE release. Ubuntu and opaque custom image IDs use an exact API-server version snapshot captured with image resolution. OS/date/image pins remain unchanged; see [Bootstrap release](image-selection.md#bootstrap-release).

The provider retains `RENDERED_INSTALLABLES` and other source runtime policy unchanged under the compatibility assumption that they remain usable during ordinary maintenance-window version skew. The exceptions are two arguments of the `gke-node-internal-config` installable that GKE renders for the machine type of a pool: `MEMORY_RESERVED_MB` is set to the kubelet `kubeReserved.memory` of the node being launched, in MiB, and `MACHINE_TYPE` to its machine type. When GCENodeClass `spec.linuxNodeConfig.sysctls` is set, its parameters are also merged into the `NODE_CONFIG_SYSCTL` argument of that installable. The `crictl` group is the third exception, see [crictl installable](#crictl-installable). This is not complete component synchronization. No target-version template pools are created by this fix, and explicit source-pool preference is unchanged.

### crictl installable

GKE node pools on node version 1.37.3 or later render a `crictl` group into `RENDERED_INSTALLABLES`. The node installs it from the boot image only if the image preloaded the identical file, and otherwise downloads it from the public `cri-tools` bucket and checks its sha512. The group names the architecture and build of the source pool, and GKE can render a build before it publishes it, so copying it unchanged can make a node fail to bootstrap: an arm64 node on an amd64 source pool, a node whose image is older than the source pool, or a build that is not published yet.

For each `crictl` installable of the source template, the controller reads the sha512 sidecar that GKE publishes for the same build and the architecture of the node being launched, and sets the installable's name, architecture, `remoteURL` and `digest` from it. An installable that already matches is left as it is, and so are all other groups.

- **The build is not published, or the installable does not have the layout GKE renders today:** the controller drops the group and the `CRICTL_VERSION` and `CRICTL_TAR_HASH` entries. The release `configure.sh` then installs the `crictl` build it ships for the node's architecture, which needs the same access to `storage.googleapis.com/gke-release` that the node bootstrap already uses. The controller logs the reason.
- **The lookup fails for another reason:** the launch fails and is retried. The controller does not guess whether the build is published.

Installables of other groups that are built for another architecture are kept and reported in the controller log.

## Resolving the bootstrap pool's instance template

Once a pool is selected, Karpenter has to find the instance template that pool is *currently* running. GKE builds a new template for a node pool on every upgrade and on credential rotation, and leaves the superseded templates in place; they all keep the same `goog-k8s-node-pool-name` label and `cluster-name` metadata, so the label alone cannot identify the live one.

Karpenter therefore asks GKE:

1. Read the selected node pool and its managed instance groups (`instanceGroupUrls`).
2. Read each instance group manager and take the instance template it is running now. A manager part-way through an update names more than one template through its `versions` field, which overrides the top-level `instanceTemplate`; all of them are considered.
3. Fetch each template named, from the regional or global collection depending on its URL. Where more than one is named — across zones, or across versions mid-upgrade — the most recently created template wins.

The chain has to resolve completely. If any part of it cannot be read — the controller's IAM role is missing `compute.instanceGroupManagers.get`, an instance group is unreachable, or one of the templates it names cannot be fetched — Karpenter does not rank whatever it did read, because the piece it could not see may well be the newer template. It logs the reason and falls back to scanning regional instance templates for the pool's label, taking the most recently created match.

Karpenter reuses the resolved template for 30 seconds for every launch from the same source pool. After a template rotation, nodes launched in that window can still get the previous template, and launches after it get the new one. The controller logs `source instance template selected` whenever the resolved template changes.

## Metadata sources

Karpenter reads kubelet bootstrap metadata from that instance template. Other instance settings are derived from GCENodeClass, cluster config, or Karpenter/provider defaults.

| Metadata                               | Source                                                                                                                                                                                           |
|----------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Kubelet configuration (max-pods, etc.) | Bootstrap pool template, then patched by GCENodeClass settings. Shutdown grace periods use provider defaults instead (see [Graceful node shutdown](examples/advanced.md#graceful-node-shutdown)) |
| Subnetwork                             | GCENodeClass `spec.networkConfig.subnetwork`; defaults to cluster subnetwork from GKE cluster config                                                                                             |
| Private-node setting                   | GCENodeClass `spec.networkConfig.enablePrivateNodes`; defaults to cluster private-node setting from GKE cluster config                                                                           |
| Service account                        | GCENodeClass `spec.serviceAccount`, `DEFAULT_NODEPOOL_SERVICE_ACCOUNT`, or Compute Engine default service account                                                                                |
| Service account scopes                 | Karpenter sets `cloud-platform`                                                                                                                                                                  |
| Node labels                            | Rebuilt from Karpenter/provider target state, plus allowlisted GKE bootstrap labels carried over from the source pool template (see below)                                                       |
| Node taints                            | Rebuilt from Karpenter/provider target state                                                                                                                                                     |
| Image streaming cache size             | Recomputed for each node's machine type when the bootstrap pool uses image streaming, matching what GKE sets for that machine type                                                               |
| Swap and zswap                         | Boot-disk swap from GCENodeClass `spec.linuxNodeConfig.swapConfig`; swap and zswap settings are never inherited from the bootstrap pool (see [Swap](examples/advanced.md#swap))                  |
| Kernel parameters (sysctls)            | Bootstrap pool sysctls, with GCENodeClass `spec.linuxNodeConfig.sysctls` replacing any parameter set in both (see [Kernel parameters](examples/advanced.md#kernel-parameters-sysctls))           |

Labels and taints configured on the bootstrap pool (such as `workload=karpenter` or `dedicated=karpenter:NoSchedule`) are intentionally discarded. Karpenter-provisioned nodes receive only labels and taints that Karpenter explicitly controls, plus the GKE bootstrap labels described below.

### Inherited GKE bootstrap labels

GKE gates system DaemonSets and node capabilities on labels written into bootstrap metadata. As an exception to the discard rule above, Karpenter carries an explicit allowlist of these labels over from the source pool's template. Karpenter-owned labels still take precedence. The preserved keys are:

- `projectcalico.org/ds-ready`
- `node.kubernetes.io/kube-proxy-ds-ready`
- `iam.gke.io/gke-metadata-server-enabled`
- `node.kubernetes.io/masq-agent-ds-ready`
- `cloud.google.com/gke-netd-ready`
- `addon.gke.io/node-local-dns-ds-ready`
- `cloud.google.com/gke-gcfs`
- `cloud.google.com/gke-image-streaming`

The GCFS and image-streaming labels are preserved only when present on the source template. Their corresponding containerd and node bootstrap configuration must also come from a GCFS-enabled bootstrap pool; labels alone do not enable image streaming.

## Upgrading from template pools

Previous Karpenter versions created up to four template pools (`karpenter-default`, `karpenter-ubuntu`, `karpenter-cos-arm64`, `karpenter-ubuntu-arm64`) at startup. These are no longer needed.

After upgrading to a version with bootstrap pool discovery:

1. Confirm provisioning works correctly with the new version.
2. Delete the legacy pools at your own pace:

```bash
for pool in karpenter-ubuntu karpenter-cos-arm64 karpenter-ubuntu-arm64 karpenter-default; do
  gcloud container node-pools delete "$pool" \
    --cluster=CLUSTER_NAME \
    --location=CLUSTER_LOCATION \
    --quiet
done
```

The new fallback pool is named `karpenter-fallback`, so the above command is safe and unambiguous.

Rolling back to the previous version will re-create the legacy pools automatically.

## Troubleshooting

**Karpenter cannot find a bootstrap pool**

Check the `NodePoolTemplateReady` condition with `kubectl describe gcenodeclass`, then the controller logs for more context:

```sh
kubectl logs -n karpenter-system -l app.kubernetes.io/name=karpenter | grep "bootstrap"
```

Common causes:

- All pools are in a non-RUNNING state (provisioning, upgrading, or stopped).
- `DEFAULT_NODEPOOL_TEMPLATE_NAME` is set to a pool that does not exist or is not RUNNING.
- The cluster has no node pools at all (unlikely in practice).

**Fallback pool creation fails**

If fallback creation fails due to org policy violations, the error message identifies the blocking constraint. Create a compliant pool manually and set `DEFAULT_NODEPOOL_TEMPLATE_NAME` to that pool's name.

**Nodes fail to join after a cluster CA or credential rotation**

Rotating the control plane's CA rotates the cluster CA cert embedded in each node pool's instance template. Karpenter can take up to 30 seconds to pick up the new template, so nodes launched in that time can carry the old CA. Confirm Karpenter is using the template the pool actually runs:

```sh
kubectl logs -n karpenter-system -l app.kubernetes.io/name=karpenter | grep "source instance template selected"

# ground truth: the template the pool's instance groups are running
gcloud container node-pools describe POOL --cluster CLUSTER --location LOCATION \
  --format='value(instanceGroupUrls)'
gcloud compute instance-groups managed describe MIG --zone ZONE \
  --format='value(instanceTemplate)'
```

If the logs show a fallback to the label scan, grant the controller `compute.instanceGroupManagers.get` (see [`deploy/iam/karpenter-controller-role.yaml`](../deploy/iam/karpenter-controller-role.yaml)).

**Nodes fail to join the cluster after switching bootstrap pools**

If the new source pool has materially different kubelet bootstrap metadata, existing Karpenter nodes may have stale configuration. Trigger a rolling replacement:

```bash
kubectl annotate nodepool NODEPOOL_NAME "karpenter.k8s.gcp/force-rollout=$(date +%s)" --overwrite
```
