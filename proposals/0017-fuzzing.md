# Proposal: Fuzzing for Untrusted-Input Code

- **Status**: In Progress (phase 1 implemented by [#834](https://github.com/karpenter-gcp/karpenter-provider-gcp/pull/834))
- **Authors**: @dm3ch
- **Created**: 2026-12-07
- **Related Issues**: [#834](https://github.com/karpenter-gcp/karpenter-provider-gcp/pull/834)

---

## Summary

Add fuzzing to the project as a regular engineering practice for code that interprets input we do not control. The clearest case is CSR approval. The controller approves certificate signing requests whose content, a PEM-encoded request with a subject chosen by the requester, is crafted by a party that is not yet trusted, and the certificate it approves is a cluster credential. This path has already had a published security advisory ([GHSA-54c4-fghw-84cc](https://github.com/karpenter-gcp/karpenter-provider-gcp/security/advisories/GHSA-54c4-fghw-84cc)). A bug in code that reads that request is a privilege boundary bug, and it is the place where fuzzing is most clearly needed.

The same practice applies, with lower stakes, to other code that reads text it did not write: GCE and GKE metadata, `kube-env` and kubelet configuration, provider IDs, label strings, version strings and pricing data. A panic there restarts the one controller that every provisioning, consolidation and repair decision goes through.

Fuzzing finds these bugs by running the code on generated input and checking a property, instead of on the inputs its author thought of. This proposal introduces native Go fuzz targets that live next to the code, runs them on pull requests, and plans continuous fuzzing of `main` through a service for open source. Phase 1, fuzzing on pull requests, is implemented in [#834](https://github.com/karpenter-gcp/karpenter-provider-gcp/pull/834), with the CSR request parser as the first target. Continuous fuzzing is phase 2 and not started.

---

## Motivation

### Problem Statement

#### CSR approval: input from an untrusted party that decides who gets a cluster credential

Karpenter approves kubelet-client CSRs for its GCE nodes ([CSR approval security contract](../docs/security/csr-approval.md)). Approval is an authorization decision: it issues a kubelet client certificate, which is a node identity (`system:node:<name>` in `system:nodes`) with that node's privileges in the cluster. The request that asks for it is written by the requester. Its PEM and DER encoding, its signature, its subject (common name and organizations), its extensions and its alternative names are all under the requester's control, and the controller has to decide from them whether to approve.

Two things make this code different from the rest of the provider:

- **The input is attacker-shaped by design.** A requester can send anything the API server accepts as a CSR. The controller's own parsing and policy sit between that input and an approval: PEM decoding, certificate request parsing, signature check, then subject policy (allowed common name prefix, allowed organizations, no alternative names, at most one node pool and one instance organization). The standard library parses the bytes, but the decision that follows is ours.
- **A wrong answer is not a failed node. It is a credential.** A request the policy should refuse but accepts yields a certificate for an identity the requester should not have. A request that makes the controller panic or hang stops bootstrap approval for every node. This path has already needed a published advisory for approving without checking who the requester was. That bug was in the authorization of the requester, not in how the request is read, so a fuzz target would not have found it. It does show that this is a privilege boundary where mistakes have been made and cost real exposure, and that the checks on the request content are the part a hand-written test suite covers least completely.

The attested bootstrap work that builds on this adds more requester-controlled structures (TPM data and proofs), each with its own decoding and verification logic.

#### Other code that reads text from outside

Most of the provider takes input from its own types and API clients, and ordinary tests cover it well. A smaller part interprets text from outside:

- **Metadata and bootstrap.** `pkg/metadata` parses `kube-env` and kubelet configuration from source instance templates and kubelet arguments (`parseKubeEnv`, `parseSourceKubeletConfig`, `ParseSourceKubeletArgs`) and renders them back. The formats belong to GKE, change between GKE releases, and are only as well covered as the versions we have seen.
- **Identifiers and strings.** Provider IDs, compute resource URLs, image sources, label strings, GKE release and version strings, and pricing CSV are split and indexed by hand (`parseGCEProviderID`, `parseComputeResourceURL`, `parseImageSource`, `parseLabelString`, `parseGKERelease`, `ParseGKEVersion`, `parseCSV`).

A missing length check, an unexpected empty string or a surprising encoding turns into an index-out-of-range panic, a hang, an unbounded allocation or a wrong decision. A panic restarts the controller, and an input that keeps arriving keeps it restarting, so provisioning, consolidation and repair stop for the whole cluster. These are robustness bugs rather than privilege bugs, and they are the reason the practice is not limited to CSR.

### Why unit tests are not enough

Unit tests check the inputs their author imagined, and the author of a parser is the person least likely to imagine the input that breaks it. Reviewers see the same cases. Fuzzing explores the input space under coverage guidance, so it reaches branches that no hand-written case does, and it forces the target to state what must always hold. Properties that fit this code:

- arbitrary input never panics, hangs or allocates without bound;
- a rejected input yields no result;
- an accepted input satisfies the invariant the caller relies on, checked independently of the code under test;
- for parse and render pairs, rendering what was parsed does not lose or invent fields.

Go makes this cheap. Native fuzz targets need no dependency, run as ordinary unit tests over their seeds with `go test`, keep every crasher as a regression input under `testdata/fuzz`, and are accepted unchanged by continuous fuzzing services.

### Goals

- Make fuzzing a normal tool for code that interprets external input, with this proposal as the one description of what to fuzz and how, and `pkg/controllers/csr/fuzz_test.go` as the pattern. `CONTRIBUTING.md` (running fuzz tests) and `.greptile/rules.md` (review) carry only their own actionable parts and link here.
- Run every fuzz target on pull requests, so a crashing input fails the `Fuzz` check before merge.
- Fuzz `main` continuously, outside this repository's CI, through a service for open source that keeps the corpus and reports findings privately.
- Prioritise where a bug costs most: first code that decides whether to approve a request or trust a credential, which is where an untrusted party can obtain cluster privileges, then hand-written decoders, then code that reads formats owned by GKE or GCP.

### Non-Goals

- Fuzzing everything. Fuzz code that does its own interpretation of external input. Code behind Kubernetes or GCP client libraries, pure policy or state logic that table tests cover better, generated code and `vendor/` are out of scope.
- Targets for the candidates above in this proposal. Each is added in its own change when the code is touched or when it is assessed, and this proposal only sets the practice.
- Coverage targets or very long campaigns in pull requests.
- Scheduled fuzzing in this repository's GitHub Actions. A nightly job would publish crashes in public logs and artifacts before they are fixed, and keeps a corpus less well than a dedicated service.
- Replacing unit tests, `make vulncheck` or code review.

---

## Proposal

### Overview

| Phase | Scope                                                                                               | Status                                                                                  |
|-------|-----------------------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------|
| 1     | Fuzzing on pull requests with native Go fuzzing in GitHub Actions                                   | Implemented by [#834](https://github.com/karpenter-gcp/karpenter-provider-gcp/pull/834) |
| 2     | Continuous fuzzing of `main` for open source (OSS-Fuzz, or ClusterFuzzLite as an intermediate step) | Not started                                                                             |

### Design Details

#### Phase 1: pull request fuzzing

**What to fuzz.** Fuzzing is for code where a bug has a security consequence and the input is attacker-shaped; it is not requested everywhere. A change warrants a target when all three hold:

1. Untrusted bytes cross a trust boundary: the CSR `request` field and anything inside it (PEM, DER, JSON, TPM structures), signatures and proofs, or other data supplied by a requester, kubelet or VM.
2. The code has its own parsing or verification logic: hand-written decoding, length or bounds handling, multi-step verification, or policy applied after a standard-library parse.
3. A bug is a vulnerability: a panic, hang or unbounded allocation in the controller, or, more seriously, accepting what must be rejected. The [CNCF fuzzing handbook](https://tag-security.cncf.io/community/resources/security-fuzzing-handbook/fuzzing-handbook/) calls the second kind a logic bug: an authorization check that returns true for input it should refuse.

Priority follows impact: code that decides whether to approve a request or trust a credential, then hand-written decoders, then policy behind a standard-library parser. What is out of scope is listed under Non-Goals.

**Targets.** A target is a native Go fuzz function `FuzzXxx(f *testing.F)` in a `fuzz_test.go` or `*_fuzz_test.go` file next to the code. It is narrow, fast, deterministic and offline, has seeds for a valid input and its empty, truncated and corrupted forms, and asserts a property: arbitrary input never panics, a rejected input yields no result, and an accepted input satisfies what the caller relies on, checked independently of the code under test. When a signature or checksum gate stops mutated bytes from reaching the logic worth exploring, a second structure-aware target fuzzes the fields and signs or encodes the input itself. The first targets are `FuzzParseKubeletClientRequest` and `FuzzParseKubeletClientRequestFields` in `pkg/controllers/csr`, chosen because that code decides whether to approve a certificate for an untrusted requester.

**Make targets.** `make fuzz-targets` lists every target under `pkg/`. `make fuzz` explores each for `FUZZTIME` (15s by default, `FUZZTIME=0` skips). Go runs one fuzz target per package per invocation, so each target gets its own `go test`. Every target runs even if an earlier one fails, and `make fuzz` fails if it finds none. `FUZZTIME` is read as a shell variable, never spliced into shell syntax. `make presubmit` runs `make fuzz` in the local developer loop; `make ci` does not.

**Pull requests.** A separate `Fuzz` job in `ci.yaml` runs `make fuzz` with `FUZZTIME=20s` on pull requests, so it explores every target from its seeds and the inputs committed under `testdata/fuzz` without lengthening the "Lint and tests" job. It does not run on pushes to `main`, which run the seeds as unit tests in `make ut-test`. The job uses no Go build cache: `go test -fuzz` builds every dependency with fuzz instrumentation, so a cache from the other jobs would not match. The step has its own timeout inside the job's, so a timeout still fails the step rather than cancelling the job. If the step fails, the crasher Go wrote, if any, is uploaded as the `fuzz-crashers` artifact for 7 days, and the job summary explains how to reproduce it. There is no stored corpus: a run starts from the repository's seeds and regression inputs, so there is no cache for a pull request to poison or for `main` to lose.

**Review guidance.** `.greptile/rules.md` and `.greptile/config.json` apply the criteria above in review and set the severity of a missing target.

**Public logs.** The repository is public. Workflow logs and artifacts are publicly readable, and a crash in untrusted-input handling can be a vulnerability ([`SECURITY.md`](../SECURITY.md)). A crash found on a pull request is usually in that pull request's own change. Contributors should not amplify an unfixed crasher in public issues or pull requests, and should handle it as `SECURITY.md` describes.

#### Phase 2: continuous fuzzing of `main`

Pull request fuzzing runs for seconds per target. Deep, long-running exploration, and a corpus that grows over time, need a continuous fuzzing service. This repository does not schedule its own fuzzing. Two services fit native Go targets:

- [OSS-Fuzz](https://google.github.io/oss-fuzz/): Google's continuous fuzzing for open source. Projects need a significant user base or must be critical to global IT infrastructure, and the contact must be tied to a Google account ([acceptance criteria](https://google.github.io/oss-fuzz/getting-started/accepting-new-projects/)). It would run the existing targets on dedicated infrastructure, keep the corpus, and report to the project contacts privately instead of in public logs.
- [ClusterFuzzLite](https://google.github.io/clusterfuzzlite/): runs in the project's own GitHub Actions. It supports Go and offers pull request (code change) fuzzing, batch fuzzing and corpus pruning, and coverage reports. It is a step up without applying to an external program, but batch fuzzing runs in this repository's public Actions, so it needs the same care with findings as a scheduled job.

Both recognise native Go fuzz targets, and, as a side effect, so does the OpenSSF Scorecard Fuzzing check, so the targets written in phase 1 carry over without change. Phase 2 would add the build integration (a `build.sh` and `project.yaml`, or the ClusterFuzzLite workflow), a decision on who receives findings, and an application to OSS-Fuzz when the project meets the criteria. Whether to apply is a maintainer decision and is open below.

---

## Risks and Mitigations

| Risk                                                                                        | Likelihood | Impact | Mitigation                                                                                                                                                                                                                |
|---------------------------------------------------------------------------------------------|------------|--------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| A fuzz run finds a crash and fails an unrelated pull request                                | Low        | Medium | The `Fuzz` job runs 20s per target from seeds and committed inputs. Treat a failure as possibly pre-existing, commit the input as a regression case, and fix on `main` first.                                             |
| A crash found on a pull request is published in a public log or artifact before it is fixed | Low        | High   | The crash is usually in the pull request's own change. Triage privately as `SECURITY.md` describes and do not amplify in public issues. Continuous fuzzing of `main` runs outside the repository's public logs (phase 2). |
| CI time grows with the number of targets                                                    | Medium     | Low    | `FUZZTIME` is per target and bounded. Lower it for pull requests as targets are added.                                                                                                                                    |
| Pull request runs find only shallow bugs, as there is no accumulated corpus                 | Medium     | Medium | Seeds and committed regression inputs are the starting point. Phase 2 provides the deep, long-running exploration.                                                                                                        |
| Targets are added where fuzzing has no security payoff                                      | Medium     | Low    | Review guidance limits targets to untrusted-input code.                                                                                                                                                                   |

---

## Test Plan

### Unit Tests

- `go test` runs every fuzz seed as an ordinary unit test, so seeds and committed `testdata/fuzz` crashers are regression tests in `make ut-test`.

### E2E / Integration Tests

N/A. Fuzz targets are offline and run below any cloud or Kubernetes boundary.

---

## Acceptance Criteria

The proposal is implemented when:

- [X] Every Go fuzz target under `pkg/` runs in the `Fuzz` job on pull requests, and a crash fails that check.
- [ ] `Fuzz` is a required status check in the `main` branch ruleset, so a crash blocks merging. Done by a maintainer after #834 merges.
- [X] `CONTRIBUTING.md` and the review rules say what to fuzz and how.
- [ ] `main` is fuzzed continuously, and a crash is reported only privately, with no public failure text or input.
- [ ] A decision on continuous fuzzing for open source is made, and implemented or declined with reasons.

---

## Implementation Phases

See [Overview](#overview). Phase 1 is [#834](https://github.com/karpenter-gcp/karpenter-provider-gcp/pull/834). Phase 2 gets its own pull requests, and this proposal moves to `Implemented` when it is done or declined.

---

## Alternatives Considered

### Run a nightly fuzzing workflow in this repository

An earlier version of #834 explored each target for 5m nightly on `main`, kept the corpus in the Actions cache and uploaded crashers as an artifact. It was dropped: a crash on `main` would appear in public logs and artifacts before it is fixed, making it safe needs a private-reporting tool to be built and maintained, and a continuous fuzzing service does the same job with more compute and private reports.

### Run only after merge, not on pull requests

A pull request that introduces a crash would merge first and be found later. Running a short pass in the `Fuzz` check finds it before merge, at the cost of 20s per target.

### Apply to OSS-Fuzz now

OSS-Fuzz has the most compute and the best private reporting, but it has acceptance criteria and a build integration to maintain. Native Go fuzzing in Actions gets the targets and the guidance in place first, and the targets carry over later.

### A third-party fuzzing tool or a non-native engine

Native Go fuzzing needs no dependency, runs `go test`-style, and keeps seeds and regression inputs in the standard `testdata/fuzz` layout. Both OSS-Fuzz and ClusterFuzzLite accept it.

---

## Future Direction

- Targets for the candidate code listed in the problem statement, starting with the metadata parse and render pair.
- Targets for the TPM and attestation verification code as it lands in the CSR approval work.
- Structure-aware targets where a signature or checksum gate stops mutated bytes.

---

## Open Questions

1. **Apply to OSS-Fuzz, or start with ClusterFuzzLite?** Open. Depends on whether the project meets the OSS-Fuzz acceptance criteria and who would receive findings.
2. **Who receives private findings?** Open. Needs maintainers with access to private reports, as `SECURITY.md` requires of responders.
3. **Per-target `FUZZTIME` for pull requests?** Open. One value for every target is simple. Revisit when a target needs more than 20s.

---

## References

- [Go fuzzing](https://go.dev/doc/security/fuzz/): target requirements, seed corpus, `testdata/fuzz` regression files.
- [CNCF TAG Security fuzzing handbook](https://tag-security.cncf.io/community/resources/security-fuzzing-handbook/fuzzing-handbook/): panic versus logic bugs, structured Go fuzzing, continuous fuzzing and crash management.
- [OSS-Fuzz ideal integration](https://google.github.io/oss-fuzz/advanced-topics/ideal-integration/) and [what makes a good fuzz target](https://github.com/google/fuzzing/blob/master/docs/good-fuzz-target.md): targets live with the code and run in regression testing; narrow, fast, deterministic targets.
- [OpenSSF Scorecard Fuzzing check](https://github.com/ossf/scorecard/blob/main/docs/checks.md#fuzzing) and the [OpenSSF Best Practices criteria](https://github.com/ossf/best-practices-badge/blob/main/docs/criteria.md) (dynamic analysis): what the project is measured against.
