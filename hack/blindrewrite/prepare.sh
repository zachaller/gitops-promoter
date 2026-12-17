#!/usr/bin/env bash
# Create a blind-rewrite sandbox for one SpecMD unit (see specs/SPEC_LANGUAGE.md §4).
# Usage: hack/blindrewrite/prepare.sh <unit-id> <workdir>
set -euo pipefail
unit="$1"; dest="$2"
repo="$(cd "$(dirname "$0")/../.." && pwd)"
spec="$repo/specs/$unit.spec.md"
[[ -f "$spec" ]] || { echo "no spec $spec" >&2; exit 1; }
[[ ! -e "$dest" ]] || { echo "$dest already exists" >&2; exit 1; }
mkdir -p "$dest"
# Copy without git history, build outputs or UI dependencies. bin/ is symlinked for envtest assets.
(cd "$repo" && tar --exclude=./.git --exclude=./bin --exclude='./ui/*/node_modules' --exclude=./cover.out -cf - .) | (cd "$dest" && tar -xf -)
ln -s "$repo/bin" "$dest/bin"
list() { (cd "$repo" && go run ./hack/speccheck -list "$1" "specs/$unit.spec.md"); }
for f in $(list implements) $(list tests); do rm -f "$dest/$f"; done
echo "prepared $dest for $unit"
echo "removed (to be re-implemented):"; list implements | sed 's/^/  /'
echo "held out (acceptance tests):";    list tests | sed 's/^/  /'
