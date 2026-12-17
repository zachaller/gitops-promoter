#!/usr/bin/env bash
# Run a test command under the machine-wide concurrency cap, in an isolated network namespace.
# Holds one of VERIFY_SLOTS (default 2) lock slots for the duration, so verifications and rewriters'
# scratch envtest runs together never exceed the cap; netns.sh keeps fixed test ports from colliding.
# Usage: hack/blindrewrite/slot.sh <command> [args...]
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
slots="${VERIFY_SLOTS:-2}"; lockdir="${BLIND_LOCKDIR:-/tmp/blindrewrite-slots}"; mkdir -p "$lockdir"
while true; do
  for i in $(seq 1 "$slots"); do
    exec 9>"$lockdir/slot$i"
    if flock -n 9; then
      echo "[slot $i/$slots] $*" >&2
      # 9>&-: test processes must not inherit the lock, or an orphaned etcd/apiserver holds the slot forever.
      GOPROXY=off GOFLAGS="${GOFLAGS:-}" "$here/netns.sh" "$@" 9>&-; rc=$?
      exit $rc
    fi
    exec 9>&-
  done
  sleep 10
done
