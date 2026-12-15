#!/usr/bin/env bash
# Copyright 2026 attune Authors
# SPDX-License-Identifier: Apache-2.0
#
# Compare config/crd/bases with the CRDs at a git revision.
# OLM holds an InstallPlan when a CRD removes a version, removes a
# field, changes a field type, changes scope, or marks a field required.
# A CRD removed from the working tree fails the check.
# The old set is the yaml blobs git ls-tree lists directly under
# config/crd/bases/ at CRD_UPGRADE_BASE (default origin/main).
# When that ref is missing, the check prints OK and exits 0.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

base="${CRD_UPGRADE_BASE:-}"
if [ -z "$base" ]; then
  if git rev-parse --verify --quiet origin/main >/dev/null; then
    base="origin/main"
  else
    echo "OK: CRD upgrade safety skipped (origin/main is missing; set CRD_UPGRADE_BASE)"
    exit 0
  fi
fi

if ! git rev-parse --verify --quiet "$base" >/dev/null; then
  echo "FAIL: CRD upgrade base not found: $base" >&2
  exit 1
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

list="$tmp/base-crd-paths.txt"
git ls-tree --name-only "$base" -- "config/crd/bases/" > "$list"

found=0
while IFS= read -r rel || [ -n "${rel:-}" ]; do
  [ -n "$rel" ] || continue
  case "$rel" in
    *.yaml|*.yml) ;;
    *) continue ;;
  esac
  mkdir -p "$tmp/$(dirname "$rel")"
  git show "${base}:${rel}" > "$tmp/$rel"
  found=1
done < "$list"

if [ "$found" -eq 0 ]; then
  echo "OK: $base has no config/crd/bases CRDs"
  exit 0
fi

new_dir="config/crd/bases"
if [ ! -d "$new_dir" ]; then
  new_dir="$tmp/new-empty"
  mkdir -p "$new_dir"
fi

go run ./hack/crd-upgrade-safety -old "$tmp/config/crd/bases" -new "$new_dir"
echo "OK: CRD upgrade safety ($base -> working tree)"
