#!/usr/bin/env bash
# Verify a blind rewrite of one or more units: restore held-out tests, build, vet, check that code
# generation (CRDs, RBAC, deepcopy, applyconfigurations, openapi) reproduces the original exactly,
# then run each unit's test_cmd (deduplicated) plus $EXTRA_TEST_CMD under slot.sh.
# Usage: hack/blindrewrite/verify.sh <unit-id>[,<unit-id>...] <workdir>
set -uo pipefail
units="$1"; dest="$(cd "$2" && pwd)"
repo="$(cd "$(dirname "$0")/../.." && pwd)"
list() { (cd "$repo" && go run ./hack/speccheck -list "$1" "specs/$2.spec.md"); }
export KUBEBUILDER_ASSETS="${KUBEBUILDER_ASSETS:-$(ls -d "$repo"/bin/k8s/*/ | head -1)}"
status=0; dirs=(); cmds=(); owned=()
for u in ${units//,/ }; do
  for f in $(list tests "$u"); do cp "$repo/$f" "$dest/$f"; done
  for f in $(list implements "$u"); do dirs+=("$(dirname "$f")"); owned+=("$f"); done
  c=$(list test_cmd "$u"); [[ -n "$c" ]] && cmds+=("$c")
done
[[ -n "${EXTRA_TEST_CMD:-}" ]] && cmds+=("$EXTRA_TEST_CMD")
mapfile -t dirs < <(printf '%s\n' "${dirs[@]}" | sort -u)
mapfile -t cmds < <(printf '%s\n' "${cmds[@]}" | awk '!seen[$0]++')
cd "$dest"
# Build, vet and code generation are CPU-heavy: allow only one verify.sh in this phase at a time.
mkdir -p "${BLIND_LOCKDIR:-/tmp/blindrewrite-slots}"; exec 8>"${BLIND_LOCKDIR:-/tmp/blindrewrite-slots}/build.lock"; flock 8
echo "== go build ./..."; go build ./... || status=1
for d in "${dirs[@]}"; do
  if [[ -f "$d/go.mod" || "$d" == hack/celcost ]]; then (cd "$d" && echo "== ($d) go build && go vet" && go build ./... && go vet ./...) || status=1
  else echo "== go vet ./$d"; go vet "./$d" || status=1; fi
done
if [[ "${SKIP_GEN_CHECK:-}" != 1 ]]; then
  echo "== code generation drift (make manifests generate generate-apiserver)"
  if make manifests generate generate-apiserver > "$dest/.gencheck.log" 2>&1; then
    # The units' own hand-written sources (implements) are expected to differ, and may be split into
    # differently named files; only generated output and files outside the units must match.
    drift=$(for d in config api applyconfiguration test/external_crds; do diff -rq "$repo/$d" "$dest/$d"; done |
      REPO="$repo" DEST="$dest" OWNED="${owned[*]:-}" DIRS="${dirs[*]:-}" python3 -I -c '
import os, re, sys
repo, dest = os.environ["REPO"] + "/", os.environ["DEST"] + "/"
owned, dirs = set(os.environ["OWNED"].split()), set(os.environ["DIRS"].split())
stale = {l.strip() for l in open(repo + "hack/blindrewrite/stale-generated.txt") if l.strip() and not l.startswith("#")}
for line in sys.stdin:
    m = re.match(r"Files (\S+) and \S+ differ", line)
    if m and m.group(1).removeprefix(repo) in owned: continue
    m = re.match(r"Only in (\S+): (\S+)", line)
    if m:
        d = m.group(1).rstrip("/") + "/"
        rel = (d.removeprefix(repo) if d.startswith(repo) else d.removeprefix(dest)) + m.group(2)
        if rel in owned: continue
        if d.startswith(repo) and rel in stale: continue
        if d.startswith(dest) and os.path.dirname(rel) in dirs and rel.endswith(".go") and not os.path.basename(rel).startswith("zz_generated"): continue
    sys.stdout.write(line)
')
    if [[ -n "$drift" ]]; then echo "$drift" | head -20; echo "generated output differs from the original"; status=1; else echo "no drift"; fi
  else tail -20 "$dest/.gencheck.log"; status=1; fi
fi
for c in "${cmds[@]}"; do bash -c "${c/go test/go test -run XXX_compile_only}" >/dev/null 2>&1 || true; done  # warm builds
exec 8>&-  # release the build lock before running tests
for c in "${cmds[@]}"; do
  # Builds were warmed above, outside the namespace (module cache may need the network); run isolated.
  echo "== $c"; "$repo/hack/blindrewrite/slot.sh" bash -c "$c" || status=1
done
[[ $status -eq 0 ]] && echo "RESULT: PASS" || echo "RESULT: FAIL"
exit $status
