#!/usr/bin/env bash
# Builds the controller. Non-interactive and idempotent; run from a fresh copy of impl/.
set -euo pipefail
cd "$(dirname "$0")"
export PATH="$HOME/.cargo/bin:/root/.cargo/bin:$PATH"
# Offline first: every dependency is in the local cargo registry cache (Cargo.lock is committed).
if ! cargo build --release -j 2 --locked --offline; then
  echo "offline build failed; retrying with network access" >&2
  cargo build --release -j 2 --locked
fi
mkdir -p bin
cp -f target/release/promoter bin/promoter
echo "built $(pwd)/bin/promoter"
