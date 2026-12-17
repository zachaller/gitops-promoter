#!/usr/bin/env bash
# assemble.sh <pick>: build one tree from the <pick>-th passing rewrite of every group (pick=1 or 2),
# (rewrites are read from _rewrites/<group>-<n>/; groups and units from hack/blindrewrite/groups.txt and
# grouped-units.txt; later groups overlay earlier ones), then verify the whole tree (all units' held-out tests, build, vet, codegen drift, golden checks).
set -uo pipefail
R=$(cd "$(dirname "$0")/../.." && pwd); H=$R/hack/blindrewrite; pick=$1
OUT=${BLIND_OUT:-${TMPDIR:-/tmp}/blindrewrite}; mkdir -p "$OUT"
dest=$OUT/assembled-$pick; log=$OUT/assembled-$pick.txt
export BLIND_LOCKDIR=/tmp/blindrewrite-slots-verify
units=$(paste -sd, $H/grouped-units.txt)
groups="P1 P2 P3 P4 P5 P6 $(awk '{print $1}' $H/groups.txt | tr '\n' ' ')"
{
cd $R && rm -rf "$dest" && hack/blindrewrite/prepare.sh "$units" "$dest" | tail -1
echo "== composition (group -> rewrite used)"
for g in $groups; do
  n=$(ls -d $R/_rewrites/$g-* 2>/dev/null | sed "s#.*/$g-##" | sort -n | sed -n "${pick}p")
  if [[ -z $n ]]; then echo "$g: NO PASSING REWRITE #$pick"; exit 1; fi
  echo "$g -> $g-$n"; cp -r $R/_rewrites/$g-$n/. "$dest/"
done
missing=0
for u in $(cat $H/grouped-units.txt); do for f in $(go run ./hack/speccheck -list implements specs/$u.spec.md); do
  [[ -f $dest/$f ]] || { echo "MISSING $f ($u)"; missing=1; }; done; done
[[ $missing == 0 ]] || { echo "RESULT: FAIL (missing files)"; exit 1; }
echo "== regenerate derived code from the rewritten API types (make generate manifests generate-apiserver)"
(cd "$dest" && make generate manifests generate-apiserver > "$dest/.assemble-gen.log" 2>&1) || { tail -20 "$dest/.assemble-gen.log"; echo "RESULT: FAIL (codegen)"; exit 1; }
export EXTRA_TEST_CMD="go test ./internal/controller/ -timeout 40m"
hack/blindrewrite/verify.sh "$units" "$dest"
echo "== golden checks"
gs=0; for x in cmdhelp celcost view2ts; do (cd "$dest" && $R/hack/blindrewrite/golden.sh $x) && echo "golden $x: ok" || { echo "golden $x: FAIL"; gs=1; }; done
[[ $gs == 0 ]] && echo "GOLDEN: PASS" || echo "GOLDEN: FAIL"
} > "$log" 2>&1
tail -n 4 "$log"
