#!/usr/bin/env bash
# Build the ghr-collect release asset: a static linux/amd64 binary, reproducible from the same
# source and Go version. Prints its sha256 for COLLECTOR_SHA256 in runner-host-setup.sh.
# Creating the GitHub release and uploading the file is done by hand; this script makes no GitHub calls.
#   bash collector/release.sh <out-dir>   -> <out-dir>/ghr-collect-linux-amd64
set -euo pipefail

OUT=${1:?usage: release.sh <out-dir>}
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
cd "$(dirname "$0")"

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags='-s -w' \
  -o "$OUT/ghr-collect-linux-amd64" .

if command -v sha256sum >/dev/null; then sha256sum "$OUT/ghr-collect-linux-amd64"
else shasum -a 256 "$OUT/ghr-collect-linux-amd64"; fi
