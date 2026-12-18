#!/usr/bin/env bash
# Run the black-box controller conformance suite against an implementation.
#
# Usage: conformance/controllers/run.sh '<command that starts the implementation>' [ginkgo flags...]
#   e.g. conformance/controllers/run.sh conformance/adapters/original-manager/run.sh --focus=TimedCommitStatus
#
# The implementation command is run with `bash -c` from the repository root, once per Ginkgo process
# (plus extra copies for instance-ID scenarios); see harness_test.go for the environment it gets.
# Env: CONFORMANCE_PROCS (Ginkgo processes, default 1), CONFORMANCE_LOG_DIR (default: a new temp dir),
#      KUBEBUILDER_ASSETS (default: bin/k8s/1.37.0-linux-amd64), PROMOTER_TEST_SCM_PROVIDER (default github).
# The run happens in its own network namespace (hack/blindrewrite/netns.sh), so several runs can share a machine.
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
impl="${1:?usage: run.sh '<impl command>' [ginkgo flags...]}"
shift
cd "$root"
[[ -x bin/scm-server ]] || go build -o bin/scm-server ./test/scmserver/cmd
export CONFORMANCE_IMPL="$impl"
export CONFORMANCE_LOG_DIR="${CONFORMANCE_LOG_DIR:-$(mktemp -d)}"
export KUBEBUILDER_ASSETS="${KUBEBUILDER_ASSETS:-$root/bin/k8s/1.37.0-linux-amd64}"
mkdir -p "$CONFORMANCE_LOG_DIR"
echo "conformance logs: $CONFORMANCE_LOG_DIR" >&2
go tool ginkgo build ./conformance/controllers/ >/dev/null
exec hack/blindrewrite/netns.sh go tool ginkgo -procs="${CONFORMANCE_PROCS:-1}" -v --timeout 120m \
  --output-dir="$CONFORMANCE_LOG_DIR" --json-report=report.json "$@" ./conformance/controllers/
