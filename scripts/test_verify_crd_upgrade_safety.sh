#!/usr/bin/env bash
# Copyright 2026 attune Authors
# SPDX-License-Identifier: Apache-2.0
#
# A CRD that exists only at the base revision must be passed to -old.

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SRC="${ROOT}/hack/verify-crd-upgrade-safety.sh"

fail() {
  echo "FAIL: $*"
  echo "DONE: ok=false"
  exit 1
}

echo "PLAN: deleted base CRD fails the upgrade check"

[[ -f "$SRC" ]] || fail "missing ${SRC}"

TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
mkdir -p "${TMP}/repo/hack" "${TMP}/repo/config/crd/bases" "${TMP}/bin"
cp "$SRC" "${TMP}/repo/hack/verify-crd-upgrade-safety.sh"
cat > "${TMP}/repo/widgets.yaml" << 'EOF'
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.example.com
spec:
  group: example.com
  scope: Namespaced
  names:
    kind: Widget
    plural: widgets
  versions:
    - name: v1alpha1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
EOF
git -C "${TMP}/repo" init -q
git -C "${TMP}/repo" config user.email "test@example.com"
git -C "${TMP}/repo" config user.name "test"
cp "${TMP}/repo/widgets.yaml" "${TMP}/repo/config/crd/bases/widgets.yaml"
git -C "${TMP}/repo" add config/crd/bases/widgets.yaml
git -C "${TMP}/repo" commit -q -m "add crd"
rm "${TMP}/repo/config/crd/bases/widgets.yaml"

cat > "${TMP}/bin/go" << 'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" > "${GO_LOG}"
old=""
prev=""
for arg in "$@"; do
  if [[ "$prev" == "-old" ]]; then
    old="$arg"
  fi
  prev="$arg"
done
if [[ -z "$old" || ! -f "${old}/widgets.yaml" ]]; then
  echo "FAIL: -old is missing widgets.yaml" >&2
  exit 1
fi
exit 0
EOF
chmod +x "${TMP}/bin/go"

export GO_LOG="${TMP}/go.log"
set +e
PATH="${TMP}/bin:${PATH}" CRD_UPGRADE_BASE=HEAD bash "${TMP}/repo/hack/verify-crd-upgrade-safety.sh" > "${TMP}/out.txt" 2>&1
status=$?
set -e
if [[ "$status" -ne 0 ]]; then
  echo "FAIL: deleted CRD check exited ${status}"
  cat "${TMP}/out.txt"
  echo "DONE: ok=false reason=deleted-crd"
  exit 1
fi
if ! grep -q -- '-old' "${TMP}/go.log"; then
  echo "FAIL: go was not given -old"
  cat "${TMP}/go.log" "${TMP}/out.txt"
  echo "DONE: ok=false reason=old-missing"
  exit 1
fi
echo "OK: deleted base CRD is passed as -old"

rm -rf "${TMP}/repo/config"
git -C "${TMP}/repo" add -A
git -C "${TMP}/repo" commit -q -m "remove crds"
: > "${TMP}/go.log"
set +e
PATH="${TMP}/bin:${PATH}" CRD_UPGRADE_BASE=HEAD bash "${TMP}/repo/hack/verify-crd-upgrade-safety.sh" > "${TMP}/empty.txt" 2>&1
empty_status=$?
set -e
if [[ "$empty_status" -ne 0 ]]; then
  echo "FAIL: base with no CRDs exited ${empty_status}"
  cat "${TMP}/empty.txt"
  echo "DONE: ok=false reason=empty-base"
  exit 1
fi
if [[ -s "${TMP}/go.log" ]]; then
  echo "FAIL: empty base still ran the checker"
  echo "DONE: ok=false reason=empty-ran-go"
  exit 1
fi
if ! grep -q 'has no config/crd/bases CRDs' "${TMP}/empty.txt"; then
  echo "FAIL: empty base did not print OK"
  echo "DONE: ok=false reason=empty-message"
  exit 1
fi
echo "OK: base with no CRDs skips the checker"
echo "DONE: ok=true"
exit 0
