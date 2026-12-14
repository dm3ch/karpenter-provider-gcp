# Secrets and credentials management

This page is the project's policy for the secrets and credentials it uses to build, sign, release and maintain Karpenter GCP: how they are stored, who can use them, and when they are rotated. It covers the project's own infrastructure. For the credentials a Karpenter installation uses in your cluster, see [Operators](#operators).

Report a leaked project secret, or any weakness in this policy, as a vulnerability under [SECURITY.md](../../SECURITY.md).

## Principles

- **Prefer no secret.** Use short-lived, automatically issued credentials: the per-job `GITHUB_TOKEN`, keyless [Sigstore](https://www.sigstore.dev/) signing with the workflow's OIDC identity, and GitHub build-provenance attestations. Add a long-lived secret only when no keyless option exists, and replace it when one appears.
- **Never in the repository.** Do not commit secrets or put them in issues, pull requests, logs or build artifacts. `.gitignore` excludes `.env` and `*-key.json`, GitHub secret scanning and push protection are enabled on the repository, and the required `zizmor` check flags workflow patterns that expose credentials, such as checkout credentials persisted on disk.
- **Least privilege.** Give each secret to the smallest set of jobs that needs it, with the narrowest scopes. Workflows default to read-only permissions and grant extra scopes per job.
- **None for untrusted code.** Workflows that run on fork pull requests receive no secrets. The one `pull_request_target` workflow only manages labels and never checks out or runs pull-request code.

## Inventory

Every secret that a workflow uses is listed here. A pull request that adds, removes or changes the use of a secret must update this table.

| Secret or variable                                                                                 | Purpose                                                                                                                       | Where it lives and who can use it                                                                                                                                         |
|----------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `GITHUB_TOKEN`                                                                                     | Repository access of each workflow run, including the GHCR push of release images and attaching the VEX document to a release | Issued per job and expires with it. The default is read-only; each job declares what it adds.                                                                             |
| `HELM_SIGNING_KEY_BASE64`, `HELM_SIGNING_KEY_PASSPHRASE` (secrets), `HELM_SIGNING_KEY_FINGERPRINT` | Sign the Helm charts of a release (OpenPGP provenance)                                                                        | Environment `helm-release`. Deployments are restricted to version tags matching `v[0-9]*.[0-9]*.[0-9]*`, and the release workflow's `package-chart` job is the only user. |
| `AUTOMATION_APP_PRIVATE_KEY` (secret), `AUTOMATION_APP_CLIENT_ID` (variable)                       | Private key of the organization's automation GitHub App                                                                       | Repository secret. Jobs exchange it for a short-lived installation token that has only the scopes that job needs, to open maintenance pull requests and mirror approvals. |
| `GCP_PRICING_SA_KEY` (secret), `GCP_PRICING_PROJECT` (variable)                                    | Service account key for the pricing refresh that reads Google Cloud Billing data                                              | Repository secret, used only by the `pricing` job of the Maintenance workflow.                                                                                            |

Release image signatures need no stored secret. The Cosign certificate identity is the release workflow at the release tag, and its OIDC issuer is GitHub Actions. The [installation guide](../getting-started/installation.md#verify-release-artifacts-optional) shows how to verify it.

Maintainers also use personal credentials, such as a Google Cloud identity and, where applicable, a service account key, to run end-to-end tests against a real GKE cluster. They stay on the maintainer's machine, follow the rules below, and are never added to the repository or a workflow.

## Storing

- Store secrets only as GitHub encrypted secrets, scoped to an [environment](https://docs.github.com/en/actions/managing-workflow-runs-and-deployments/managing-deployments/managing-environments-for-deployment) with a deployment branch or tag policy when a secret is only needed for releases.
- Pass a secret to a step through an environment variable or an action input. Do not interpolate it into a script, print it or enable shell tracing around it.
- Remove copies a job creates, such as an exported signing keyring, before the job ends. The release workflow does this.
- Keep the maintainers' local credentials in a secret store or an ignored file outside the repository and its worktrees. Do not paste them into issues, pull requests, chat or an AI assistant's context.

## Access

- Only maintainers with repository administration rights can read or change secrets, environments and their policies. GitHub does not show a secret's value after it is saved.
- Maintainers are granted such rights, and lose them, as [GOVERNANCE.md](../../GOVERNANCE.md#joining-and-leaving) describes. Maintainers must keep two-factor authentication enabled; GitHub requires it for code contributors.
- Signing happens only in the release workflow, which runs for a `vX.Y.Z` tag. Changes to that workflow reach `main` through a pull request with a code-owner review, and the tag ruleset blocks deleting or moving release tags and requires signed tags.
- Maintainers review who has access to each secret in the [annual review](#review) and when roles change.

## Rotating

Rotate a secret with a new value, update every place that uses it, then revoke the old value.

- **Immediately** when a secret may have been exposed, such as a leak in a log, commit, artifact or screenshot, a bypassed push-protection prompt, or a compromised maintainer account or device.
- **Immediately** when a person who could read a secret, or use it outside its workflow, leaves the maintainer team or loses that access.
- **At least every 12 months**, as part of the [annual review](#review), for every long-lived secret in the [inventory](#inventory): the GitHub App private key, the pricing service account key, and the chart signing key's passphrase. Rotating the passphrase is not enough after an exposure; replace the key itself.
- **Chart signing key:** replacing the key means publishing the new public key and fingerprint in the [installation guide](../getting-started/installation.md#verify-release-artifacts-optional) and `HELM_SIGNING_KEY_FINGERPRINT` before the next release. Keep the previous public key available so users can still verify earlier releases, and state which releases each key signed.

If a secret has been exposed:

1. **Revoke or disable it first**, then rotate it. Removing a secret from git history does not make it safe again.
2. **Check what it could do**: review the provider's audit logs, and the release and workflow history, for use that the project did not make.
3. **Act on the findings.** If a signing key may have signed something it should not have, or an artifact may be tampered with, handle it as a vulnerability under [SECURITY.md](../../SECURITY.md): publish an advisory, revoke the key and, if needed, release fixed artifacts.

## Review

Maintainers review this inventory and who can access each secret at least once a year and whenever a maintainer joins or leaves. The review confirms that:

- every secret is still needed, and each listed use is still the only use;
- access, environment policies and secret scopes are still minimal;
- long-lived secrets were rotated in the past 12 months, or are scheduled for rotation, and have a keyless replacement where one now exists. Moving the pricing job from a service account key to [Workload Identity Federation](https://github.com/google-github-actions/auth#preferred-direct-workload-identity-federation) is the next such replacement.

## Operators

Karpenter needs a Google Cloud identity in your cluster. The [installation guide](../getting-started/installation.md) recommends [Workload Identity](https://cloud.google.com/kubernetes-engine/docs/concepts/workload-identity), which stores no key in the cluster. The Helm chart's `credentials.enabled` value (default `true`) instead reads a service account key from a Kubernetes Secret; set it to `false` to rely on Workload Identity or instance metadata. If you use a key, create it with only the [documented permissions](https://github.com/karpenter-gcp/karpenter-provider-gcp/blob/main/deploy/iam/karpenter-controller-role.yaml), restrict who can read the Secret, and rotate it on your own schedule. The [threat model](threat-model.md) assesses this risk.
