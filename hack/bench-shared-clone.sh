#!/usr/bin/env bash
# Runs BenchmarkSharedClone (internal/git/shared_clone_bench_test.go) against two versions of the
# repository and compares them with benchstat. The bench file is copied from this checkout into a
# worktree of each ref, so neither ref needs to contain it.
#
#   BASE_REF  baseline ref (default: upstream main, fetched from argoproj-labs)
#   HEAD_REF  ref under test (default: origin/claude/shared-git-clone)
#   COUNT     benchmark repetitions per version (default 6)
#   BENCH     -bench regexp (default SharedClone)
#   OUT       output directory (default ./bench-results)
#   Other BENCH_* variables are passed through (see the bench file).
#
# Two passes per version: a timing pass with the real git, and one counting pass (COUNT=1) with a
# wrapper that records each git subcommand. The wrapper costs a process per call, so its pass is kept
# out of the timing numbers.
set -euo pipefail

repo_root=$(git rev-parse --show-toplevel)
cd "$repo_root"
UPSTREAM=${UPSTREAM:-https://github.com/argoproj-labs/gitops-promoter}
if [ -z "${BASE_REF:-}" ]; then
  git fetch -q "$UPSTREAM" main
  BASE_REF=$(git rev-parse FETCH_HEAD)
fi
HEAD_REF=${HEAD_REF:-origin/claude/shared-git-clone}
COUNT=${COUNT:-6}
BENCH=${BENCH:-SharedClone}
OUT=${OUT:-$repo_root/bench-results}
mkdir -p "$OUT"

work=$(mktemp -d)
trap 'git -C "$repo_root" worktree remove --force "$work/base" 2>/dev/null || true; git -C "$repo_root" worktree remove --force "$work/head" 2>/dev/null || true; rm -rf "$work"' EXIT

real_git=$(command -v git)
mkdir -p "$work/bin"
sed -e "s#@CALLS@#$work/calls.log#" -e "s#@REAL_GIT@#$real_git#" hack/bench/git-wrapper.sh > "$work/bin/git"
chmod +x "$work/bin/git"
: > "$work/calls.log"

run() { # name ref
  local name=$1 ref=$2 dir="$work/$1"
  git worktree add -q --detach "$dir" "$ref"
  cp internal/git/shared_clone_bench_test.go "$dir/internal/git/"
  echo "== $name: $(git -C "$dir" log --oneline -1)" | tee "$OUT/$name.ref"
  (cd "$dir" && go test ./internal/git -run '^$' -bench "$BENCH" -benchtime=1x -count="$COUNT" -timeout 0 \
    | tee "$OUT/$name.txt")
  (cd "$dir" && PATH="$work/bin:$PATH" BENCH_REAL_GIT="$real_git" BENCH_GIT_CALLS="$work/calls.log" \
    go test ./internal/git -run '^$' -bench "$BENCH" -benchtime=1x -count=1 -timeout 0 \
    | tee "$OUT/$name-calls.txt")
}

run base "$BASE_REF"
run head "$HEAD_REF"

benchstat=(go run golang.org/x/perf/cmd/benchstat@latest)
"${benchstat[@]}" "$OUT/base.txt" "$OUT/head.txt" | tee "$OUT/benchstat.txt"
"${benchstat[@]}" "$OUT/base-calls.txt" "$OUT/head-calls.txt" > "$OUT/benchstat-calls.txt"
echo "results in $OUT"
