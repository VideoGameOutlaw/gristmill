#!/bin/sh
# Builds the page into web/dist: the store as WebAssembly, Go's loader and
# the static files. Runs from any directory.
set -eu
cd "$(dirname "$0")/.."
mkdir -p web/dist
GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o web/dist/gristmill.wasm ./cmd/wasm
root=$(go env GOROOT)
if [ -f "$root/lib/wasm/wasm_exec.js" ]; then
  cp "$root/lib/wasm/wasm_exec.js" web/dist/wasm_exec.js
else
  cp "$root/misc/wasm/wasm_exec.js" web/dist/wasm_exec.js
fi
cp web/index.html web/app.js web/style.css web/dist/
ls -l web/dist/gristmill.wasm
