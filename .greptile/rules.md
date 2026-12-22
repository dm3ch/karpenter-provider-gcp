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

Criteria, rationale and references live in [proposals/0017-fuzzing.md](../proposals/0017-fuzzing.md); do not restate them in review comments.

Expect a native Go fuzz target (`FuzzXxx(f *testing.F)` in a `fuzz_test.go` or `*_fuzz_test.go` file next to the code) for new or materially changed Go code only when all three hold: untrusted bytes cross a trust boundary, the code has its own parsing or verification logic, and a bug is a vulnerability. Rank by impact: approval and credential-trust decisions first, then hand-written decoders, then policy behind a standard-library parser.

Do not request a target for values already decoded by Kubernetes or GCP client libraries or the API server schema, pure policy or state logic, thin wrappers over a standard-library parser, generated code or `vendor/`. Do not ask for longer fuzzing campaigns or coverage targets, and recommend a target only when no equivalent exists.

Check an existing target for seeds (a valid input and its empty, truncated and corrupted forms) and a stated property that is checked independently of the code under test. When a signature or checksum gate stops mutated bytes from reaching the logic, expect a structure-aware target too. Use `pkg/controllers/csr/fuzz_test.go` as the pattern.

A missing target is medium severity; a target with no stated property or no seeds is low. A minimized crasher belongs under `testdata/fuzz/` as a regression case; treat one in untrusted-input handling as potentially security-sensitive (see `SECURITY.md`).

## End-to-end coverage opportunities

For new or materially changed user-visible behavior, consider whether an end-to-end test would cover integration risk that unit tests cannot. Recommend one only when the behavior crosses real GKE, GCP, Kubernetes, controller, or node boundaries; has stable observable outcomes; and can be exercised economically in the existing `test/suites` environment.

Do not request end-to-end tests for refactors, generated or documentation-only changes, or behavior already well covered below cloud and process boundaries. When a test is worthwhile, explain the uncovered risk and propose a compact outline:

- existing or new suite and spec;
- minimum setup;
- action under test;
- key user-visible assertions;
- cleanup, preferably through existing suite helpers.

## Architecture and threat model upkeep

[`docs/architecture.md`](../docs/architecture.md) and [`docs/security/threat-model.md`](../docs/security/threat-model.md) describe the actors, controllers, trust boundaries and rated threats of a release. They are only useful if they change with the system.

Flag a PR that adds, removes or materially changes any of the following without updating both pages in the same PR:

- a controller registered in `pkg/controllers/controllers.go`;
- an outbound call to a service or endpoint the architecture page does not list;
- controller RBAC in `charts/`, or the controller IAM role in `deploy/iam/`;
- how the controller authenticates to Google Cloud or Kubernetes, or how nodes are bootstrapped or enrolled;
- the release, signing or provenance pipeline.

Also flag a change that contradicts a page, such as removing a mitigation the threat model relies on, or adding a permission it assumes is absent. Name the trigger and the section to update. Do not flag refactors, bug fixes, new fields, tests or docs that leave these boundaries unchanged, and do not require detail the pages deliberately leave to the code, such as refresh intervals, tool inventories or full controller lists.

## MIGRATION.md entry for upgrade-visible behavior changes

[`MIGRATION.md`](../MIGRATION.md) tells operators what to check before upgrading. Expect a compact entry under `## Unreleased` in the same PR when a change alters what an operator can observe or must do after upgrading, even if no API field, chart value or flag changes:

- instance types, zones or offerings that are no longer offered, or are offered differently, and NodePools that can end up with none;
- changed defaults, reservations, labels, taints, tags, metadata or bootstrap output on new nodes;
- NodeClaims or nodes that now drift, are replaced, are not adopted or are no longer approved;
- new or changed IAM permissions, chart RBAC, settings, environment variables or feature gates;
- changed retry, caching, availability or error semantics that alter provisioning outcomes;
- changed image repositories, chart registries or release artifact names or locations that operators install from.

A good entry names the change and its trigger, who is affected, what to check or do before upgrading, whether existing nodes change, and says explicitly when no action is required. Keep it short and link to docs rather than repeating them. Look at existing `## Unreleased` entries as the pattern.

Flag a PR that makes such a change without an entry, ticks the `MIGRATION.md` checkbox without one, or adds an entry that only restates the PR or omits the affected group and the action. Name the observable change that needs the entry. Do not flag refactors, tests, docs-only changes, generated code, or bug fixes whose only effect is that documented behavior now works, and do not require an entry for changes already covered by one in the PR. Missing entries are medium severity; an entry that omits required operator action is also medium.

## Greptile rule hygiene

Rule text has one home: this file. In [`config.json`](config.json) a rule keeps only its `id`, `scope`, `severity` and a one or two sentence summary that points to the section here. [`files.json`](files.json) lists reference files with a short description. [`PULL_REQUEST_TEMPLATE.md`](../.github/PULL_REQUEST_TEMPLATE.md) states checklist items without repeating rule criteria.

When a PR changes any of these files, flag:

- triggers, criteria, exclusions or severities written in more than one of them, rather than in a section here with a pointer to it;
- rule text in `files.json` or the PR template, or a `config.json` rule that restates a section instead of pointing to it;
- a pointer to a section, file or rule that does not exist or was renamed;
- a rule that contradicts the document it protects or another rule, such as one requiring notes that the target file's introduction says it does not contain;
- a `scope` that omits paths the rule is about, or a severity that differs between the section and `config.json`.

Name the duplicated or conflicting statements and say which copy should stay. Do not ask to reword rules, and do not report duplication that the PR does not touch; existing overlap is cleaned up on its own.

