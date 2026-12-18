#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
export GOFLAGS="${GOFLAGS:--p=2}"
mkdir -p bin
go build -o bin/controller .
