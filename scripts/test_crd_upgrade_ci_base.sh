#!/usr/bin/env bash
# Copyright 2026 attune Authors
# SPDX-License-Identifier: Apache-2.0
#
# Lock the CRD upgrade step so merge_group and workflow_dispatch run it.

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CI="${ROOT}/.github/workflows/ci.yaml"

fail() {
  echo "FAIL: $*"
  echo "DONE: ok=false"
  exit 1
}

echo "PLAN: lock CRD upgrade base selection"

[[ -f "$CI" ]] || fail "missing ${CI}"
if grep -n "if: github.base_ref != ''" "$CI"; then
  fail "CRD upgrade step still skips when github.base_ref is empty"
fi

slice="$(awk '
  /name: Check CRD upgrade safety/ {p=1}
  p {print}
  p && /^      - name: / && !/Check CRD upgrade safety/ {exit}
  p && /^  [a-zA-Z0-9-]+:/ && !/^      / {exit}
' "$CI")"
[[ -n "$slice" ]] || fail "Check CRD upgrade safety step not found"

need() {
  if ! grep -q -F -e "$1" <<< "$slice"; then
    fail "CRD upgrade step missing: $1"
  fi
}

need "github.event_name == 'pull_request'"
need "github.event_name == 'merge_group'"
need "github.event_name == 'workflow_dispatch'"
need "github.event.merge_group.base_sha"
need "github.base_ref"
need "'main'"
need "refs/heads/"
need "--depth=1"
need "protocol.version=2"
need "hack/verify-crd-upgrade-safety.sh"
need "CRD_UPGRADE_BASE"
need "GITHUB_TOKEN: \${{ github.token }}"

on_keys="$(awk '
  /^on:/ {p=1; next}
  p && /^[^ #]/ {exit}
  p && /^  [a-zA-Z0-9_]+:/ {print $1}
' "$CI" | tr -d ':')"
[[ -n "$on_keys" ]] || fail "could not read workflow on: keys"
while IFS= read -r key; do
  [[ -n "$key" ]] || continue
  if ! grep -q "github.event_name == '${key}'" <<< "$slice"; then
    fail "on: ${key} is not in the CRD upgrade step if"
  fi
done <<< "$on_keys"

echo "OK: CRD upgrade step names every trigger and the merge_group token"
echo "DONE: ok=true"
exit 0
