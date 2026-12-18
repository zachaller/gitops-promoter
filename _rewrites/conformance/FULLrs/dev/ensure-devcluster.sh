#!/usr/bin/env bash
# Starts the shared devcluster once (ports 9200-9207, webhook 127.0.0.1:3533). Safe to call from several agents:
# a lock serialises callers, and a running devcluster (PID in scratch/devcluster.pid) is reused.
# NEVER stop it yourself; the lead stops it. Never call the SCM server's /api/reset.
set -euo pipefail
W="$(cd "$(dirname "$0")/../.." && pwd)"
mkdir -p "$W/scratch/dev"
exec 9>"$W/scratch/devcluster.lock"
flock 9
pidf="$W/scratch/devcluster.pid"
if [ -f "$pidf" ] && kill -0 "$(cat "$pidf")" 2>/dev/null && curl -sf http://127.0.0.1:9200/healthz >/dev/null; then
  echo "devcluster running (pid $(cat "$pidf"))"; exit 0
fi
nohup "$W/tools/devcluster" -full -dir "$W/scratch/dev" > "$W/scratch/dev.log" 2>&1 9>&- &
echo $! > "$pidf"
for i in $(seq 1 120); do
  grep -q "Environment is up" "$W/scratch/dev.log" 2>/dev/null && { echo "devcluster started (pid $(cat "$pidf"))"; exit 0; }
  sleep 1
done
echo "devcluster did not come up; see $W/scratch/dev.log" >&2; exit 1
