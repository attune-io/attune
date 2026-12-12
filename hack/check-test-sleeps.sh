#!/usr/bin/env bash
# Copyright 2026 attune Authors
# SPDX-License-Identifier: Apache-2.0
#
# Fail when a Go test calls time.Sleep unless hack/test-sleep-allowlist.txt
# lists that file with the exact call count.

set -euo pipefail

ROOT=""

usage() {
  cat <<'EOF'
Usage: check-test-sleeps.sh [--root DIR]

--root  Repository root (default: parent of this script's directory).
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --root)
      if [[ $# -lt 2 ]]; then
        echo "FAIL: --root requires a directory argument" >&2
        exit 1
      fi
      ROOT="$2"
      shift 2
      ;;
    -h|--help) usage; exit 0 ;;
    *)
      echo "FAIL: unknown argument: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

if [[ -z "$ROOT" ]]; then
  ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fi

ALLOW="$ROOT/hack/test-sleep-allowlist.txt"
echo "PLAN: reject time.Sleep in Go tests unless the allowlist count matches"
echo "DO: scan *_test.go under ${ROOT}"

if [[ ! -f "$ALLOW" ]]; then
  echo "FAIL: allowlist not found at ${ALLOW}"
  echo "DONE: ok=false reason=missing-allowlist"
  echo "NEXT: add hack/test-sleep-allowlist.txt"
  exit 1
fi

hits="$(mktemp)"
rows="$(mktemp)"
trap 'rm -f "$hits" "$rows"' EXIT

# Print 1-based line numbers of time.Sleep calls, skipping comments and strings.
scan_file() {
  awk '
    BEGIN { state = "code" }
    {
      line++
      i = 1
      n = length($0)
      while (i <= n) {
        c = substr($0, i, 1)
        c2 = substr($0, i, 2)
        if (state == "linecomment") break
        if (state == "block") {
          if (c2 == "*/") { state = "code"; i += 2; continue }
          i++
          continue
        }
        if (state == "dq") {
          if (c == "\\") { i += 2; continue }
          if (c == "\"") state = "code"
          i++
          continue
        }
        if (state == "raw") {
          if (c == "`") state = "code"
          i++
          continue
        }
        if (state == "sq") {
          if (c == "\\") { i += 2; continue }
          if (c == "'\''") state = "code"
          i++
          continue
        }
        if (c2 == "//") { state = "linecomment"; break }
        if (c2 == "/*") { state = "block"; i += 2; continue }
        if (c == "\"") { state = "dq"; i++; continue }
        if (c == "`") { state = "raw"; i++; continue }
        if (c == "'\''") { state = "sq"; i++; continue }
        rest = substr($0, i)
        if (rest ~ /^time[[:space:]]*\.[[:space:]]*Sleep([^A-Za-z0-9_]|$)/) {
          prev = ""
          if (i > 1) prev = substr($0, i - 1, 1)
          if (prev !~ /[A-Za-z0-9_]/) print line
          # Skip the matched token so Sleepy cannot double-count.
          match(rest, /^time[[:space:]]*\.[[:space:]]*Sleep/)
          i += RLENGTH
          continue
        }
        i++
      }
      if (state == "linecomment") state = "code"
    }
  ' "$1"
}

fail=0
rowno=0
while IFS= read -r raw || [[ -n "$raw" ]]; do
  rowno=$((rowno + 1))
  line="${raw%%$'\r'}"
  [[ -z "$line" || "$line" == \#* ]] && continue
  # Three TAB fields. Reason may contain spaces, not tabs.
  path="${line%%$'\t'*}"
  rest="${line#*$'\t'}"
  if [[ "$path" == "$line" || "$rest" == "$line" ]]; then
    echo "FAIL: allowlist:${rowno}: want path, count, and reason separated by tabs"
    fail=1
    continue
  fi
  count="${rest%%$'\t'*}"
  reason="${rest#*$'\t'}"
  if [[ "$count" == "$rest" || -z "$reason" ]]; then
    echo "FAIL: allowlist:${rowno}: want path, count, and reason separated by tabs"
    fail=1
    continue
  fi
  if [[ "$path" == /* || "$path" == *:* || "$path" == *\\* || "$path" == *..* ]]; then
    echo "FAIL: allowlist:${rowno}: bad path ${path}"
    fail=1
    continue
  fi
  if ! [[ "$count" =~ ^[1-9][0-9]*$ ]]; then
    echo "FAIL: allowlist:${rowno}: count must be an integer >= 1"
    fail=1
    continue
  fi
  if grep -Fxq "$path" "$rows"; then
    echo "FAIL: allowlist:${rowno}: duplicate path ${path}"
    fail=1
    continue
  fi
  printf '%s\n' "$path" >> "$rows"
  target="$ROOT/$path"
  if [[ ! -f "$target" ]]; then
    echo "allowlist:${rowno}: missing ${path}"
    fail=1
    continue
  fi
  actual=0
  while IFS= read -r ln; do
    [[ -z "$ln" ]] && continue
    actual=$((actual + 1))
    printf '%s:%s\n' "$path" "$ln"
  done < <(scan_file "$target")
  if [[ "$actual" != "$count" ]]; then
    echo "FAIL: ${path}: time.Sleep count=${actual} allowlist=${count}"
    if [[ "$actual" == 0 ]]; then
      echo "allowlist:${rowno}: ${path} has 0 time.Sleep calls; remove the row"
    fi
    fail=1
  fi
done < "$ALLOW"

while IFS= read -r file; do
  [[ -z "$file" ]] && continue
  rel="${file#"$ROOT"/}"
  rel="${rel//\\//}"
  base="$(basename "$rel")"
  case "$rel" in
    vendor/*|*/vendor/*) continue ;;
  esac
  case "$base" in
    *zz_generated*) continue ;;
  esac
  if grep -Fxq "$rel" "$rows"; then
    continue
  fi
  found=0
  while IFS= read -r ln; do
    [[ -z "$ln" ]] && continue
    found=1
    printf '%s:%s\n' "$rel" "$ln"
  done < <(scan_file "$file")
  if [[ "$found" == 1 ]]; then
    echo "FAIL: ${rel}: time.Sleep is not on the allowlist"
    fail=1
  fi
done < <(find "$ROOT" -name '*_test.go' -type f)

if [[ "$fail" != 0 ]]; then
  echo "DONE: ok=false"
  echo "NEXT: wait on the event, or update hack/test-sleep-allowlist.txt when the count changes"
  exit 1
fi

echo "OK: no unlisted time.Sleep in Go tests"
echo "DONE: ok=true"
echo "NEXT: none"
