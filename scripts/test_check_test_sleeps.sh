#!/usr/bin/env bash
# Unit tests for hack/check-test-sleeps.sh.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SCRIPT="${ROOT}/hack/check-test-sleeps.sh"
tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

assert_eq() {
  local want="$1" got="$2" name="$3"
  if [[ "$want" != "$got" ]]; then
    echo "FAIL: $name: want=$want got=$got" >&2
    exit 1
  fi
  echo "ok: $name"
}

assert_contains() {
  local needle="$1" haystack="$2" name="$3"
  if [[ "$haystack" != *"$needle"* ]]; then
    echo "FAIL: $name: missing '${needle}' in: ${haystack}" >&2
    exit 1
  fi
  echo "ok: $name"
}

allow_comments() {
  mkdir -p "$1/hack"
  cat > "$1/hack/test-sleep-allowlist.txt" <<'EOF'
# Go test time.Sleep allowlist.
# This file has no rows.
EOF
}

write_go() {
  local dir="$1" rel="$2" body="$3"
  mkdir -p "$(dirname "$dir/$rel")"
  printf '%s\n' "$body" > "$dir/$rel"
}

echo "PLAN: exercise check-test-sleeps allowlist and comment skipping"

clean="${tmpdir}/clean"
allow_comments "$clean"
write_go "$clean" "internal/ok/ok_test.go" 'package ok
func TestOK(t *testing.T) {}
// time.Sleep is banned
'
mkdir -p "$clean/test/e2e/demo" "$clean/internal/prod" "$clean/vendor/acme"
printf '%s\n' 'time.Sleep(time.Second)' > "$clean/test/e2e/demo/chainsaw-test.yaml"
printf '%s\n' 'package prod
func f() { time.Sleep(time.Second) }' > "$clean/internal/prod/sleep.go"
printf '%s\n' 'package acme
func TestV(t *testing.T) { time.Sleep(time.Second) }' > "$clean/vendor/acme/v_test.go"
printf '%s\n' 'package gen
func TestGen(t *testing.T) { time.Sleep(time.Second) }' > "$clean/internal/zz_generated.deepcopy_test.go"
if ! out="$("$SCRIPT" --root "$clean" 2>&1)"; then
  echo "FAIL: clean fixture should pass: $out" >&2
  exit 1
fi
assert_contains "OK:" "$out" "clean tree"

bad="${tmpdir}/bad"
allow_comments "$bad"
write_go "$bad" "internal/bad/bad_test.go" 'package bad

import "time"

func TestBad(t *testing.T) {
	time.Sleep(time.Second)
}
'
set +e
out="$("$SCRIPT" --root "$bad" 2>&1)"
rc=$?
set -e
assert_eq "1" "$rc" "unlisted sleep exits 1"
assert_contains "internal/bad/bad_test.go:6" "$out" "unlisted sleep line"

one="${tmpdir}/one"
mkdir -p "$one/hack" "$one/internal/one"
printf 'internal/one/one_test.go\t1\tfixture\n' > "$one/hack/test-sleep-allowlist.txt"
write_go "$one" "internal/one/one_test.go" 'package one

import "time"

func TestOne(t *testing.T) { time.Sleep(time.Millisecond) }
'
if ! out="$("$SCRIPT" --root "$one" 2>&1)"; then
  echo "FAIL: allowlist count 1 should pass: $out" >&2
  exit 1
fi
assert_contains "OK:" "$out" "allowlist count 1"

two="${tmpdir}/two"
mkdir -p "$two/hack" "$two/internal/one"
printf 'internal/one/one_test.go\t1\tfixture\n' > "$two/hack/test-sleep-allowlist.txt"
write_go "$two" "internal/one/one_test.go" 'package one

import "time"

func TestTwo(t *testing.T) {
	time.Sleep(time.Millisecond)
	time.Sleep(time.Millisecond)
}
'
set +e
out="$("$SCRIPT" --root "$two" 2>&1)"
rc=$?
set -e
assert_eq "1" "$rc" "two sleeps against count 1 exits 1"
assert_contains "internal/one/one_test.go:6" "$out" "first sleep line"
assert_contains "internal/one/one_test.go:7" "$out" "second sleep line"
assert_contains "count=2 allowlist=1" "$out" "count mismatch"

stale="${tmpdir}/stale"
mkdir -p "$stale/hack" "$stale/internal/one"
printf 'internal/one/one_test.go\t1\tfixture\n' > "$stale/hack/test-sleep-allowlist.txt"
write_go "$stale" "internal/one/one_test.go" 'package one

func TestNone(t *testing.T) {}
'
set +e
out="$("$SCRIPT" --root "$stale" 2>&1)"
rc=$?
set -e
assert_eq "1" "$rc" "stale allowlist row exits 1"
assert_contains "remove the row" "$out" "stale row tells the reader to remove it"

gone="${tmpdir}/gone"
mkdir -p "$gone/hack"
printf 'internal/gone/gone_test.go\t1\tfixture\n' > "$gone/hack/test-sleep-allowlist.txt"
set +e
out="$("$SCRIPT" --root "$gone" 2>&1)"
rc=$?
set -e
assert_eq "1" "$rc" "missing path exits 1"
assert_contains "missing internal/gone/gone_test.go" "$out" "missing path is named"

badrow="${tmpdir}/badrow"
mkdir -p "$badrow/hack"
printf 'internal/one/one_test.go\t0\tfixture\n' > "$badrow/hack/test-sleep-allowlist.txt"
set +e
out="$("$SCRIPT" --root "$badrow" 2>&1)"
rc=$?
set -e
assert_eq "1" "$rc" "count 0 exits 1"

echo "OK: check-test-sleeps fixtures"
