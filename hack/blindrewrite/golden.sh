#!/usr/bin/env bash
# Golden-output check for units with no tests of their own: run a tool in the current tree (a rewrite
# sandbox) and in the original repository, and require byte-identical output.
# Usage (from the sandbox root): hack/blindrewrite/golden.sh celcost|view2ts|cmdhelp
set -euo pipefail
tool="$1"; here="$(pwd)"; repo="$(cd "$(dirname "$(readlink -f "$0")")/../.." && pwd)"
orig="${ORIG_REPO:-/home/user/gitops-promoter}"
run() {  # run <tree> <outdir>
  local tree="$1" out="$2"; mkdir -p "$out"
  case "$tool" in
    celcost) (cd "$tree/hack/celcost" && go run . -o "$out/report.md" ../../config/crd/bases >/dev/null) ;;
    view2ts) (cd "$tree" && go run ./hack/view2ts -o "$out/view.openapi.json" >/dev/null) ;;
    cmdhelp) (cd "$tree" && go build -o "$out/.promoter" ./cmd) &&
             for sub in "" controller dashboard apiserver demo version; do
               "$out/.promoter" $sub --help > "$out/help-${sub:-root}.txt" 2>&1 || echo "exit $?" >> "$out/help-${sub:-root}.txt"
             done && { "$out/.promoter" version > "$out/version.txt" 2>&1 || true; } && rm -f "$out/.promoter" ;;
    *) echo "unknown tool $tool" >&2; exit 2 ;;
  esac
}
# Cache the original's output per last code commit, so a merge from main invalidates it.
key="$(git -C "$orig" log -1 --format=%h -- . ':(exclude)specs' ':(exclude)_rewrites' ':(exclude)hack/blindrewrite' 2>/dev/null || echo nogit)"
want="/tmp/blindrewrite-golden/$key/$tool"; got="$(mktemp -d)"
[[ -d "$want" ]] || run "$orig" "$want"
run "$here" "$got"
if diff -ru "$want" "$got" > "$got.diff"; then echo "ok   golden $tool"; rm -rf "$got" "$got.diff"
else echo "FAIL golden $tool: output differs from the original"; head -60 "$got.diff"; exit 1; fi
