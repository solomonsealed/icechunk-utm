#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
mkdir -p build
GOWORK=off GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o build/app.wasm .
# Replace the destination atomically in case the toolchain file is read-only.
tmp=$(mktemp build/wasm_exec.XXXXXXXX)
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" "$tmp"
mv -f "$tmp" build/wasm_exec.js
