#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
export PATH="/root/.cargo/bin:$PATH"
cargo build --release -j 2
