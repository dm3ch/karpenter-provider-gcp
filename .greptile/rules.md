# Karpenter GCP review guidance

When reviewing provider changes, check that package boundaries stay clear:

- `pkg/providers/instance` owns GCE VM lifecycle, instance labels/tags, scheduling, capacity errors, and zone operations.
- `pkg/providers/nodepooltemplate` owns GKE bootstrap source pool selection, fallback pool creation, and source instance-template discovery.
- `pkg/providers/gke` owns shared GKE cluster facts such as cluster config, server config, cluster identity, and zone resolution.
- `pkg/metadata` owns pure typed GKE bootstrap metadata modeling, parsing, typed mutation helpers, and Compute API rendering only.

For `pkg/metadata`, flag any change that adds GCP/Kubernetes API calls, source node-pool or instance-template discovery, GCE VM lifecycle decisions, scheduler/capacity policy, or provider-owned bootstrap decisions. Provider policy such as labels, taints, provisioning model, GPU behavior, disk compatibility, secondary boot disks, kubelet defaults, Spot shutdown behavior, and NodeClass overlays belongs in provider packages and should be passed into `pkg/metadata` through typed helpers.

Flag changes that duplicate GKE API reads across providers, let bootstrap metadata helpers perform API calls, mutate caller-owned Compute metadata templates in place, or mix Kubernetes object metadata with GCE instance labels/tags.

## GCENodeClass ergonomics: follow GKE node configuration

For new or materially changed GCENodeClass settings with a GKE equivalent, prefer the names, nesting, and semantics operators already know from [GKE NodeConfig](https://docs.cloud.google.com/kubernetes-engine/docs/reference/rest/v1/NodeConfig) and [Terraform `google_container_node_pool.node_config`](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/container_node_pool#node_config). Translate Terraform snake_case to Kubernetes camelCase; do not copy HCL syntax or add a `spec.nodeConfig` wrapper, since `spec` already holds node configuration.

Examples motivated by review of [#718](https://github.com/karpenter-gcp/karpenter-provider-gcp/pull/718#discussion_r4432047492) and [#727](https://github.com/karpenter-gcp/karpenter-provider-gcp/pull/727):

- Prefer `spec.advancedMachineFeatures.threadsPerCore` (Terraform `node_config.advanced_machine_features.threads_per_core`), not a flat `spec.threadsPerCore`.
- Prefer `spec.gvnic.enabled` (Terraform `node_config.gvnic.enabled`), not a raw GCE `spec.networkConfig.nicType` enum.
- Keep `spec.minCpuPlatform` aligned with GKE `minCpuPlatform` / Terraform `node_config.min_cpu_platform`.

Compare types, allowed values, units, defaults, and omitted versus explicit false/zero behavior, not just spelling. Allow Kubernetes API conventions and documented differences required by Karpenter scheduling, direct GCE provisioning, or backward compatibility. Do not demand Terraform resource lifecycle behavior, support for every GKE feature, or renames of unchanged existing fields.

Only flag concrete, avoidable mismatches introduced or materially changed by the PR. Cite the equivalent GKE/Terraform field and reference, suggest the aligned API shape, and account for any documented reason for divergence. Verify that generated CRDs, reference docs, and examples match the chosen API; do not report an already-correct nested field or a justified exception as a violation.

## Fuzz coverage for untrusted-input parsers and verifiers

Fuzzing is for code where a bug has a security consequence and the input is attacker-shaped. Do not ask for it everywhere. Expect a native Go fuzz target for new or materially changed Go code that meets all three:

1. **Untrusted bytes cross a trust boundary.** The CSR `request` field and anything inside it (PEM, DER/ASN.1, JSON, TPM structures), signatures and proofs, and other data supplied by a requester, kubelet or VM.
2. **The code has its own parsing or verification logic**: hand-written decoding, length or bounds handling, multi-step verification, or policy applied after a standard-library parse.
3. **A bug is a vulnerability**: a panic, hang or unbounded allocation in the controller, or, more seriously, accepting what must be rejected. The [CNCF handbook](https://tag-security.cncf.io/community/resources/security-fuzzing-handbook/fuzzing-handbook/) calls the second kind a logic bug: an authorization check that returns true for input it should refuse.

Rank by impact: first code that decides whether to approve a request or trust a credential, then hand-written decoders, then policy behind a standard-library parser. Out of scope: values already decoded and validated by Kubernetes or GCP client libraries or the API server's schema, pure policy or state logic that table tests cover better, thin wrappers around a standard-library parser with no logic of their own, generated code and `vendor/`.

A good target is a `FuzzXxx(f *testing.F)` function in a `fuzz_test.go` or `*_fuzz_test.go` file next to the code. It is narrow (one parser or verifier, not several), fast, deterministic and offline, and does not depend on global state. It needs seeds for a valid input and its empty, truncated and corrupted forms, and it asserts a stated property: arbitrary input never panics, a rejected input yields no result, and an accepted input satisfies the invariant the caller relies on, checked independently of the code under test. When a signature or checksum gate stops mutated bytes from reaching the logic worth exploring, add a structure-aware target that fuzzes the fields and signs or encodes the input itself, as `FuzzParseKubeletClientRequestFields` does. `go test` runs every seed as an ordinary unit test and `make fuzz` (the CI `Fuzz` job on pull requests) explores each target for a bounded time. Use `pkg/controllers/csr/fuzz_test.go` as the pattern.

Recommend a target only when no equivalent exists. Do not ask for longer fuzzing campaigns, coverage targets, or fuzzing of refactors that leave parsing unchanged. Treat a missing target as a medium-severity gap, and a target with no stated property or no seeds as a low-severity one. When fuzzing finds a crasher, expect the minimized input committed under `testdata/fuzz/` as a regression case, and treat a crasher in untrusted-input handling as potentially security-sensitive (see `SECURITY.md`).

References for what to fuzz and how:

- [Go fuzzing](https://go.dev/doc/security/fuzz/): target requirements, seed corpus, `testdata/fuzz` regression files.
- [CNCF TAG Security fuzzing handbook](https://tag-security.cncf.io/community/resources/security-fuzzing-handbook/fuzzing-handbook/): panic versus logic bugs, structured Go fuzzing, continuous fuzzing and crash management.
- [OSS-Fuzz ideal integration](https://google.github.io/oss-fuzz/advanced-topics/ideal-integration/) and [what makes a good fuzz target](https://github.com/google/fuzzing/blob/master/docs/good-fuzz-target.md): targets live with the code and run in regression testing; narrow, fast, deterministic targets.
- [OpenSSF Scorecard Fuzzing check](https://github.com/ossf/scorecard/blob/main/docs/checks.md#fuzzing) and the [OpenSSF Best Practices criteria](https://github.com/ossf/best-practices-badge/blob/main/docs/criteria.md) (dynamic analysis): what the project is measured against.

## End-to-end coverage opportunities

For new or materially changed user-visible behavior, consider whether an end-to-end test would cover integration risk that unit tests cannot. Recommend one only when the behavior crosses real GKE, GCP, Kubernetes, controller, or node boundaries; has stable observable outcomes; and can be exercised economically in the existing `test/suites` environment.

Do not request end-to-end tests for refactors, generated or documentation-only changes, or behavior already well covered below cloud and process boundaries. When a test is worthwhile, explain the uncovered risk and propose a compact outline:

- existing or new suite and spec;
- minimum setup;
- action under test;
- key user-visible assertions;
- cleanup, preferably through existing suite helpers.
