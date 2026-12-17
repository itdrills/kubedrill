#!/usr/bin/env bash
# Builds dist/kubedrill.wasm: the real kubectl plus the simulated cluster for
# the browser. Two modules do not compile for GOOS=js as published; they are
# copied at the versions pinned in go.mod, patched (wasm/patches) and used
# through a temporary go.mod, so the repository's go.mod stays untouched.
set -euo pipefail
cd "$(dirname "$0")/.."

GO="${GO:-go}"
OUT="${OUT:-dist}"
WORK="$OUT/wasm-build"
mkdir -p "$WORK" "$OUT"

# patch_module MODULE PATCH: copies MODULE and applies PATCH without fuzz.
patch_module() {
  local mod="$1" patch="$PWD/wasm/patches/$2" src dst
  src="$("$GO" list -m -f '{{.Dir}}' "$mod")"
  [ -n "$src" ] || { "$GO" mod download "$mod"; src="$("$GO" list -m -f '{{.Dir}}' "$mod")"; }
  dst="$WORK/$(basename "$mod")"
  chmod -R u+w "$dst" 2>/dev/null || true
  rm -rf "$dst"
  cp -R "$src" "$dst"
  chmod -R u+w "$dst"
  if ! patch --batch --forward --fuzz=0 --silent -d "$dst" -p1 < "$patch"; then
    echo "error: $2 does not apply to $mod $("$GO" list -m -f '{{.Version}}' "$mod")." >&2
    echo "Update the patch for this version, see docs/browser.md (Build)." >&2
    exit 1
  fi
}

patch_module github.com/moby/term moby-term.patch
patch_module k8s.io/kubectl kubectl.patch

MOD="$PWD/$WORK/wasm.mod"
cp go.mod "$MOD"
cp go.sum "${MOD%.mod}.sum"
"$GO" mod edit \
  -replace "github.com/moby/term=$PWD/$WORK/term" \
  -replace "k8s.io/kubectl=$PWD/$WORK/kubectl" "$MOD"

GOOS=js GOARCH=wasm "$GO" build -modfile "$MOD" -trimpath -ldflags="-s -w" -o "$OUT/kubedrill.wasm" ./cmd/kubedrill-wasm
cp "$("$GO" env GOROOT)/lib/wasm/wasm_exec.js" "$OUT/wasm_exec.js"
chmod u+w "$OUT/wasm_exec.js"
cp web/kubedrill.mjs web/kubedrill.d.mts web/memfs.mjs "$OUT/"

gzip -9 -n -k -f "$OUT/kubedrill.wasm"
if command -v brotli >/dev/null; then
  brotli -q "${BROTLI_QUALITY:-11}" -f -o "$OUT/kubedrill.wasm.br" "$OUT/kubedrill.wasm"
else
  echo "note: brotli not found, dist/kubedrill.wasm.br not written" >&2
fi
for f in "$OUT"/kubedrill.wasm "$OUT"/kubedrill.wasm.gz "$OUT"/kubedrill.wasm.br; do
  [ -f "$f" ] && printf '%-24s %9d bytes\n' "$(basename "$f")" "$(wc -c < "$f")"
done
