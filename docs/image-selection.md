# Image Selection

Karpenter selects node images using the `imageSelectorTerms` field in GCENodeClass. You can specify images using OS family and GKE release channel, pin to a specific version, or reference a raw image ID.

## Quick start

Follow your cluster's enrolled GKE release channel:

```yaml
apiVersion: karpenter.k8s.gcp/v1alpha1
kind: GCENodeClass
metadata:
  name: default
spec:
  imageSelectorTerms:
    - family: ContainerOptimizedOS
      channel: cluster
```

## Selection modes

Each term in `imageSelectorTerms` must use exactly one of three selection modes:

| Mode              | Fields               | Behavior                                                                                                               |
|-------------------|----------------------|------------------------------------------------------------------------------------------------------------------------|
| Channel reference | `family` + `channel` | Resolves to the channel's GKE build, never newer than the bootstrap pool. Nodes drift when the resolved build changes. |
| Version pin       | `family` + `version` | Fixed image. Nodes never drift from image changes.                                                                     |
| Raw image ID      | `id`                 | Explicit GCE image URL. Nodes never drift from image changes.                                                          |

Images must be `READY` before use. Family discovery excludes `DEPRECATED`, `OBSOLETE`, and `DELETED` images; raw `id` selectors check status but not deprecation.

### Kubernetes version

Karpenter resolves images against the Kubernetes version of the [bootstrap source pool](bootstrap-pool.md), not the control plane's. It reads `KUBELET_VERSION` from the instance template the pool runs. Where this page says the cluster's Kubernetes version, it means this version.

New nodes inherit kubelet configuration, feature gates and `RENDERED_INSTALLABLES` from that template, and these are written for the pool's release. A newer kubelet can refuse them: for example, GKE sets `ExecProbeTimeout=false` on 1.34 pools, and a 1.35 kubelet does not start with it. So new nodes stay on the pool's release, and they follow the control plane with the same lag as the pool. GKE node pools are never newer than the control plane.

- **When the pool is upgraded**, the resolved image changes. Karpenter marks existing nodes as drifted and replaces them according to your disruption budgets.
- **If the template has no `KUBELET_VERSION`**, Karpenter uses the control plane's version.
- **If the template cannot be read**, for example before the pool is discovered at startup, image resolution fails with `ImageLookupFailed` and retries. Karpenter does not use the control plane's version instead, because a change between the two versions would change the image and drift nodes.

