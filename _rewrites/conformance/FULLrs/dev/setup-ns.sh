#!/usr/bin/env bash
# Usage: dev/setup-ns.sh <ns>
# Creates an isolated sandbox for one agent on the shared devcluster:
#  - namespace <ns> with a ControllerConfiguration copy whose spec.instanceID is <ns>
#  - kubeconfig scratch/<ns>.kubeconfig whose current context's namespace is <ns> (= controller namespace)
#  - copies of the remote-cluster kubeconfig Secrets default/dev, default/staging into <ns>, labelled with the
#    instance ID (rule C-70: kubeconfig Secrets live in the controller namespace)
# Every object you create for tests MUST carry the label promoter.argoproj.io/instance-id: <ns>.
set -euo pipefail
NS="$1"
W="$(cd "$(dirname "$0")/../.." && pwd)"
K="$W/tools/k8s/kubectl"
SRC="$W/scratch/dev/main.kubeconfig"
KC="$W/scratch/$NS.kubeconfig"
cp -f "$SRC" "$KC"
"$K" --kubeconfig "$KC" config set-context --current --namespace="$NS" >/dev/null
"$K" --kubeconfig "$KC" create namespace "$NS" --dry-run=client -o yaml | "$K" --kubeconfig "$KC" apply -f - >/dev/null
python3 - "$W/tools/controllerconfiguration.yaml" "$NS" > "$W/scratch/$NS-cc.yaml" <<'PY'
import sys, yaml
d = yaml.safe_load(open(sys.argv[1]))
d["metadata"] = {"name": "promoter-controller-configuration", "namespace": sys.argv[2]}
d["spec"]["instanceID"] = sys.argv[2]
print(yaml.safe_dump(d))
PY
"$K" --kubeconfig "$KC" apply -f "$W/scratch/$NS-cc.yaml" >/dev/null
for s in dev staging; do
  if "$K" --kubeconfig "$KC" -n default get secret "$s" >/dev/null 2>&1; then
    "$K" --kubeconfig "$KC" -n default get secret "$s" -o json | python3 -c "
import json,sys; d=json.load(sys.stdin); m=d['metadata']
d['metadata']={'name':m['name'],'namespace':'$NS','labels':dict(m.get('labels',{}),**{'promoter.argoproj.io/instance-id':'$NS'})}
print(json.dumps(d))" | "$K" --kubeconfig "$KC" apply -f - >/dev/null
  fi
done
echo "export KUBECONFIG=$KC SSL_CERT_FILE=$W/scratch/dev/scm-ca.pem GIT_SSL_CAINFO=$W/scratch/dev/scm-ca.pem"
