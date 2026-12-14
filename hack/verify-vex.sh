#!/usr/bin/env bash
# verify-vex.sh — Checks that every OpenVEX document under vex/ is well formed:
# the required document and statement fields are present, statuses and
# justifications use the OpenVEX v0.2.0 vocabulary, and each not_affected
# statement explains why. Needs jq. Usage: hack/verify-vex.sh [file ...]
set -euo pipefail

command -v jq >/dev/null 2>&1 || {
  echo "jq not found — install it from https://jqlang.org/download/" >&2
  exit 1
}

cd "$(dirname "${BASH_SOURCE[0]}")/.."

if [ "$#" -gt 0 ]; then
  files=("$@")
else
  files=(vex/*.openvex.json)
fi

read -r -d '' FILTER <<'JQ' || true
def text: type == "string" and length > 0;
.["@context"] == "https://openvex.dev/ns/v0.2.0"
and (.["@id"] | text)
and (.author | text)
and (.timestamp | text and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T"))
and (.version | type == "number" and . >= 1 and . == floor)
and (.statements | type == "array")
and all(.statements[];
  (.vulnerability.name | text)
  and (.products | type == "array" and length > 0 and all(.[]; .["@id"] | text))
  and (.status | IN("not_affected", "affected", "fixed", "under_investigation"))
  and (if .status == "not_affected"
       then (.justification | IN("component_not_present", "vulnerable_code_not_present", "vulnerable_code_not_in_execute_path", "vulnerable_code_cannot_be_controlled_by_adversary", "inline_mitigations_already_exist"))
            and (.impact_statement | text)
       else true end)
  and (if .status == "affected" then (.action_statement | text) else true end))
JQ

status=0
for f in "${files[@]}"; do
  if [ ! -f "$f" ]; then
    echo "no such OpenVEX document: $f" >&2
    status=1
  elif ! jq -e "$FILTER" "$f" >/dev/null; then
    echo "invalid OpenVEX document: $f (see docs/security/vulnerability-management.md#vex)" >&2
    status=1
  else
    echo "ok: $f"
  fi
done
exit "$status"
