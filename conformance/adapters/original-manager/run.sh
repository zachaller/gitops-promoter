#!/usr/bin/env bash
# Starts the original gitops-promoter controller binary for the black-box controller conformance suite.
# Build it first: go build -o bin/promoter ./cmd
# git authenticates through promoter_askpass.sh, which the container image puts on PATH; do the same here.
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../../.." && pwd)"
bin="${PROMOTER_BIN:-$root/bin/promoter}"
export PATH="$root/hack/git:$PATH"
exec "$bin" controller \
  --webhook-receiver-bind-address="${PROMOTER_WEBHOOK_RECEIVER_ADDR:-:3333}" \
  --metrics-bind-address=0 --health-probe-bind-address=0 --zap-log-level=info
