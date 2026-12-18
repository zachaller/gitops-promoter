#!/usr/bin/env bash
# Usage: dev/run-local.sh <ns> [webhook-addr]   (default 127.0.0.1:0; only M3 may use 127.0.0.1:3533)
# Runs the DEBUG build (target/debug/promoter) as controller instance <ns> in the background.
# Prints the PID; logs go to scratch/<ns>.log. Stop it with: kill <PID>   (never pkill/killall).
set -euo pipefail
NS="$1"; ADDR="${2:-127.0.0.1:0}"
W="$(cd "$(dirname "$0")/../.." && pwd)"
export KUBECONFIG="$W/scratch/$NS.kubeconfig" SSL_CERT_FILE="$W/scratch/dev/scm-ca.pem" GIT_SSL_CAINFO="$W/scratch/dev/scm-ca.pem"
export PROMOTER_WEBHOOK_RECEIVER_ADDR="$ADDR" PROMOTER_LOG="${PROMOTER_LOG:-info}"
nohup "$W/impl/target/debug/promoter" > "$W/scratch/$NS.log" 2>&1 &
echo $!
