#!/usr/bin/env bash
# Runs the end-to-end performance spec (internal/controller/perf_e2e_test.go) against two versions of
# the repository, with the real controllers against scmserver (GitHub), and compares them. The spec is
# copied from this checkout into a worktree of each ref, so neither ref needs to contain it.
#
#   BASE_REF       baseline ref (default: upstream main, fetched from argoproj-labs)
#   HEAD_REF       ref under test (default: origin/claude/shared-git-clone)
#   PERF_K         strategies per run, comma separated (default "5,20,50")
#   PERF_ROUNDS    promotion rounds per run (default 3)
#   PERF_PHASES    phases after cold start: rounds, burst (default "rounds")
#   PERF_BURST     dry commits in the burst phase (default 5); PERF_BURST_GAP between them (default 2s)
#   PERF_LATENCIES scmserver latency per request, git included, comma separated (default "0")
#   PERF_PPROF     set to 1 to write per-phase CPU, allocation and heap profiles to $OUT/pprof/<version>-<repeat>
#   PERF_DIAG      set to 1 to write per-phase reconcile, SCM call, pull request and event breakdowns to $OUT/diag.jsonl
#   REPEATS        times to run the whole spec per version, alternating versions (default 2)
#   OUT            output directory (default ./bench-results/e2e)
#   PORT_BASE      scmserver admin port; providers use the next 7 (default 9100)
set -euo pipefail

