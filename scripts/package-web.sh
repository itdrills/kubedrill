#!/usr/bin/env bash
# Builds build/web and packs the browser module for a release:
# build/kubedrill_<version>_web.tar.gz
# Usage: scripts/package-web.sh <version>
set -euo pipefail
cd "$(dirname "$0")/.."
VERSION="${1:?version required}"
command -v brotli >/dev/null || { echo "error: brotli is required" >&2; exit 1; }
OUT=build/web ./scripts/build-wasm.sh
name="kubedrill_${VERSION}_web"
stage="build/${name}"
rm -rf "$stage"
mkdir -p "$stage"
cp build/web/{kubedrill.wasm.gz,kubedrill.wasm.br,kubedrill.mjs,kubedrill.d.mts,memfs.mjs,wasm_exec.js} web/LICENSE.wasm_exec LICENSE docs/browser.md "$stage/"
tar -C build -czf "build/${name}.tar.gz" "$name"
rm -rf "$stage"
ls -l "build/${name}.tar.gz"
