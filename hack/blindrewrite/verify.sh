#!/usr/bin/env bash
# Verify a blind rewrite: restore held-out tests, build, vet, run the unit's test_cmd, and report
# how many non-trivial lines are identical to the original implementation (leak indicator).
# Usage: hack/blindrewrite/verify.sh <unit-id> <workdir>
set -uo pipefail
unit="$1"; dest="$(cd "$2" && pwd)"
repo="$(cd "$(dirname "$0")/../.." && pwd)"
list() { (cd "$repo" && go run ./hack/speccheck -list "$1" "specs/$unit.spec.md"); }
for f in $(list tests); do cp "$repo/$f" "$dest/$f"; done
export KUBEBUILDER_ASSETS="${KUBEBUILDER_ASSETS:-$(ls -d "$repo"/bin/k8s/*/ | head -1)}"
cd "$dest"
status=0
echo "== go build ./..."; go build ./... || status=1
dir=$(dirname "$(list implements | head -1)")
echo "== go vet ./$dir"; go vet "./$dir" || status=1
cmd=$(list test_cmd)
if [[ -n "$cmd" ]]; then
  # Compile test binaries first (needs module cache/network), then run isolated and capped:
  #  - each run gets its own network namespace (netns.sh), so fixed test ports never collide;
  #  - at most VERIFY_SLOTS (default 2) test runs execute at once across all verify.sh processes.
  echo "== go test -run XXX_compile_only (warm build)"; GOFLAGS= go test -count=1 -run XXX_compile_only "./$dir/" >/dev/null 2>&1 || true
  slots="${VERIFY_SLOTS:-2}"; lockdir="${TMPDIR:-/tmp}/blindrewrite-slots"; mkdir -p "$lockdir"
  exec 9>/dev/null; slot=""
  while [[ -z "$slot" ]]; do
    for i in $(seq 1 "$slots"); do
      exec 9>"$lockdir/slot$i"
      if flock -n 9; then slot=$i; break; fi
    done
    [[ -n "$slot" ]] || sleep 10
  done
  echo "== [slot $slot/$slots, isolated netns] $cmd"
  GOPROXY=off "$repo/hack/blindrewrite/netns.sh" bash -c "$cmd" || status=1
  exec 9>&-
fi
# Leak indicator: share of the rewrite's non-trivial lines that also occur in the original files.
norm() { sed -E 's/^[[:space:]]+//; s/[[:space:]]+$//' "$@" | grep -vE '^(|[{}()]|\}\)|\)|return|return nil|return err|//.*|import \(|"[^"]*"|[A-Za-z0-9_]+ "[^"]*"|package .*|else \{|\} else \{|default:|break|continue)$' ; }
orig=$(mktemp); new=$(mktemp)
for f in $(list implements); do [[ -f "$repo/$f" ]] && norm "$repo/$f"; done | sort -u > "$orig"
files=$(cd "$dest" && ls "$dir"/*.go 2>/dev/null | grep -v _test.go || true)
for f in $files; do
  # only files that are not untouched siblings of the original package
  if [[ -f "$repo/$f" ]] && cmp -s "$repo/$f" "$dest/$f"; then continue; fi
  norm "$dest/$f"
done | sort -u > "$new"
# Lines the spec itself dictates (API declarations, quoted literals) are not evidence of leakage.
dictated=$(mktemp); norm "$repo/specs/$unit.spec.md" | sort -u > "$dictated"
comm -23 "$new" "$dictated" > "$new.free"
total=$(wc -l < "$new.free"); same=$(comm -12 "$orig" "$new.free" | wc -l)
echo "== overlap: $same of $total distinct non-trivial lines not dictated by the spec also appear in the original"
[[ $status -eq 0 ]] && echo "RESULT: PASS" || echo "RESULT: FAIL"
exit $status
