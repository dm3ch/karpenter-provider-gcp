# Security assessment and threat model

This page records the project's assessment of the most likely and most impactful security problems in Karpenter GCP. It builds on the [architecture](../architecture.md) page, which defines the actors, flows and trust boundaries used here. Report vulnerabilities through [SECURITY.md](../../SECURITY.md), not through issues.

| Field          | Value                                                                                                                                                                                  |
|----------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Last reviewed  | 2026-12-10, against `v0.8.3` and `main`                                                                                                                                                |
| Scope          | The controller, Helm charts, CRDs, release artifacts and build pipeline. Excluded: GKE and GCE internals, workloads on the nodes, and each operator's own IAM, network and RBAC design |
| Method         | Review of the architecture, RBAC, IAM role, release process and past advisories, grouped by trust boundary and rated by impact and likelihood                                          |
| Review trigger | A change to a trust boundary, permission, external call or release step, and before each minor release. See [Keeping this page current](../architecture.md#keeping-this-page-current)  |

## Assets

- **Controller Google credentials.** They can create and delete VMs, set instance metadata and service accounts, and update node pools.
- **Node identities.** Kubelet client certificates, and the GKE bootstrap credentials in instance metadata that can obtain them.
- **Cluster integrity.** `Node`, `NodeClaim` and pod objects, which Karpenter creates, updates, evicts and deletes.
- **Capacity and cost.** Quota and spend of the GCP project.
- **Release artifacts.** The controller image and charts that operators run with the privileges above.

## Assumptions

- The Kubernetes API server, the GKE control plane, Google Cloud APIs and Google-hosted release storage are trusted and authentic over TLS.
- Operators restrict who can write `GCENodeClass`, `NodePool`, `GCECustomMachineType` and the controller's RBAC to administrators.
- Operators grant the controller's Google service account only the permissions in the project's minimal role, and scope `roles/iam.serviceAccountUser` to the node service accounts they intend to use.
- The controller holds the Kubernetes permissions a node autoscaler needs, such as creating and deleting `Node`s, evicting pods and approving kubelet CSRs, as listed in the chart RBAC. A compromised controller can therefore disrupt workloads. Run it in a dedicated namespace, on system nodes where possible, and restrict access to its service account.

## Threats

Sorted by impact, then likelihood. Both are the maintainers' judgment of the risk without further operator mitigations.

| ID  | Threat                                                                         | Impact | Likelihood |
|-----|--------------------------------------------------------------------------------|--------|------------|
| T1  | Node impersonation through CSR auto-approval                                   | High   | Medium     |
| T2  | Compromised release artifact or dependency                                     | High   | Medium     |
| T3  | Theft or misuse of the controller's Google credentials                         | High   | Low        |
| T4  | Privilege escalation through `GCENodeClass` or `NodePool` write access         | High   | Low        |
| T5  | Tampered node bootstrap artifacts                                              | High   | Low        |
| T6  | Bootstrap credentials exposed to workloads                                     | High   | Low        |
| T7  | Deleting VMs that do not belong to the cluster                                 | High   | Low        |
| T8  | Cost or capacity exhaustion by workload owners                                 | Medium | Medium     |
| T9  | Forged node labels or preemption signals through `Node` and `NodeClaim` writes | Medium | Low        |
| T10 | Disclosure of cluster information through telemetry                            | Low    | Low        |

### T1: Node impersonation through CSR auto-approval

A node or a holder of bootstrap credentials requests the certificate of another node and reads its workloads' secrets.

- **Mitigations.** Approval is bound to the API-authenticated requester and a Karpenter-managed `NodeClaim`, bootstrap and renewal are separate, and the approver fails closed. See [CSR approval](csr-approval.md). This class was reported as [GHSA-54c4-fghw-84cc](https://github.com/karpenter-gcp/karpenter-provider-gcp/security/advisories/GHSA-54c4-fghw-84cc).
- **Status: partially mitigated.** GKE source pools share one bootstrap username, so a holder of those credentials can still race a pending node.

### T2: Compromised release artifact or dependency

A tampered controller image or chart, or a malicious or vulnerable dependency, runs with the privileges in T3 and the controller's RBAC.

- **Mitigations.** Protected branches and a signed-tag-only release process, signed and attested artifacts that operators can verify (see the [installation guide](../getting-started/installation.md)), and automated dependency and vulnerability checks in CI.
- **Status: partially mitigated.** Protection holds only to the extent operators verify signatures. Residual risk is a compromise of maintainer accounts, GitHub Actions or signing keys. Transitive dependencies, third-party Actions and the optional node-problem-detector chart remain a trust decision.

### T3: Theft or misuse of the controller's Google credentials

An attacker who gets the credentials can create VMs, attach service accounts and change node pools.

- **Mitigations.** A minimal custom IAM role, Workload Identity as the documented option so no key is stored in the cluster, and per-service-account `iam.serviceAccountUser` bindings that limit impersonation.
- **Status: partially mitigated.** The chart default expects a long-lived key in a Secret, which the installation guide warns about. The role is still powerful: it can create instances and update clusters.

### T4: Privilege escalation through `GCENodeClass` or `NodePool` write access

A user with those permissions launches VMs with a chosen service account, network tags, disks, image or metadata.

- **Mitigations.** CRD validation restricts the service account format and rejects the metadata keys reserved for GKE bootstrap. The controller can only attach service accounts it has been granted `iam.serviceAccountUser` on.
- **Status: accepted, documented.** Other metadata keys, such as `ssh-keys`, are accepted. Treat write access to these resources as equivalent to project-level VM administration, and restrict it with Kubernetes RBAC or admission policy.

### T5: Tampered node bootstrap artifacts

The configure scripts and Kubernetes archives that nodes run are replaced, giving code execution on new nodes.

- **Mitigations.** They come from Google-hosted storage over HTTPS, and the controller verifies the scripts against hashes and passes the archive hashes, including the crictl archive hash, to the node.
- **Status: accepted trust assumption.** The hashes come from the same origin as the artifacts, so this detects corruption and partial tampering, not a compromise of that storage. There is no independent signature check.

### T6: Bootstrap credentials exposed to workloads

Karpenter copies bootstrap metadata, including `kube-env`, from the source node pool's template. A pod that reaches the GCE metadata server could read it.

- **Mitigations.** Only supported fields are copied. The fallback pool Karpenter creates enables the GKE metadata server when Workload Identity is active, which is the platform's defense for pods.
- **Status: depends on the source pool.** Choose and pin a bootstrap pool with the metadata-server protection you require. See [Bootstrap pool](../bootstrap-pool.md).

### T7: Deleting VMs that do not belong to the cluster

Garbage collection or a bug deletes instances that do not belong to the cluster.

- **Mitigations.** Only instances that carry this cluster's ownership label and have no `NodeClaim` after a grace period are deleted.
- **Status: mitigated.** Labels are the ownership signal, so principals who can set labels on instances in the project can influence it.

### T8: Cost or capacity exhaustion by workload owners

Pods with large or unusual requests cause expensive or numerous nodes.

- **Mitigations.** Core Karpenter `NodePool` limits and disruption budgets, plus quota and stockout backoff.
- **Status: operator-controlled.** `NodePool`s without limits can scale until GCP quota is reached. Set `spec.limits` on every `NodePool`.

### T9: Forged node labels or preemption signals through `Node` and `NodeClaim` writes

A principal with write access to node objects steers the controller. With control-plane node creation, the `nodecreation` controller could be used to bypass the label restrictions applied to kubelets. A principal that can patch `Node` status can set the preemption condition and make the `interruption` controller delete the `NodeClaim`. A node, including a compromised one, reports its own memory capacity, which Karpenter uses when it sizes later nodes of the same instance type and image.

- **Mitigations.** `nodecreation` only creates `Node`s for launched, CSR-approved `NodeClaim`s and applies a kubelet-like label policy: reserved `kubernetes.io` and `k8s.io` keys that a kubelet may not set, such as `node-role.kubernetes.io/*`, are dropped. The deliberate exception is `node-restriction.kubernetes.io/*`, which the controller keeps because the provider sets such labels itself. See [Node creation](../node-creation.md). The preemption detector is optional, and `NodeRestriction` limits who can set the condition. Reported memory is used only between 75% and 100% of the machine type's memory, under the instance type recorded on the `NodeClaim`.
- **Status: partially mitigated.** The labels come from a `NodeClaim` annotation, so anyone who can patch `NodeClaim`s can put `node-restriction.kubernetes.io/*` labels, which a kubelet could not set, on a node Karpenter creates. Do not rely on those labels to isolate workloads from principals who can write `NodeClaim`s. The same principals can also set the enrollment annotation, as they could already create `NodeClaim`s. A spoofed preemption signal replaces nodes without voluntary-disruption budgets, so restrict who can patch `Node` status. A false report within the accepted range can still hide up to 25% of a machine type's memory from scheduling, or overstate it, for every `GCENodeClass` that uses the image. The smallest value stays while nodes of that type and image keep registering; restarting the controller after the false report is gone clears it.

### T10: Disclosure of cluster information through telemetry

When the operator enables telemetry, the controller sends cluster usage totals and Spot interruption events, including region, zone and instance type, to a third party. The [Telemetry](../settings.md#telemetry) section lists the exact fields.

- **Mitigations.** Telemetry is off by default and the controller does not run it when off. It sends nothing that names a pod, node or workload, identifies the cluster only by a derived hash, and cannot be used to control the cluster.
- **Status: accepted, opt-in.** The data leaves the cluster and project. Review the documented fields before enabling it.

## Not rated as threats

The third-party price data is described in the [architecture](../architecture.md#actors) page. Wrong prices change only instance choice and consolidation, bounded by `NodePool` requirements and limits, so they affect cost but not the confidentiality or integrity of the cluster.

## Out of scope and operator responsibilities

Operators remain responsible for GKE cluster hardening, network policy and firewall rules, Kubernetes RBAC and admission policy for Karpenter resources, IAM on the Google service accounts, org policy, and the security of workloads on provisioned nodes.

## Known gaps

- **Shared bootstrap credentials** (T1). See [CSR approval](csr-approval.md#remaining-trust-boundary).
- **No independent verification of bootstrap artifacts** (T5).
- **Key-based credentials as the chart default** (T3).
