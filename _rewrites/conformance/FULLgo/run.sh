#!/usr/bin/env bash
# Starts the controller. Environment (common.md C-1..C-9): KUBECONFIG, PROMOTER_WEBHOOK_RECEIVER_ADDR,
# SSL_CERT_FILE, GIT_SSL_CAINFO, all passed through unchanged. The working directory is NOT changed, so relative
# paths in those variables keep working.
exec "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/bin/promoter" "$@"
