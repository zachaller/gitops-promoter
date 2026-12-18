#!/usr/bin/env bash
# Runs the controller. Reads KUBECONFIG, PROMOTER_WEBHOOK_RECEIVER_ADDR, SSL_CERT_FILE, GIT_SSL_CAINFO from the
# environment (common.md C-1, C-7, C-8; git.md GIT-2).
here="$(cd "$(dirname "$0")" && pwd)"
bin="$here/bin/promoter"
[ -x "$bin" ] || bin="$here/target/release/promoter"
exec "$bin" "$@"
