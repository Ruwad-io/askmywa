#!/usr/bin/env bash
# Rebuild internal/transcribe/tinyasr.wasm from TinyASR's published source.
#
# The source (Apache-2.0) comes from the `tinyasr` source package on PyPI,
# which carries an unmodified copy of github.com/dkaraush/tinyasr at commit
# c2e03f26442ab2e4b9e14c3919a85eede2f86d84: only its vendor/tinyasr folder is
# used. The models it reads are listed in internal/transcribe/packs.go.
#
# Needs: curl, cargo, and `rustup target add wasm32-unknown-unknown`.
set -euo pipefail

version=0.3.0
sha256=f8ee595559ce0f1f31f306cd034729702e20e52aca6d21ef5a403d64b86402ec
url=https://files.pythonhosted.org/packages/26/3b/a3986473ee202cb0c724e6d24e292563badd2df85234e1ee20a7fd3adb1d/tinyasr-0.3.0.tar.gz

here=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
curl -fsSL -o "$work/src.tar.gz" "$url"
echo "$sha256  $work/src.tar.gz" | sha256sum -c -
tar -xzf "$work/src.tar.gz" -C "$work" "tinyasr-$version/vendor/tinyasr"
cd "$work/tinyasr-$version/vendor/tinyasr"
RUSTFLAGS="-C target-feature=+simd128 --remap-path-prefix=$PWD=tinyasr" CARGO_TARGET_DIR="$work/target" \
  cargo rustc --lib --release --features c-api --crate-type cdylib --target wasm32-unknown-unknown
install -m 0644 "$work/target/wasm32-unknown-unknown/release/tinyasr.wasm" "$here/internal/transcribe/tinyasr.wasm"
install -m 0644 LICENSE "$here/internal/transcribe/LICENSE-tinyasr"
sha256sum "$here/internal/transcribe/tinyasr.wasm"
