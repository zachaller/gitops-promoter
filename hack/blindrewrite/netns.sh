#!/usr/bin/env bash
# Run a command in its own network namespace with only loopback up, so test suites that bind fixed
# local ports (the controller suite uses 5000+N and 3333+N) can run concurrently without colliding.
# The command has no outside network: build/download anything it needs before calling this.
# Usage: hack/blindrewrite/netns.sh <command> [args...]
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
exec unshare -n bash -c 'python3 -I "$0" && exec "$@"' "$here/lo_up.py" "$@"
