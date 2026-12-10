# Architecture

This page describes the actors in a Karpenter GCP installation, the actions they perform and the trust boundaries between them. For the security analysis built on top of it, see the [threat model](security/threat-model.md). For field-level interfaces, see the [reference docs](reference/nodepool.md) and [settings](settings.md).

## Overview

Karpenter GCP is a Kubernetes controller that runs in a GKE Standard cluster. It combines the upstream [Karpenter core](https://github.com/kubernetes-sigs/karpenter) library, which decides when capacity is needed, with a GCP provider that creates and deletes Compute Engine (GCE) VMs and registers them as nodes.

```mermaid
flowchart LR
    Admin["Cluster operator"] -->|"Helm, GCENodeClass, NodePool"| API
    Dev["Workload owner"] -->|"Pods"| API
    subgraph Cluster["GKE cluster"]
        API["Kubernetes API server"]
        Ctrl["Karpenter controller<br/>(core + GCP provider)"]
        Ctrl <-->|"watch and update"| API
        GKECM["GKE control plane<br/>controller managers"] <--> API
    end
    Ctrl -->|"instances, images, machine types"| GCE["Compute Engine API"]
    Ctrl -->|"cluster, node pool config"| GKEAPI["GKE API"]
    Ctrl -->|"price list"| Prices["Third-party price CSV"]
    Ctrl -->|"bootstrap artifacts, hashes"| Release["gke-release storage"]
    Ctrl -.->|"opt-in telemetry"| Telemetry["CloudPilot AI"]
    GCE --> VM["Karpenter-provisioned VM<br/>(kubelet)"]
    VM -->|"bootstrap CSR, node registration"| API
```

## Actors

| Actor                                       | Role                                                                                                                                                             | Trusted to                                                                                                  |
|---------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------|
| Cluster operator                            | Installs the Helm charts, grants the IAM and Kubernetes RBAC permissions, and writes `GCENodeClass`, `NodePool` and `GCECustomMachineType` objects.              | Define what nodes may look like. Write access to these objects is effectively privileged.                   |
| Workload owner                              | Creates pods. Unschedulable pods drive provisioning.                                                                                                             | Nothing beyond normal pod creation. Their requests influence which nodes are launched.                      |
| Karpenter controller                        | A leader-elected Deployment in the system namespace. Runs core Karpenter and the provider controllers listed below.                                              | Create and delete VMs, update `NodeClaim`/`NodeClass` objects, approve kubelet CSRs, create `Node` objects. |
| Karpenter core library                      | Scheduling simulation, disruption (consolidation, drift, expiry, repair) and `NodeClaim` lifecycle, shared with other Karpenter providers.                       | Part of the controller process.                                                                             |
| Kubernetes API server and GKE control plane | Stores objects, authenticates requesters, runs the scheduler, `gcp-controller-manager` and cloud controller manager (node initialization and cleanup).           | Authoritative source of requester identity and cluster state.                                               |
| Google Cloud APIs                           | Compute Engine and GKE (Container). Called with the controller's Google service account.                                                                         | Authoritative for instances, images, machine types and cluster configuration.                               |
| Price data source                           | A community-maintained CSV of GCE machine type prices at `gcloud-compute.com`, fetched over HTTPS. The controller starts from the bundled `initial-prices.json`. | Supply approximate prices. They influence instance selection and consolidation, not authorization.          |
| Provisioned VM                              | A GCE instance running the kubelet. It runs the GKE bootstrap script, requests a kubelet client certificate and registers as a node.                             | Untrusted until its kubelet certificate request is approved. Runs customer workloads afterwards.            |
| Preemption notice detector (optional)       | A [node-problem-detector](https://github.com/kubernetes/node-problem-detector) DaemonSet that sets the `GCESpotPreempting` condition from GCE metadata.          | Report the condition for its own node only.                                                                 |
| Google-hosted release storage               | `storage.googleapis.com/gke-release` serves the Kubernetes server archive, manifests, SHA-512 files and GCE configure scripts used for node bootstrap.           | Provide authentic Kubernetes release artifacts. Karpenter fetches them over HTTPS.                          |
| CloudPilot AI telemetry endpoint            | Receives aggregate usage and Spot interruption reports when `TELEMETRY=true`. Off by default.                                                                    | Nothing. It is write-only from the controller.                                                              |
| Prometheus                                  | Scrapes the controller's metrics endpoint.                                                                                                                       | Read metrics.                                                                                               |
| Project maintainers and release pipeline    | GitHub Actions builds, signs and publishes the controller image and Helm charts to GHCR when a signed `vX.Y.Z` tag is pushed. See [RELEASE.md](../RELEASE.md).   | Produce the artifacts operators install.                                                                    |

## Provider controllers

The GCP provider registers these controllers next to the core Karpenter controllers (`pkg/controllers/controllers.go`).

| Controller                                | Action                                                                                                                                                                                            |
|-------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `nodeclass/status`                        | Resolves each `GCENodeClass`'s images, subnets and cluster facts into its status and sets its readiness.                                                                                          |
| `nodeclass/hash`, `nodeclass/termination` | Compute the configuration hash used for drift detection and handle `GCENodeClass` deletion.                                                                                                       |
| `nodepooltemplate`                        | Every 12 minutes, selects the GKE node pool used as bootstrap source, and creates the minimal `karpenter-fallback` pool when none is eligible. See [Bootstrap pool selection](bootstrap-pool.md). |
| `providers/instancetype`                  | Refreshes the machine type catalog from the Compute Engine API every 12 hours.                                                                                                                    |
| `providers/pricing`                       | Refreshes on-demand and Spot prices from the third-party price CSV every 12 hours, starting from the bundled `initial-prices.json`.                                                               |
| `gcecustommachinetype`                    | Resolves registered custom machine shapes with `machineTypes.get`.                                                                                                                                |
| `csr`                                     | Approves kubelet client certificate requests for Karpenter nodes. See [CSR approval](security/csr-approval.md).                                                                                   |
| `nodecreation`                            | Creates the `Node` object for an enrolled `NodeClaim` when the cluster uses control-plane node creation. See [Node creation](node-creation.md).                                                   |
| `nodeclaim/garbagecollection`             | Every two minutes, deletes GCE instances that carry this cluster's location label but have no `NodeClaim`, after a grace period.                                                                  |
| `interruption`                            | Deletes the `NodeClaim` of a node whose `GCESpotPreempting` condition is true and marks the offering unavailable. See [Spot preemption notice](spot-preemption.md).                               |
| `telemetry` (opt-in)                      | Sends the reports described under [Telemetry](settings.md#telemetry).                                                                                                                             |

## Main flows

### Provisioning a node

1. A workload owner creates a pod that no node can host. Core Karpenter batches pending pods, simulates scheduling against the `NodePool`s and `GCENodeClass`es and creates `NodeClaim` objects.
2. The provider resolves an instance type and zone, picks an image, and reads the bootstrap source pool's instance template through the GKE and Compute Engine APIs.
3. The provider fetches the SHA-512 files for the node's Kubernetes release from `gke-release`, downloads the configure scripts and verifies them against those hashes, and renders the bootstrap metadata, including the archive hashes the node checks during bootstrap. It then creates the VM with the Compute Engine API using the node service account selected by `GCENodeClass` or the controller settings.
4. The VM boots and its kubelet submits a client certificate request. The `csr` controller approves it only if the authenticated requester and the `NodeClaim` match.
5. The kubelet registers the `Node` itself, or, when the cluster creates nodes from the control plane, the `nodecreation` controller creates it. Core Karpenter then marks the `NodeClaim` registered and initialized.

### Removing a node

Core Karpenter decides to disrupt a node (empty, consolidatable, drifted, expired, unhealthy or its `NodeClaim` was deleted), drains it and removes its finalizer. The provider deletes the GCE instance. `nodeclaim/garbagecollection` removes instances whose `NodeClaim` is gone.

### Spot preemption

GCE sets the `instance/preempted` metadata key when it reclaims a Spot VM. With the detector enabled, the DaemonSet turns this into the `GCESpotPreempting` node condition, and the `interruption` controller deletes the `NodeClaim` to start the drain. Without the detector, Karpenter only learns about the preemption when the kubelet reports the node as shutting down.

### Release and upgrade

Maintainers push a signed `vX.Y.Z` tag. The release workflow builds the controller image with `ko`, signs it with Cosign, attaches SLSA build provenance and an SPDX SBOM, and packages GPG-signed Helm charts, which it publishes to GHCR. Operators verify these as described in the [installation guide](getting-started/installation.md) and upgrade with Helm, following the [upgrade guide](getting-started/upgrading.md).

## Trust boundaries

1. **Kubernetes API.** Anyone who can write `GCENodeClass`, `NodePool`, `NodeClaim` or `GCECustomMachineType` objects, or modify the controller's RBAC, influences what VMs the controller creates with its Google credentials.
2. **Controller to Google Cloud.** The controller acts with one Google service account. Its permissions are the upper bound of what a compromised controller can do in the project. The canonical minimal role is [`deploy/iam/karpenter-controller-role.yaml`](https://github.com/karpenter-gcp/karpenter-provider-gcp/blob/main/deploy/iam/karpenter-controller-role.yaml).
3. **VM to cluster.** A new VM is untrusted until its certificate request is approved. GKE bootstrap credentials are shared between VMs from the same source pool, which is the limitation documented in [CSR approval](security/csr-approval.md#remaining-trust-boundary).
4. **Bootstrap artifacts.** Kubernetes archives and scripts come from Google-hosted storage and run on new nodes.
5. **Release supply chain.** Operators trust artifacts built and signed by the project's GitHub workflows.

## External interfaces

- Kubernetes API: the `GCENodeClass` and `GCECustomMachineType` custom resources, plus the core `NodePool`, `NodeClaim` and `NodeOverlay` resources. See [GCENodeClass](reference/gcenodeclass.md) and [NodePool](reference/nodepool.md).
- Controller configuration: environment variables, feature gates and Helm values. See [settings](settings.md).
- Prometheus metrics on the controller's metrics port, and health probes.
- Kubernetes events and node conditions, such as `GCESpotPreempting`.
- Outbound calls to the Compute Engine and GKE APIs, to `storage.googleapis.com` and to the price data source, and, when enabled, to the telemetry endpoint.

## Keeping this page current

Update this page and the [threat model](security/threat-model.md) in the same pull request when a change adds a controller, an external call, a new Kubernetes or IAM permission, or a new trust relationship.
