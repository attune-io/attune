#!/usr/bin/env bash
# Copyright 2026 attune Authors
# SPDX-License-Identifier: Apache-2.0
#
# Classifier for hack/e2e-nightly-matrix.sh.

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SCRIPT="${ROOT}/hack/e2e-nightly-matrix.sh"
NIGHTLY="${ROOT}/.github/workflows/e2e-nightly.yaml"
CI="${ROOT}/.github/workflows/ci.yaml"
MAKEFILE="${ROOT}/Makefile"
DEMO="${ROOT}/hack/demo.sh"

echo "PLAN: classify e2e-nightly-matrix.sh"

fail() {
  echo "FAIL: $*"
  echo "DONE: ok=false"
  exit 1
}

[[ -f "${SCRIPT}" ]] || fail "missing ${SCRIPT}"
[[ -x "${SCRIPT}" ]] || fail "${SCRIPT} is not executable"

echo "DO: nightly must call the helper"
grep -F -q 'hack/e2e-nightly-matrix.sh' "${NIGHTLY}" \
  || fail "e2e-nightly.yaml does not invoke hack/e2e-nightly-matrix.sh"
# prepare-matrix used to be checkout-free (inline case). The helper
# lives in the repo, so that job must check out before calling it.
if ! awk '/prepare-matrix:/,/test-e2e:/' "${NIGHTLY}" | grep -q 'actions/checkout@'; then
  fail "prepare-matrix must check out the repo before calling the helper"
fi
if grep -n 'k3s-image":"v1.35.4-k3s1"' "${NIGHTLY}"; then
  fail "stale v1.35.4-k3s1 pin still inline in e2e-nightly.yaml"
fi
grep -F -q 'test_e2e_nightly_matrix.sh' "${MAKEFILE}" \
  || fail "Makefile python-test does not run this classifier"
echo "OK: nightly and Makefile wire the helper"

echo "DO: PR CI pin is newest required k3s"
grep -F -q 'K3S_IMAGE: "rancher/k3s:v1.37.3-k3s1"' "${CI}" \
  || fail "ci.yaml K3S_IMAGE is not rancher/k3s:v1.37.3-k3s1"
grep -F -q 'K3S_VERSION ?= v1.37.3-k3s1' "${MAKEFILE}" \
  || fail "Makefile K3S_VERSION is not v1.37.3-k3s1"
grep -F -q 'KIND_NODE_IMAGE ?= kindest/node:v1.37.0' "${MAKEFILE}" \
  || fail "Makefile KIND_NODE_IMAGE is not kindest/node:v1.37.0"
grep -F -q 'K3S_VERSION="v1.37.3-k3s1"' "${DEMO}" \
  || fail "hack/demo.sh K3S_VERSION is not v1.37.3-k3s1"
grep -F -q 'max-parallel: 7' "${NIGHTLY}" \
  || fail "e2e-nightly max-parallel is not 7"
if grep -n '1.37 is a k3s prerelease' "${NIGHTLY}"; then
  fail "nightly still calls 1.37 a prerelease"
fi
grep -F -q 'hack/e2e-nightly-matrix.sh' "${CI}" \
  || fail "ci.yaml scripts filter must include hack/e2e-nightly-matrix.sh"

echo "DO: all includes required 1.32 through 1.37 and experimental 1.38"
all_json="$("${SCRIPT}" all)"
echo "${all_json}" | grep -q '"k8s-version":"v1.32","k3s-image":"v1.32.13-k3s1","experimental":false' || fail "all dropped required v1.32"
echo "${all_json}" | grep -q '"k8s-version":"v1.36","k3s-image":"v1.36.7-k3s1","experimental":false' || fail "all missing required v1.36"
echo "${all_json}" | grep -q '"k8s-version":"v1.37","k3s-image":"v1.37.3-k3s1","experimental":false' || fail "all missing required v1.37"
echo "${all_json}" | grep -q '"k8s-version":"v1.38","k3s-image":"v1.38.0-rc3-k3s1","experimental":true' || fail "all missing experimental v1.38"
echo "${all_json}" | grep -q '"k3s-image":"v1.35.11-k3s1"' || fail "all missing v1.35.11-k3s1"
experimental_cells="$(printf '%s' "${all_json}" | grep -o '"experimental":true' | wc -l | tr -d '[:space:]')"
[[ "${experimental_cells}" == "1" ]] || fail "all must have exactly one experimental cell, got ${experimental_cells}"
grep -F -q '          - v1.38' "${NIGHTLY}" || fail "workflow_dispatch is missing v1.38"

echo "DO: single-version cells"
v36="$("${SCRIPT}" v1.36)"
echo "${v36}" | grep -q '"k8s-version":"v1.36"' || fail "v1.36 cell wrong"
echo "${v36}" | grep -q '"k3s-image":"v1.36.7-k3s1"' || fail "v1.36 image wrong"
echo "${v36}" | grep -q '"experimental":false' || fail "v1.36 must set experimental false"
echo "${v36}" | grep -q '"experimental":true' && fail "v1.36 must not be experimental"

echo "DO: v1.37 is required"
v37="$("${SCRIPT}" v1.37)"
echo "${v37}" | grep -q '"k8s-version":"v1.37"' || fail "v1.37 cell wrong"
echo "${v37}" | grep -q '"k3s-image":"v1.37.3-k3s1"' || fail "v1.37 image wrong"
echo "${v37}" | grep -q '"experimental":false' || fail "v1.37 must be required"
echo "${v37}" | grep -q '"experimental":true' && fail "v1.37 must not be experimental"

echo "DO: v1.38 is the experimental release candidate"
v38="$("${SCRIPT}" v1.38)"
echo "${v38}" | grep -q '"k8s-version":"v1.38"' || fail "v1.38 cell wrong"
echo "${v38}" | grep -q '"k3s-image":"v1.38.0-rc3-k3s1"' || fail "v1.38 image wrong"
echo "${v38}" | grep -q '"experimental":true' || fail "v1.38 must be experimental"
echo "${v38}" | grep -q '"experimental":false' && fail "v1.38 must not be required"

echo "DO: unknown version fails"
if "${SCRIPT}" v1.39 >/dev/null 2>&1; then
  fail "v1.39 must fail"
fi
if "${SCRIPT}" >/dev/null 2>&1; then
  fail "missing arg must fail"
fi

echo "OK: matrix helper"
echo "DONE: ok=true"
