#!/usr/bin/env bash
# Regenerates api/v1alpha1/zz_generated.deepcopy.go after a change to the API types.
set -eu
cd "$(dirname "$0")/.."
. hack/env.sh
CG=../scratch/cgen/controller-gen
"$CG" object paths=./api/...
