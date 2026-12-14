#!/usr/bin/env bash
# generate-vex.sh — Writes the OpenVEX document of one release from the
# templates in .openvex/templates/. Every template statement applies to every
# release; the generated statements name the exact released image, so that
# scanners can match them to it. Needs jq.
#
# Usage: hack/generate-vex.sh <release-tag> <image-digest> <output-file>
#   hack/generate-vex.sh v0.9.1 sha256:<64 hex digits> karpenter-provider-gcp.openvex.json
#
# Optional:
#   IMAGE_REPOSITORY  image repository (default: ghcr.io/karpenter-gcp/karpenter-provider-gcp)
#   SOURCE_DATE_EPOCH document timestamp in UNIX time (default: now)
set -euo pipefail

command -v jq >/dev/null 2>&1 || {
  echo "jq not found — install it from https://jqlang.org/download/" >&2
  exit 1
}

if [ "$#" -ne 3 ]; then
  echo "usage: $0 <release-tag> <image-digest> <output-file>" >&2
  exit 2
fi
tag=$1
digest=$2
out=$3

[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || {
  echo "invalid release tag: $tag" >&2
  exit 2
}
[[ "$digest" =~ ^sha256:[a-f0-9]{64}$ ]] || {
  echo "invalid image digest: $digest" >&2
  exit 2
}

repository=${IMAGE_REPOSITORY:-ghcr.io/karpenter-gcp/karpenter-provider-gcp}
[[ "$repository" =~ ^[a-z0-9./_-]+$ ]] || {
  echo "invalid image repository: $repository" >&2
  exit 2
}

cd "$(dirname "${BASH_SOURCE[0]}")/.."
templates=(.openvex/templates/*.json)
[ -f "${templates[0]}" ] || {
  echo "no OpenVEX templates in .openvex/templates" >&2
  exit 1
}

if [ -n "${SOURCE_DATE_EPOCH:-}" ]; then
  [[ "$SOURCE_DATE_EPOCH" =~ ^[0-9]+$ ]] || {
    echo "SOURCE_DATE_EPOCH must be UNIX time" >&2
    exit 2
  }
  now=$(date -u -d "@$SOURCE_DATE_EPOCH" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -r "$SOURCE_DATE_EPOCH" +%Y-%m-%dT%H:%M:%SZ)
else
  now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
fi

# purl: the repository's slashes and the digest's colon are percent-encoded.
purl="pkg:oci/${repository##*/}@sha256%3A${digest#sha256:}?repository_url=${repository//\//%2F}"

jq -s \
  --arg tag "$tag" --arg purl "$purl" --arg sha "${digest#sha256:}" --arg now "$now" '
  {
    "@context": "https://openvex.dev/ns/v0.2.0",
    "@id": "https://github.com/karpenter-gcp/karpenter-provider-gcp/releases/download/\($tag)/karpenter-provider-gcp-\($tag).openvex.json",
    "author": .[0].author,
    "role": .[0].role,
    "timestamp": $now,
    "last_updated": $now,
    "version": 1,
    "tooling": "hack/generate-vex.sh from .openvex/templates at the release tag",
    "statements": [
      .[].statements[]
      | .products = [
          {
            "@id": $purl,
            "identifiers": {"purl": $purl},
            "hashes": {"sha-256": $sha},
            "subcomponents": ([.products[].subcomponents[]?] | unique)
          }
        ]
    ]
  }' "${templates[@]}" > "$out"