An official COS image still installs the release encoded in its name; see [Bootstrap release](#bootstrap-release).

### Channel reference (live)

Track a GKE release channel for Container-Optimized OS:

```yaml
imageSelectorTerms:
  - family: ContainerOptimizedOS
    channel: stable
```

Karpenter resolves the channel to a build that isn't newer than the [bootstrap pool's version](#kubernetes-version):

- If the channel's default build is for the pool's minor version and isn't newer than the pool, Karpenter uses it.
- Otherwise, Karpenter uses the newest build the channel lists for the pool's minor version that isn't newer than the pool.
- If the channel lists no such build, Karpenter uses the pool's own GKE version.

Karpenter compares builds by Kubernetes patch version, then by GKE build number (`-gke.N`).

When the resolved build changes, Karpenter marks existing nodes as drifted and replaces them according to your disruption budgets. The resolved build changes when GKE promotes a new build for the channel or upgrades the bootstrap pool. A promoted build that is newer than your bootstrap pool reaches nodes only after the pool is upgraded to it.

Available channels:

| Channel    | Description                                         |
|------------|-----------------------------------------------------|
| `rapid`    | Newest builds, least validation                     |
| `regular`  | Balance of new features and stability               |
| `stable`   | Most validated, recommended for production          |
| `extended` | Extended support for older Kubernetes versions      |
| `cluster`  | Follows whatever channel the cluster is enrolled in |

Use `channel: cluster` as the default for most deployments. It automatically tracks the cluster's enrolled channel without hardcoding a specific one.

Channel resolution never substitutes another GKE build. If the promoted build has no usable amd64 base image yet, resolution retries with `ImagesReady=False` / `ImageUnavailable`.

Channel selection is only supported for Container-Optimized OS. Ubuntu images do not have per-channel differentiation in GKE.

### Version pin (static)

Pin to a specific image version when you need deterministic builds:

```yaml
# Container-Optimized OS pinned to a specific COS milestone
imageSelectorTerms:
  - family: ContainerOptimizedOS
    version: "125.19216.104.126"

# Ubuntu 24.04 pinned to a specific date build
imageSelectorTerms:
  - family: Ubuntu
    osVersion: "24.04"
    version: "v20260416"
```

Use `version: latest` to select the newest image for the cluster's Kubernetes version without channel awareness:

```yaml
imageSelectorTerms:
  - family: Ubuntu
    osVersion: "24.04"
    version: latest
```

### Raw image ID

Reference a specific GCE image by its full resource URL:

```yaml
imageSelectorTerms:
  - id: projects/gke-node-images/global/images/gke-1351-gke1396004-cos-125-19216-104-126-c-pre
```

## Bootstrap release

Resolved `status.images[]` rows include `kubernetesVersion`, the core GKE release to install with that image. The controller keeps image and release together through caching and launch; it does not reread a new version after selecting an older cached image.

- **Official COS images:** use the selected image's GKE release, not necessarily the bootstrap pool's exact patch/build. This preserves channel, milestone and explicit image pins. Modern official names with a two-digit Kubernetes minor are decoded, including multi-digit patches; ambiguous historical formats are not guessed.
- **Ubuntu:** use one exact snapshot of the [bootstrap pool's version](#kubernetes-version) for both minor-scoped image discovery and bootstrap. An Ubuntu date pin fixes the OS image, not the kubelet release. Image discovery uses the Ubuntu image project that serves that minor (see [OS families](#os-families)).
- **Opaque custom image IDs:** keep the pinned image/architecture and use an exact snapshot of the bootstrap pool's version. A custom-project image is not treated as official COS merely because its name resembles one. Custom images must be compatible with the chosen bootstrap release.

Core server/manifests URLs and hashes, `KUBELET_VERSION`, `configure-sh` and `user-data` come from the selected release's public GKE distribution, not the source pool. Legacy SALT fields and the competing source startup script are not inherited. Other source runtime policy, including `RENDERED_INSTALLABLES`, remains unchanged under the accepted compatibility assumption, except for the `MEMORY_RESERVED_MB` and `MACHINE_TYPE` installable arguments, which are set for the machine being launched, and the `NODE_CONFIG_SYSCTL` argument, which is merged with the GCENodeClass `spec.linuxNodeConfig.sysctls`; see [Bootstrap pool selection](bootstrap-pool.md#core-bootstrap-release-and-architecture).

The controller needs HTTPS access to `https://storage.googleapis.com/gke-release/kubernetes/release/` for small scripts and checksum sidecars. It caches complete verified bundles with a bounded cache. Nodes use matching preloads or fetch the corresponding archives; an artifact lookup/integrity failure stops a new launch rather than falling back to source artifacts or marking capacity unavailable. No new mirror/alternate-universe endpoint setting is introduced.

Upgrade CRDs before the controller, then allow normal image-status refresh. Old CRDs can prune the new field; a new launch with an incomplete row waits for reconciliation. Existing VMs remain adoptable without a current artifact lookup. A release-only change with the same image does not introduce drift or replace running nodes.

## Ubuntu per-patch images

For GKE 1.36 and later, Karpenter prefers the per-patch image GKE publishes for your cluster's exact GKE version (`gke-<version>-gke<build>-ubuntu-<release>-…-c-pre` in `gke-ubuntu-node-images`). It is the image GKE boots its own Ubuntu node pools with: the plain base image with that release's node components preloaded. It is resolved per architecture and shown in `status.images` like any other image.

**Faster startup.** Measured on a 1.36 cluster (`n2-standard-2`, same base build, provider-default boot disk), a node was Ready about 80 seconds after its VM was created with the per-patch image, against about 204 seconds with the plain image: roughly 2.5 times faster, and a pending pod was Running after about 136 seconds instead of 250. The plain image downloads the components at boot; the per-patch image has them preloaded. Samples are small (three to five runs per setup, one cluster).

- **When it is used:** only when GKE published a per-patch image for the bootstrap pool's exact version and the selected release. Otherwise, including older GKE versions or a patch released moments ago, the plain image is used and nothing else changes. A lookup that fails (API error) fails image resolution like any other image lookup, so `ImagesReady` turns false and the node class retries, rather than quietly switching nodes to another image.
- **Base build:** it is the build GKE published for your bootstrap pool's version, so it follows GKE's patch cadence and can be older than the newest plain build. If several base builds exist for one GKE version, the newest is used. Set `version: vYYYYMMDD` to choose a base build; a pin uses the per-patch image of that date when GKE published one, otherwise the plain image of that date.
- **Replacement:** nodes are replaced when the OS build (release, architecture, base date) changes, not when the packaging changes: a node on a plain image is not replaced by the per-patch image of the same base build.
- **Boot disk size:** the per-patch image is 12 GiB (the plain image 10 GiB), and GCE rejects a smaller boot disk, so an explicit Ubuntu boot disk (`disks[].boot: true`) of 10 or 11 GiB fails to launch on GKE 1.36+, with the NodeClaim reason and Warning event `BootDiskTooSmall` ([troubleshooting](troubleshooting.md#nodeclaim-launch-fails-with-bootdisktoosmall)); set `sizeGiB` to 12 or more. The plain image downloads the same components at boot, so such a small disk is not practical with either image. COS per-patch images are already larger (15 GiB).
- **Catalog quota:** the lookup is one cached scan of the image list without server-side filters, newest first, until it is past the images published for your version (a version with no per-patch image reads the whole list, about 20 pages, once per 10 minutes). Hits are cached for an hour; a cached image is rechecked on every resolution and the scan is repeated if it was deleted or deprecated. There is no page limit, because the image of a master patch a few weeks old sits thousands of images deep, and a limit would silently switch such clusters to the plain image.
- **Boot disk matters too:** with no `disks[].category`, the provider boots on `pd-standard`, which made nodes start about 20 seconds slower in the same measurement; setting `category: pd-balanced` (GKE's usual default) brought Karpenter within about 6 seconds of a GKE-managed Ubuntu pool.

## Container-Optimized OS variants

Karpenter supports independently published amd64 CPU (`-c-pre`), arm64 CPU (`-cos-arm64-...-c-pre`), and amd64 NVIDIA (`-c-nvda`) images. Specialized builds such as kmod, gVisor, `-test`, and cgroup v1 are excluded.

With `version: latest` (including the legacy alias), Karpenter selects the newest existing, `READY`, non-deprecated image **per variant** for the cluster's Kubernetes patch version. Unusable newer candidates are skipped until an eligible image is found; there is no one-build fallback limit or last-known-good history. If the bootstrap pool's version cannot be read, resolution fails and retries; it does not widen to COS images of every version. Channels and milestone pins keep their exact target, omitting unavailable siblings rather than substituting another build or version.

`ImagesReady=True` can therefore contain a partial set. Only instance types backed by a resolved image offer new scheduling or launch capacity; unsupported requests wait or fail with an image-related capacity error, without poisoning the zonal capacity cache. Unsupported types and their offering requirements remain visible to running-node drift checks, with their scheduling offerings marked unavailable. Existing VMs remain adoptable on retries, even while image readiness is false or unknown; an unready class still cannot launch a new VM. Image drift waits for a compatible replacement; see [Drift and disruption](#drift-and-disruption).

Successful results are cached for five minutes, so newly published variants and deleted/deprecated images are noticed on refresh, not instantly. Failures and empty results are not cached. While `ImagesReady` is not `True`, retained image status cannot authorize new launches. See [image readiness troubleshooting](troubleshooting.md#gcenodeclass-not-becoming-ready) for conditions, status clearing and retry intervals.

## OS families

| Family                 | OS                     | Notes                                                                                                           |
|------------------------|------------------------|-----------------------------------------------------------------------------------------------------------------|
| `ContainerOptimizedOS` | Container-Optimized OS | Supports `channel` and `version`                                                                                |
| `Ubuntu`               | Ubuntu                 | Optional `osVersion` (`22.04`, `24.04`, `26.04` or `default`; omitted means `default`); supports `version` only |
| `Ubuntu2404`           | Ubuntu 24.04 LTS       | **Deprecated.** Same as `Ubuntu` with `osVersion: "24.04"`                                                      |
| `Ubuntu2204`           | Ubuntu 22.04 LTS       | **Deprecated.** Same as `Ubuntu` with `osVersion: "22.04"`                                                      |

`osVersion` is a fixed release (`"22.04"`, `"24.04"`, `"26.04"`) or `default`. **Omitting it for `Ubuntu` means `default`**, as for a GKE node pool that names only the image type. It is rejected for other families:

- **A fixed release** never changes on its own. Changing it is an explicit image change: nodes drift and are replaced under your disruption budgets.
- **`default`** is the Ubuntu release GKE itself uses for the cluster's Kubernetes version, as verified by this Karpenter release. GKE documents it as 22.04 before 1.32.1 and 24.04 from 1.32.1-gke.1002000. It follows GKE, so a cluster upgrade across a version where GKE moves its default changes the release and drifts nodes to the new image, as it would for a GKE-managed Ubuntu node pool. For cluster versions outside the range this release has verified (above Kubernetes 1.37), `default` uses GKE's current documented default, 24.04, and the controller logs a warning; it does not guess a newer release, and if no 24.04 image exists for that version (for example 1.38) it fails with `ImageResolutionFailed` and you set `osVersion` explicitly. It is deliberately not "the newest release with images": that would pick 24.04 on 1.31 (where GKE defaults to 22.04) and 26.04 on 1.37, and would change your OS when Google publishes images rather than when you upgrade.
- **Omitted** is the same as `default`. Pin a fixed release if you need the OS to stay the same across cluster upgrades. The legacy `Ubuntu@...` alias is different: it is always 24.04, so on 1.31 (GKE default 22.04) the two disagree.

The format is `NN.04` or `default`; a release Karpenter does not know yet fails image resolution with the supported releases listed, and adding one needs no CRD change. `version` still pins the build within that release. The deprecated `Ubuntu2404` and `Ubuntu2204` families and the `Ubuntu@...` alias (always Ubuntu 24.04) keep working and resolve identically to the matching fixed release; switching a NodeClass between the spellings does not drift nodes.

> **Ubuntu:** Both architectures must resolve for the cluster's Kubernetes minor version from the project GKE publishes Ubuntu images in: `ubuntu-os-gke-cloud` for Kubernetes before 1.36 and `gke-ubuntu-node-images` for 1.36 and later. The controller needs permission to read that project's images, and a trusted-image-project policy or VPC Service Controls perimeter must allow it. The two projects are never mixed or used as a fallback for each other. Only clean `vYYYYMMDD` builds, optionally with a trailing letter (for example, `v20260416a`), are selected, excluding specialized builds such as `-tpu`, `-cgroupsv1`, `-linux64k`, `-64k`, `-hwe`, and `-acs`. A pin matches one build exactly, so pin a lettered build with its letter (`version: v20260416a`). A missing or `PENDING` catalog architecture yields `ImageResolutionFailed`; a selected image becoming non-READY on final lookup yields `ImageUnavailable`. Final-lookup 404s are omitted. Before pinning a date, [confirm it exists for both architectures](image-management.md#finding-available-versions).
>
> **Release availability:** GKE publishes each Ubuntu release only for some Kubernetes minors, and a release is never substituted for another. As of November 2026, Ubuntu 22.04 images exist only through Kubernetes 1.31, Ubuntu 24.04 from 1.31 through 1.37, and Ubuntu 26.04 for 1.37 and 1.38 (1.38 is an alpha-only minor), so `osVersion: "24.04"` finds no image on a 1.38 cluster. In that case `ImageResolutionFailed` names the release and project; move the NodeClass to the series that has images for your cluster version.

## Version formats

| Family                   | `version: latest`                                    | Version pin format                    | Example                   |
|--------------------------|------------------------------------------------------|---------------------------------------|---------------------------|
| `ContainerOptimizedOS`   | Newest usable COS image per variant                  | `milestone.build.build.build`         | `125.19216.104.126`       |
| `Ubuntu` (+ `osVersion`) | Newest image of that release for cluster's K8s minor | `vYYYYMMDD`, optional trailing letter | `v20260416`, `v20251218a` |

## Examples

### Production COS with channel tracking

```yaml
apiVersion: karpenter.k8s.gcp/v1alpha1
kind: GCENodeClass
metadata:
  name: cos-stable
spec:
  imageSelectorTerms:
    - family: ContainerOptimizedOS
      channel: stable
```

### Ubuntu 24.04 with automatic updates

```yaml
apiVersion: karpenter.k8s.gcp/v1alpha1
kind: GCENodeClass
metadata:
  name: ubuntu
spec:
  imageSelectorTerms:
    - family: Ubuntu
      osVersion: "24.04"
      version: latest
```

### Pinned COS version for compliance

```yaml
apiVersion: karpenter.k8s.gcp/v1alpha1
kind: GCENodeClass
metadata:
  name: cos-pinned
spec:
  imageSelectorTerms:
    - family: ContainerOptimizedOS
      version: "125.19216.104.126"
```

## Drift and disruption

When using `channel:` terms, nodes are marked as drifted when the channel build Karpenter resolves changes. That build is never newer than the bootstrap pool, as [Channel reference (live)](#channel-reference-live) describes. Karpenter replaces drifted nodes according to your NodePool's disruption budgets.

Image drift requires ready resolution and a replacement compatible with the node's actual architecture/GPU variant. An amd64 update alone does not drift arm64 or GPU nodes. This guard does not suppress configuration drift.

To control replacement timing, configure `spec.disruption` on your NodePool:

```yaml
apiVersion: karpenter.sh/v1
kind: NodePool
spec:
  disruption:
    consolidationPolicy: WhenEmptyOrUnderutilized
    budgets:
      - nodes: "10%"
```

## Migration from alias

The `alias` field is deprecated. Migrate to the new structured fields:

| Old syntax                                      | New syntax                                                       |
|-------------------------------------------------|------------------------------------------------------------------|
| `alias: ContainerOptimizedOS@latest`            | `family: ContainerOptimizedOS`<br>`version: latest`              |
| `alias: Ubuntu@latest`                          | `family: Ubuntu`<br>`osVersion: "24.04"`<br>`version: latest`    |
| `alias: ContainerOptimizedOS@125.19216.104.126` | `family: ContainerOptimizedOS`<br>`version: "125.19216.104.126"` |

The `alias` field continues to work but will be removed in a future release. New configurations should use `family` with `channel` or `version`.
