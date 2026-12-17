#!/usr/bin/env bash
# Leakage control for two independent blind rewrites of one unit. Prints the share of distinct
# non-trivial lines each rewrite shares with the original and with the other rewrite. Independent
# rewrites resemble each other at least as much as the original; copying shows as orig∩rN >> r1∩r2.
# Usage: hack/blindrewrite/overlap.sh <unit-id> <workdir1> <workdir2>
set -euo pipefail
unit="$1"; w1="$2"; w2="$3"
repo="$(cd "$(dirname "$0")/../.." && pwd)"
impl=$(cd "$repo" && go run ./hack/speccheck -list implements "specs/$unit.spec.md")
norm() { for f in "$@"; do [[ -f "$f" ]] && sed -E 's/^[[:space:]]+//; s/[[:space:]]+$//' "$f"; done |
  grep -vE '^(|[{}()]|\}\)|\)|return|return nil|return err|//.*|import \(|"[^"]*"|[A-Za-z0-9_]+ "[^"]*"|package .*|else \{|\} else \{|default:|break|continue)$' | sort -u; }
files() { local base="$1"; for f in $impl; do echo "$base/$f"; done; }
o=$(mktemp); a=$(mktemp); b=$(mktemp)
norm $(files "$repo") > "$o"; norm $(files "$w1") > "$a"; norm $(files "$w2") > "$b"
c() { echo "$(comm -12 "$1" "$2" | wc -l)/$(wc -l < "$2")"; }
echo "$unit  orig∩r1=$(c "$o" "$a")  orig∩r2=$(c "$o" "$b")  r1∩r2=$(c "$a" "$b")"
