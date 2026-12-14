# Support

## Getting help

- **Questions and usage help:** ask in the [Slack channel](https://kubernetes.slack.com/archives/C0B20K4KWP8) or [open an issue](https://github.com/karpenter-gcp/karpenter-provider-gcp/issues/new/choose) with the support template. Check [Troubleshooting](docs/troubleshooting.md) first.
- **Bugs and feature requests:** open a [GitHub issue](https://github.com/karpenter-gcp/karpenter-provider-gcp/issues/new/choose) using the matching template.
- **Security vulnerabilities:** report them privately as described in [SECURITY.md](SECURITY.md), never in a public issue.
- **Commercial support:** [CloudPilot AI](https://www.cloudpilot.ai/en/contact/) offers production support. It is separate from the community support described here.

Community support is best effort, with no response-time commitment. Security reports follow the timeframes in [SECURITY.md](SECURITY.md).

## Supported releases

The project follows [Semantic Versioning](https://semver.org/) and is pre-1.0, so a minor release can include breaking changes. [MIGRATION.md](MIGRATION.md) documents them for each release. Minor releases (`vX.Y.0`) are published about monthly, and patch releases (`vX.Y.Z`) as needed; see the [release process](RELEASE.md#cadence).

Following the regular (non-LTS) releases of [Karpenter's AWS provider](https://github.com/aws/karpenter-provider-aws/blob/main/SUPPORT.md#release-types), the project supports **only the latest minor release line**. It has no long-term-support releases:

| Release                                                           | Status                                                                      | Receives                                              |
|-------------------------------------------------------------------|-----------------------------------------------------------------------------|-------------------------------------------------------|
| Newest patch of the latest minor line (`vX.Y.*`)                  | Supported                                                                   | Critical bug fixes and security fixes, in new patches |
| Any earlier minor line                                            | End of life from the day the next minor release (`vX.(Y+1).0`) is published | Nothing                                               |
| Release candidates (`-rc`), `main` and `sha-*` development images | Not supported; not for production                                           | Nothing                                               |

A minor line is therefore supported from the publication of `vX.Y.0` until `vX.(Y+1).0` is published, which is about a month at the usual cadence. The date depends on when the maintainers have changes to ship, so it is not fixed in advance.

Each supported release covers the controller image and both Helm charts (`karpenter` and `karpenter-crd`) published under the same version.

Feature work, performance changes and documentation fixes ship only in new minor releases. Only critical bug fixes and security fixes are cherry-picked to the release branch of the latest minor line.

## Security updates

Security fixes are published as a patch release of the latest minor line, together with a [GitHub Security Advisory](https://github.com/karpenter-gcp/karpenter-provider-gcp/security/advisories) that lists the affected and fixed versions.

A release stops receiving security updates when the next minor release is published. If you run an earlier line, upgrade to the latest minor release by following the [upgrade guide](docs/getting-started/upgrading.md) and the [migration notes](MIGRATION.md). For a critical vulnerability, maintainers may at their discretion also publish a fix for an end-of-life line, but the project does not commit to that.

To check that a release you install is the one the project published, see [Verify release artifacts](docs/getting-started/installation.md#verify-release-artifacts-optional).
