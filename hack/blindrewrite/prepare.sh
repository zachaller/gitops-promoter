#!/usr/bin/env bash
# Create a blind-rewrite sandbox for one or more SpecMD units (see specs/SPEC_LANGUAGE.md §4).
# Usage: hack/blindrewrite/prepare.sh <unit-id>[,<unit-id>...] <workdir>
set -euo pipefail
units="$1"; dest="$2"
repo="$(cd "$(dirname "$0")/../.." && pwd)"
[[ ! -e "$dest" ]] || { echo "$dest already exists" >&2; exit 1; }
list() { (cd "$repo" && go run ./hack/speccheck -list "$1" "specs/$2.spec.md"); }
for u in ${units//,/ }; do [[ -f "$repo/specs/$u.spec.md" ]] || { echo "no spec for $u" >&2; exit 1; }; done
mkdir -p "$dest"
# Copy without git history, build outputs or UI dependencies. bin/ is symlinked for envtest assets/tools.
(cd "$repo" && tar --exclude=./.git --exclude=./bin --exclude='./ui/*/node_modules' --exclude=./cover.out --exclude=./_rewrites --exclude=./hack/blindrewrite/golden.sh --exclude=./hack/blindrewrite/audit.py \
  --exclude=./specs/REWRITE_SPEC_FIXES.md --exclude=./specs/REWRITE_FEEDBACK.md --exclude=./specs/MAIN_SYNC.md -cf - .) | (cd "$dest" && tar -xf -)
ln -s "$repo/bin" "$dest/bin"
for u in ${units//,/ }; do
  for f in $(list implements "$u") $(list tests "$u"); do rm -f "$dest/$f"; done
  echo "$u: removed $(list implements "$u" | wc -l) source file(s), held out $(list tests "$u" | wc -l) test file(s)"
  # Generated files that describe a unit's code (schemas with its doc comments, deepcopy, etc.) would let a
  # rewriter reverse-engineer it; remove them too. The rewriter regenerates them with make.
  if [[ "$u" == api.v1alpha1 ]]; then
    (cd "$dest" && rm -rf config/crd/bases/promoter.argoproj.io_*.yaml api/v1alpha1/zz_generated.* applyconfiguration \
      dist/install*.yaml hack/celcost/report.md ui/shared/src/types/generated/view.gen.ts api/view/v1alpha1/zz_generated.openapi.go)
    echo "$u: removed generated files derived from it"
  fi
done
echo "$units" > "$dest/.blind-units"
echo "prepared $dest"
