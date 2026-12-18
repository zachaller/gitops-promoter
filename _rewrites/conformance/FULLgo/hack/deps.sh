#!/usr/bin/env bash
# After adding an import of a new third-party module: pins every module whose required version is not in the
# offline cache to the newest cached version, until `go build ./...` stops complaining. Do NOT run `go mod tidy`.
set -u
cd "$(dirname "$0")/.."
. hack/env.sh
M=/root/go/pkg/mod/cache/download
for i in $(seq 1 40); do
  out=$(go build ./... 2>&1)
  mods=$(echo "$out" | grep -oE '[^ :]+@v[^ :]+: reading file' | sed 's/: reading file//' | sort -u)
  [ -z "$mods" ] && break
  for mv in $mods; do
    mod=${mv%@*}
    esc=$(echo "$mod" | sed -E 's/([A-Z])/!\L\1/g')
    v=$(ls "$M/$esc/@v/" 2>/dev/null | grep '\.zip$' | sed 's/\.zip$//' | sort -V | tail -1)
    if [ -n "$v" ]; then echo "pin $mod@$v"; go mod edit -require="$mod@$v"; else echo "no cached version of $mod"; fi
  done
done
go build ./... && echo "deps OK"
