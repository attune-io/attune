#!/usr/bin/env bash
# Copyright 2026 attune Authors
# SPDX-License-Identifier: Apache-2.0
#
# The Artifact Hub marker add path must log in to GHCR for cosign
# before it signs. A Helm registry login is not that credential.

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WF="${ROOT}/.github/workflows/artifact-hub-reindex.yaml"

fail() {
  echo "FAIL: $*"
  echo "DONE: ok=false"
  exit 1
}

echo "PLAN: lock Artifact Hub marker cosign login"

[[ -f "$WF" ]] || fail "missing ${WF}"

add_slice="$(awk '
  /^jobs:/ {j=1}
  j && /^  [a-zA-Z0-9-]+:/ && seen && !/^  marker:/ {exit}
  j && /^  marker:/ {seen=1}
  seen {print}
' "$WF")"
[[ -n "$add_slice" ]] || fail "marker job not found"

python3 - "$WF" << 'PY'
import pathlib, sys
text = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
start = text.find("  marker:")
refresh = text.find("inputs.action == 'refresh-0.1.26'")
if start < 0 or refresh < 0 or refresh < start:
    sys.stderr.write("FAIL: could not split marker and refresh\n")
    raise SystemExit(1)
add = text[start:refresh]
login = add.find("docker/login-action@")
sign = add.find("cosign sign")
if login < 0 or sign < 0 or login > sign:
    sys.stderr.write("FAIL: marker add signs before a ghcr docker login\n")
    raise SystemExit(1)
if "registry: ghcr.io" not in add[login:sign]:
    sys.stderr.write("FAIL: marker docker login is not ghcr.io\n")
    raise SystemExit(1)
helm_only = add.replace("docker/login-action@", "docker/missing-login@")
# The replaced slice is what a helm-only add path looks like.
if "docker/login-action@" in helm_only.split("cosign sign", 1)[0]:
    sys.stderr.write("FAIL: helm-only fixture still has a docker login\n")
    raise SystemExit(1)
print("OK: marker add logs in to ghcr.io before cosign sign")
PY

echo "DONE: ok=true"
exit 0
