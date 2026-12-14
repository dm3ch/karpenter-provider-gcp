# Release Process

## Signing environment

The chart release job uses the `helm-release` environment. It requires the `HELM_SIGNING_KEY_BASE64` and `HELM_SIGNING_KEY_PASSPHRASE` environment secrets and the `HELM_SIGNING_KEY_FINGERPRINT` environment variable. Restrict deployments to the `main` branch and version tags matching `v[0-9]*.[0-9]*.[0-9]*`. Configure this environment before publishing a release; GitHub cannot recover secret values from the retired `github-pages` environment.

## Cadence

- **Minor versions** (`vX.Y.0`): released monthly, targeting the first week, when there are changes to ship.
- **Patch versions** (`vX.Y.Z`): released as needed for critical bug fixes, cherry-picked onto the active release branch.

## Code Freeze

One week before a minor release:

- No new features are reviewed or merged.
- Only release-critical bug fixes and stabilization PRs are accepted.

---

## Minor Release

### 1. Verify readiness

```bash
git fetch origin && git checkout main && git reset --hard origin/main
```

- Confirm `MaxK8sVersion` in `pkg/providers/version/version.go` reflects the latest supported GKE version.
- When raising `MaxK8sVersion`, check the [GKE release notes](https://docs.cloud.google.com/kubernetes-engine/docs/release-notes) for a documented change of the default Ubuntu release on the new minor. If there is one, add a row to `ubuntuDefaults` in `pkg/providers/imagefamily/ubuntu.go` and mark it as the fallback. Then raise `ubuntuDefaultVerifiedMinor` to the new minor; a unit test fails until it is at least the `MaxK8sVersion` minor. Do not guess: GKE publishes no machine-readable default, so if the notes are silent the documented rule stands, and the per-patch images in `gke-ubuntu-node-images` can serve as a cross-check (see proposal 0014).

### 2. Update release artefacts and run e2e

Edit `MIGRATION.md`:

- Move items from the `Unreleased` section into a new `vX.Y.0` section.
- Leave an empty `Unreleased` section at the top.

Open a *"chore: prepare vX.Y.0 release"* PR and add the `release-prep` label (excludes it from the auto-generated changelog). Then run the full e2e suite — the PR only touches docs, so this validates the release candidate code before the merge commit is tagged:

```bash
make e2e-deploy E2E_PROJECT_ID=<PROJECT_ID> E2E_SA_PATH=<SA_KEY> E2E_LOCATION=<ZONE> E2E_REGION=<REGION>
make e2e-tests  E2E_PROJECT_ID=<PROJECT_ID> E2E_SA_PATH=<SA_KEY> E2E_LOCATION=<ZONE> E2E_REGION=<REGION>
```

All specs must pass before merging. Once green, get the PR reviewed and merged into `main`.

### 3. Create release branch and tag

No release is tagged while a blocking vulnerability finding is open, as the [vulnerability management policy](docs/security/vulnerability-management.md#before-a-release) requires. After the release PR is merged, fetch latest `main` and create the branch and tag. Take the commit from the merged release PR (`<N>`), because `main` can move past it if other PRs merge:

```bash
git fetch origin

# Capture the exact commit SHA — never rely on HEAD when tagging
COMMIT=$(gh pr view <N> --repo karpenter-gcp/karpenter-provider-gcp --json mergeCommit --jq .mergeCommit.oid)
echo "Tagging commit: $COMMIT"

# Fails if COMMIT is not on main
git merge-base --is-ancestor "$COMMIT" origin/main

# Create and push the release branch (pattern: release-X.Y, never release-X.Y.Z)
git push origin "$COMMIT:refs/heads/release-X.Y"

# Run the Security workflow on the release branch, with current vulnerability data, and wait for it.
# Do not tag unless it succeeds: fix or declare findings first (docs/security/vulnerability-management.md).
gh workflow run security.yaml --repo karpenter-gcp/karpenter-provider-gcp --ref release-X.Y
sleep 15
RUN=$(gh run list --repo karpenter-gcp/karpenter-provider-gcp --workflow security.yaml \
  --event workflow_dispatch --commit "$COMMIT" --limit 1 --json databaseId --jq '.[0].databaseId')
gh run watch "$RUN" --repo karpenter-gcp/karpenter-provider-gcp --exit-status

# Create a signed tag on the explicit SHA
git tag -s vX.Y.0 "$COMMIT" -m "Release vX.Y.0"

# Verify the tag object points to the right commit before pushing
git cat-file -p vX.Y.0 | head -3

git push origin vX.Y.0
```

### 4. Wait for builds and verify published artefacts

The tag push starts the [release workflow](.github/workflows/release.yaml), which publishes the controller image and Helm charts independently of the GitHub release. For signature verification, use the workflow path in the release tag: copying an artifact to GHCR does not change its original signing identity. Before creating or publishing the GitHub release:

- Confirm the workflow run is for the exact signed tag and release commit.
- Wait for both `image-publish` and `package-chart` to complete successfully. Stop on failure; do not overwrite the tag or automatically rerun publication.
- The image job pushes `vX.Y.0` to GHCR before it signs and attests the image, so a failure in a later step leaves an unsigned tag. If `Publish image` fails after the push because of a transient Sigstore error (for example, a Rekor `createLogEntryConflict` 409 whose existing entry is the same run's own signature), a maintainer may rerun only the `Publish image` job once. Chart recovery stays the separate path in the next bullet.

  ```bash
  JOB_ID=$(gh run view <run-id> --json jobs --jq '.jobs[] | select(.name == "Publish image") | .databaseId')
  gh run rerun <run-id> --job "$JOB_ID"
  ```

  Then confirm that `vX.Y.0` still resolves to the same digest and verify the signature and build provenance below. Stop if the rerun fails.
- The chart job stops if either chart version is already published or either package cannot be listed. After partial publication, recover only the missing chart from the original attempt's retained `release-charts` artifact for the exact tag and commit. Verify the original archive/provenance and byte-for-byte agreement of its counterpart with the already-published chart before recovery. If that artifact has expired or is unavailable, stop rather than rebuild, re-sign or overwrite a published version.
- Verify that the published image and both charts are available, then verify their signatures and build provenance using the commands below. Workflow success alone is not sufficient evidence of artifact availability or successful client-side verification.

```bash
RELEASE_VERSION=X.Y.0

# Test anonymous access with empty registry credentials (no deployment).
VERIFY_DIR=$(mktemp -d)
(
  export DOCKER_CONFIG="$VERIFY_DIR/docker"
  export HELM_REGISTRY_CONFIG="$VERIFY_DIR/helm-registry.json"
  mkdir -p "$DOCKER_CONFIG"
  # Explicit empty entries prevent Podman fallback and native-helper auto-detection.
  printf '%s\n' '{"auths":{"ghcr.io":{}}}' > "$DOCKER_CONFIG/config.json"
  cp "$DOCKER_CONFIG/config.json" "$HELM_REGISTRY_CONFIG"
  crane manifest "ghcr.io/karpenter-gcp/karpenter-provider-gcp:v${RELEASE_VERSION}" | jq -r '.mediaType'
  helm pull oci://ghcr.io/karpenter-gcp/karpenter-provider-gcp/charts/karpenter \
    --version "$RELEASE_VERSION" --destination "$VERIFY_DIR"
  helm pull oci://ghcr.io/karpenter-gcp/karpenter-provider-gcp/charts/karpenter-crd \
    --version "$RELEASE_VERSION" --destination "$VERIFY_DIR"
)
rm -rf "$VERIFY_DIR"
```

Also confirm the new version appears on Artifact Hub for both the [controller](https://artifacthub.io/packages/helm/karpenter-provider-gcp/karpenter) and [CRDs](https://artifacthub.io/packages/helm/karpenter-provider-gcp-crd/karpenter-crd), under the [karpenter-gcp organization](https://artifacthub.io/packages/search?org=karpenter-gcp). Check that the CRD package page lists the CRDs shipped in the release, each with its kind and version. Artifact Hub can take about an hour after publication to index a new version. This does not block creating the draft in step 5.

> **Check signatures:** Run the commands in [Verify release artifacts](docs/getting-started/installation.md#verify-release-artifacts-optional) with `VERSION=vX.Y.0` (note the leading `v`). This confirms that users can verify the published image signature, chart signatures, and build provenance. Fix any availability, signature, or provenance failure before proceeding to the GitHub release draft or publication. Confirm both the `karpenter` and `karpenter-crd` OCI charts, including anonymous access with supported Helm 3/4 clients.

### 5. Create GitHub release

```bash
# Create a draft with auto-generated changelog and migration note prepended.
# --notes and --generate-notes are mutually exclusive, so generate the body
# via the API in a subshell and pass the combined text directly.
gh release create vX.Y.0 \
  --repo karpenter-gcp/karpenter-provider-gcp \
  --title "vX.Y.0" \
  --notes "For the full migration guide see [MIGRATION.md](https://github.com/karpenter-gcp/karpenter-provider-gcp/blob/vX.Y.0/MIGRATION.md).

$(gh api repos/karpenter-gcp/karpenter-provider-gcp/releases/generate-notes \
    --method POST \
    --field tag_name="vX.Y.0" \
    --field previous_tag_name="vA.B.C" \
    --field target_commitish="main" \
    --jq '.body')" \
  --draft
```

Set `previous_tag_name` to the latest published release tag. This is often a patch tag on the previous release branch, for example `v0.8.3` for `v0.9.0`.

> `.github/release.yml` controls changelog categories and excludes `release-prep`-labelled PRs automatically.

Review the draft at `https://github.com/karpenter-gcp/karpenter-provider-gcp/releases`, then publish:

```bash
gh release edit vX.Y.0 --repo karpenter-gcp/karpenter-provider-gcp --draft=false
```

Publishing starts the [VEX workflow](.github/workflows/vex.yaml), which attaches `karpenter-provider-gcp-vX.Y.0.openvex.json` to the release. It needs the published image, so publish the release only after step 4 succeeded. Confirm that the run succeeded and the asset is present, and verify its attestation:

```bash
DIR=$(mktemp -d)
gh release download vX.Y.0 --repo karpenter-gcp/karpenter-provider-gcp \
  --pattern '*.openvex.json' --dir "$DIR"
gh attestation verify "$DIR/karpenter-provider-gcp-vX.Y.0.openvex.json" --repo karpenter-gcp/karpenter-provider-gcp
```

If the run failed, fix the cause and start it again from the Actions tab (`VEX`, **Run workflow**, tag `vX.Y.0`).

### 6. Validate on the e2e cluster

Install the published chart and run e2e from the release branch (tests must match the released code):

```bash
git checkout --detach vX.Y.0

make e2e-deploy \
  RELEASE_VERSION=X.Y.0 \
  E2E_PROJECT_ID=<PROJECT_ID> \
  E2E_SA_PATH=<SA_KEY> \
  E2E_LOCATION=<ZONE>

make e2e-tests \
  RELEASE_VERSION=X.Y.0 \
  E2E_PROJECT_ID=<PROJECT_ID> \
  E2E_SA_PATH=<SA_KEY> \
  E2E_LOCATION=<ZONE> \
  E2E_REGION=<REGION>
```

`RELEASE_VERSION` switches `make e2e-deploy` into published-chart mode — it installs the selected version from GHCR OCI and selects the GHCR controller image repository, with no local image build. `make e2e-tests` needs the same `RELEASE_VERSION`; without it, the runner expects an `e2e-<commit>` controller image and fails. The same source is used for all release versions. All specs must pass before announcing.

### 7. Announce

Post a release announcement to **#karpenter-gcp** on [Kubernetes Slack](https://kubernetes.slack.com).

---

## Patch Release

1. Create a branch off the relevant release branch and cherry-pick the fix:

   ```bash
   git fetch origin
   git checkout -b fix/<short-description> origin/release-X.Y

   # Always cherry-pick the squash/merge commit from main (not individual PR commits)
   MERGE_SHA=$(gh pr view <N> --repo karpenter-gcp/karpenter-provider-gcp --json mergeCommit --jq '.mergeCommit.oid')
   git cherry-pick -m 1 "$MERGE_SHA"

   git push https://github.com/karpenter-gcp/karpenter-provider-gcp.git fix/<short-description>
   ```

2. Open a PR targeting `release-X.Y` (not `main`), get it reviewed and merged.

3. Tag the tip of `release-X.Y` and push:

   ```bash
   git fetch origin

   # Capture the exact commit SHA — never rely on HEAD when tagging
   COMMIT=$(git rev-parse origin/release-X.Y)
   echo "Tagging commit: $COMMIT"

   # Run the Security workflow on the release branch, with current vulnerability data, and wait for it.
   # Do not tag unless it succeeds: fix or declare findings first (docs/security/vulnerability-management.md).
   gh workflow run security.yaml --repo karpenter-gcp/karpenter-provider-gcp --ref release-X.Y
   sleep 15
   RUN=$(gh run list --repo karpenter-gcp/karpenter-provider-gcp --workflow security.yaml \
     --event workflow_dispatch --commit "$COMMIT" --limit 1 --json databaseId --jq '.[0].databaseId')
   gh run watch "$RUN" --repo karpenter-gcp/karpenter-provider-gcp --exit-status

   # Create a signed tag on the explicit SHA
   git tag -s vX.Y.Z "$COMMIT" -m "Release vX.Y.Z"

   # Verify the tag object points to the right commit before pushing
   git cat-file -p vX.Y.Z | head -3

   git push https://github.com/karpenter-gcp/karpenter-provider-gcp.git vX.Y.Z
   ```

4. Follow step 4 of the minor release process to wait for the tag-triggered builds and verify published artifacts, signatures, and provenance, substituting `X.Y.Z` for the version. Only after verification succeeds, create the GitHub release draft. Note: `target_commitish` must point to `release-X.Y`, not `main`:

   ```bash
   gh release create vX.Y.Z \
     --repo karpenter-gcp/karpenter-provider-gcp \
     --title "vX.Y.Z" \
     --notes "For the full migration guide see [MIGRATION.md](https://github.com/karpenter-gcp/karpenter-provider-gcp/blob/vX.Y.Z/MIGRATION.md).

   $(gh api repos/karpenter-gcp/karpenter-provider-gcp/releases/generate-notes \
       --method POST \
       --field tag_name="vX.Y.Z" \
       --field previous_tag_name="vX.Y.prev" \
       --field target_commitish="release-X.Y" \
       --jq '.body')" \
     --draft
   ```

5. Follow steps 5–7 of the minor release process above, substituting `X.Y.Z` for the patch version. For step 5, review and publish the draft created above rather than creating another release. Then validate the published release with:

   ```bash
   git checkout --detach vX.Y.Z

   make e2e-deploy \
     RELEASE_VERSION=X.Y.Z \
     E2E_PROJECT_ID=<PROJECT_ID> \
     E2E_SA_PATH=<SA_KEY> \
     E2E_LOCATION=<ZONE>

   make e2e-tests \
     RELEASE_VERSION=X.Y.Z \
     E2E_PROJECT_ID=<PROJECT_ID> \
     E2E_SA_PATH=<SA_KEY> \
     E2E_LOCATION=<ZONE> \
     E2E_REGION=<REGION>
   ```
