# Architecture

This page describes the actors in a Karpenter GCP installation, the actions they perform and the trust boundaries between them. For the security analysis built on top of it, see the [threat model](security/threat-model.md). Field-level interfaces are in the [reference docs](reference/nodepool.md) and [settings](settings.md).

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
    Ctrl -->|"price list"| Prices["Third-party price data"]
    Ctrl -->|"bootstrap artifacts, hashes"| Release["Google-hosted release storage"]
    Ctrl -.->|"opt-in telemetry"| Telemetry["Telemetry endpoint"]
    GCE --> VM["Karpenter-provisioned VM<br/>(kubelet)"]
    VM -->|"bootstrap CSR, node registration"| API
```

## Actors

| Actor                                       | Role                                                                                                                                                      | Trusted to                                                                                                  |
|---------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------|
| Cluster operator                            | Installs the charts, grants IAM and Kubernetes RBAC, and writes `GCENodeClass`, `NodePool` and `GCECustomMachineType` objects.                            | Define what nodes may look like. Write access to these objects is effectively privileged.                   |
| Workload owner                              | Creates pods. Unschedulable pods drive provisioning.                                                                                                      | Nothing beyond normal pod creation. Their requests influence which nodes are launched.                      |
| Karpenter controller                        | A leader-elected Deployment. Runs upstream Karpenter core (scheduling, disruption, `NodeClaim` lifecycle) and the provider controllers.                   | Create and delete VMs, update `NodeClaim`/`NodeClass` objects, approve kubelet CSRs, create `Node` objects. |
| Kubernetes API server and GKE control plane | Stores objects, authenticates requesters, schedules pods and runs GKE's own controllers.                                                                  | Authoritative source of requester identity and cluster state.                                               |
| Google Cloud APIs                           | Compute Engine and GKE, called with the controller's Google service account.                                                                              | Authoritative for instances, images, machine types and cluster configuration.                               |
| Provisioned VM                              | A GCE instance that runs the GKE bootstrap script, requests a kubelet client certificate and registers as a node.                                         | Untrusted until its certificate request is approved. Runs customer workloads afterwards.                    |
| Google-hosted release storage               | Serves the Kubernetes archives, hashes and configure scripts used for node bootstrap.                                                                     | Provide authentic Kubernetes release artifacts, fetched over HTTPS.                                         |
| Price data source                           | A third-party list of GCE prices, starting from a bundled copy.                                                                                           | Supply approximate prices. They affect instance choice and consolidation, never authorization.              |
| Telemetry endpoint (opt-in)                 | Receives aggregate usage totals and Spot interruption events when the operator enables telemetry. Off by default. See [Telemetry](settings.md#telemetry). | Nothing. It is write-only from the controller.                                                              |
| Preemption notice detector (optional)       | A DaemonSet that reports Spot preemption on its own node as a node condition. See [Spot preemption](spot-preemption.md).                                  | Report the condition for its own node only.                                                                 |
| Maintainers and release pipeline            | Build, sign and publish the controller image and charts. See [RELEASE.md](../RELEASE.md).                                                                 | Produce the artifacts operators install.                                                                    |

## Provider controllers

The provider registers these controllers next to the core Karpenter controllers. The authoritative list is in `pkg/controllers/controllers.go`.

| Controller area                                                       | Action                                                                                                                                                |
|-----------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------|
| `nodeclass/*`                                                         | Resolve each `GCENodeClass`'s images, subnets and cluster facts into its status, compute its drift hash and handle its deletion.                      |
| `nodepooltemplate`                                                    | Select the GKE node pool used as bootstrap source, and create a minimal fallback pool when none is eligible. See [Bootstrap pool](bootstrap-pool.md). |
| `providers/instancetype`, `providers/pricing`, `gcecustommachinetype` | Keep the machine type catalog, prices and registered custom machine shapes up to date.                                                                |
| `providers/instancetype/capacity`                                     | Read the memory capacity registered nodes report and use it for later launches of that instance type and image.                                       |
| `csr`                                                                 | Approve kubelet client certificate requests for Karpenter nodes. See [CSR approval](security/csr-approval.md).                                        |
| `nodecreation`                                                        | Create the `Node` object for an enrolled `NodeClaim` when the cluster uses control-plane node creation. See [Node creation](node-creation.md).        |
| `nodeclaim/garbagecollection`                                         | Delete GCE instances that belong to this cluster but have no `NodeClaim`, after a grace period.                                                       |
| `interruption`                                                        | Delete the `NodeClaim` of a node that reports Spot preemption. See [Spot preemption](spot-preemption.md).                                             |
| `telemetry` (opt-in)                                                  | Send the reports described under [Telemetry](settings.md#telemetry).                                                                                  |

## Main flows

### Provisioning a node

1. A workload owner creates a pod that no node can host. Core Karpenter simulates scheduling against the `NodePool`s and `GCENodeClass`es and creates `NodeClaim` objects.
2. The provider resolves an instance type, zone and image, and reads the bootstrap source pool's instance template through the GKE and Compute Engine APIs.
3. The provider fetches the node's Kubernetes release hashes and configure scripts from Google-hosted storage, verifies the scripts against the hashes, renders the bootstrap metadata and creates the VM with the node service account selected by `GCENodeClass` or the controller settings.
4. The VM boots and its kubelet submits a client certificate request. The `csr` controller approves it only if the authenticated requester and the `NodeClaim` match.
5. The kubelet registers the `Node`, or the `nodecreation` controller creates it. Core Karpenter then marks the `NodeClaim` registered and initialized.
6. The controller records the memory capacity the `Node` reports and uses it, instead of the `VM_MEMORY_OVERHEAD_PERCENT` estimate, for later launches of the same instance type and boot image. The instance type comes from the `NodeClaim`, and a report above the machine type's memory or below 75% of it is ignored.

### Removing a node

Core Karpenter decides to disrupt a node (empty, consolidatable, drifted, expired, unhealthy or its `NodeClaim` was deleted), drains it and removes its finalizer. The provider deletes the GCE instance. Garbage collection removes instances whose `NodeClaim` is gone.

### Spot preemption

With the detector enabled, a preempted Spot VM is reported as a node condition and the `interruption` controller deletes the `NodeClaim` to start the drain. Without it, Karpenter learns about the preemption only when the kubelet reports the node as shutting down.

### Release and upgrade

Maintainers publish a signed release tag. The release workflow builds and signs the controller image and charts as described in [RELEASE.md](../RELEASE.md). Operators verify and upgrade as described in the [installation](getting-started/installation.md) and [upgrade](getting-started/upgrading.md) guides.

## Trust boundaries

1. **Kubernetes API.** Anyone who can write `GCENodeClass`, `NodePool`, `NodeClaim` or `GCECustomMachineType` objects, or modify the controller's RBAC, influences what VMs the controller creates with its Google credentials.
2. **Controller to Google Cloud.** The controller acts with one Google service account. Its permissions are the upper bound of what a compromised controller can do in the project. The minimal role is in [`deploy/iam`](https://github.com/karpenter-gcp/karpenter-provider-gcp/tree/main/deploy/iam).
3. **VM to cluster.** A new VM is untrusted until its certificate request is approved. GKE bootstrap credentials are shared between VMs from the same source pool, which is the limitation documented in [CSR approval](security/csr-approval.md#remaining-trust-boundary).
4. **Bootstrap artifacts.** Kubernetes archives and scripts come from Google-hosted storage and run on new nodes.
5. **Release supply chain.** Operators trust artifacts built and signed by the project's GitHub workflows.

## Keeping this page current

Update this page and the [threat model](security/threat-model.md) in the same pull request when a change adds a controller, an external call, a new Kubernetes or IAM permission, or a new trust relationship.
