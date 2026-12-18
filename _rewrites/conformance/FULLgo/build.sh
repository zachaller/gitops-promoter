#!/usr/bin/env bash
# Builds the controller into bin/promoter (next to this script). Non-interactive and idempotent; works from any
# working directory. Uses only the local Go module cache (no network): the Go 1.27 toolchain and all modules are
# taken from it.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
MODCACHE="$(GOTOOLCHAIN=local GOFLAGS= go env GOMODCACHE)"
export GOPROXY="file://${MODCACHE}/cache/download${GOPROXY:+,$GOPROXY}"
export GOFLAGS="-p=2 -mod=mod"
export GOSUMDB=off
export GOTOOLCHAIN="${GOTOOLCHAIN_OVERRIDE:-go1.27.0}"
export CGO_ENABLED=0
mkdir -p bin
go build -ldflags="-s -w" -o bin/promoter.tmp ./cmd/promoter
mv -f bin/promoter.tmp bin/promoter
echo "built $(pwd)/bin/promoter"