repo_root=$(git rev-parse --show-toplevel)
cd "$repo_root"
UPSTREAM=${UPSTREAM:-https://github.com/argoproj-labs/gitops-promoter}
if [ -z "${BASE_REF:-}" ]; then
  git fetch -q "$UPSTREAM" main
  BASE_REF=$(git rev-parse FETCH_HEAD)
fi
HEAD_REF=${HEAD_REF:-origin/claude/shared-git-clone}
PERF_K=${PERF_K:-5,20,50}
PERF_ROUNDS=${PERF_ROUNDS:-3}
REPEATS=${REPEATS:-2}
PERF_PHASES=${PERF_PHASES:-rounds}
PERF_BURST=${PERF_BURST:-5}
PERF_BURST_GAP=${PERF_BURST_GAP:-2s}
PERF_LATENCIES=${PERF_LATENCIES:-0}
OUT=${OUT:-$repo_root/bench-results/e2e}
PORT_BASE=${PORT_BASE:-9100}
mkdir -p "$OUT"
: > "$OUT/base.jsonl"
: > "$OUT/head.jsonl"

make -s envtest >/dev/null
setup_envtest=$(ls "$repo_root"/bin/setup-envtest-* | grep -v '\.goversion$' | head -1)
assets=$("$setup_envtest" use "$(sed -n 's/^ENVTEST_K8S_VERSION = //p' Makefile)" --bin-dir "$repo_root/bin" -p path)
go build -o "$repo_root/bin/scm-server" ./test/scmserver/cmd
# scmserver runs this as git, so it can count the bytes of every smart HTTP request (see hack/bench/gitcount).
go build -ldflags "-X main.realGit=$(command -v git)" -o "$repo_root/bin/gitcount" ./hack/bench/gitcount

work=$(mktemp -d)
cleanup() {
  [ -n "${scm_pid:-}" ] && kill "$scm_pid" 2>/dev/null || true
  for v in base head; do git -C "$repo_root" worktree remove --force "$work/$v" 2>/dev/null || true; done
  rm -rf "$work"
}
trap cleanup EXIT

git worktree add -q --detach "$work/base" "$BASE_REF"
git worktree add -q --detach "$work/head" "$HEAD_REF"
for v in base head; do
  cp internal/controller/perf_e2e_test.go internal/controller/perf_e2e_mem_test.go internal/controller/perf_e2e_pprof_test.go internal/controller/perf_e2e_diag_test.go "$work/$v/internal/controller/"
  echo "$v: $(git -C "$work/$v" log --oneline -1)" | tee "$OUT/$v.ref"
done

start_scm() { # data dir
  local data=$1
  mkdir -p "$data/gitbin"
  cp "$repo_root/bin/gitcount" "$data/gitbin/git"
  PATH="$data/gitbin:$PATH" "$repo_root/bin/scm-server" --data-dir "$data" --ca-out "$data/ca.pem" \
    --admin-addr 127.0.0.1:$PORT_BASE --github-addr 127.0.0.1:$((PORT_BASE+1)) \
    --gitlab-addr 127.0.0.1:$((PORT_BASE+2)) --azuredevops-addr 127.0.0.1:$((PORT_BASE+3)) \
    --bitbucket-addr 127.0.0.1:$((PORT_BASE+4)) --gitea-addr 127.0.0.1:$((PORT_BASE+5)) \
    --forgejo-addr 127.0.0.1:$((PORT_BASE+6)) --bitbucketdatacenter-addr 127.0.0.1:$((PORT_BASE+7)) \
    > "$data/server.log" 2>&1 &
  scm_pid=$!
  for _ in $(seq 1 60); do
    curl -fsS "http://127.0.0.1:$PORT_BASE/healthz" >/dev/null 2>&1 && return 0
    kill -0 "$scm_pid" 2>/dev/null || break
    sleep 1
  done
  cat "$data/server.log"; echo "scmserver did not start"; exit 1
}

run() { # version repeat latency
  local v=$1 rep=$2 lat=$3 dir="$work/$1" tmp="$work/tmp-$1-$2"
  [ "$lat" = 0 ] && lat=""
  mkdir -p "$tmp"
  start_scm "$work/scm-$v-$rep"
  echo "== $v repeat $rep latency ${lat:-0}"
  (cd "$dir" && PATH="$dir/hack/git:$PATH" TMPDIR="$tmp" \
    PROMOTER_TEST_SCM_PROVIDER=github \
    PROMOTER_TEST_SCM_ADMIN_URL="http://127.0.0.1:$PORT_BASE" \
    PROMOTER_TEST_SCM_CA_FILE="$work/scm-$v-$rep/ca.pem" \
    PROMOTER_TEST_SCM_TOKEN=dev-token \
    KUBEBUILDER_ASSETS="$assets" \
    PROMOTER_PERF=1 PROMOTER_PERF_K="$PERF_K" PROMOTER_PERF_ROUNDS="$PERF_ROUNDS" \
    PROMOTER_PERF_PHASES="$PERF_PHASES" PROMOTER_PERF_BURST="$PERF_BURST" PROMOTER_PERF_BURST_GAP="$PERF_BURST_GAP" \
    PROMOTER_PERF_LATENCY="$lat" \
    PROMOTER_PERF_OUT="$OUT/$v.jsonl" PROMOTER_PERF_ERRLOG="$OUT/$v-$rep-lat${lat:-0}-errors.log" \
    PROMOTER_PERF_SCM_BYTES_LOG="$work/scm-$v-$rep/gitbin/bytes.log" \
    PROMOTER_PERF_PPROF_DIR="${PERF_PPROF:+$OUT/pprof/$v-$rep}" \
    PROMOTER_PERF_VERSION="$v" PROMOTER_PERF_DIAG_OUT="${PERF_DIAG:+$OUT/diag.jsonl}" \
    go tool ginkgo --label-filter=perf --timeout 3h internal/controller/ > "$OUT/$v-$rep-lat${lat:-0}.log" 2>&1) \
    || { echo "$v repeat $rep failed; see $OUT/$v-$rep-lat${lat:-0}.log"; tail -40 "$OUT/$v-$rep-lat${lat:-0}.log"; exit 1; }
  kill "$scm_pid"; wait "$scm_pid" 2>/dev/null || true; scm_pid=
  rm -rf "$tmp" "$work/scm-$v-$rep"
}

for rep in $(seq 1 "$REPEATS"); do
  for lat in ${PERF_LATENCIES//,/ }; do
    run base "$rep" "$lat"
    run head "$rep" "$lat"
  done
done

python3 hack/bench/e2e-compare.py "$OUT/base.jsonl" "$OUT/head.jsonl" | tee "$OUT/compare.md"
echo "results in $OUT"
