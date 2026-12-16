#!/usr/bin/env bash
# Builds the Go WebAssembly module and copies Go's JS support file next to it.
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p build
GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o build/app.wasm .
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" build/
# worker.mjs counts entries into Go through this private method, and if it were
# renamed the count would just stay at zero.
grep -q '_resume() {' build/wasm_exec.js || { echo "build/wasm_exec.js has no _resume: see startGo in worker.mjs" >&2; exit 1; }
raw=$(wc -c < build/app.wasm | tr -d ' ')
gz=$(gzip -9 -c build/app.wasm | wc -c | tr -d ' ')
echo "build/app.wasm: $raw bytes ($gz bytes gzipped)"
