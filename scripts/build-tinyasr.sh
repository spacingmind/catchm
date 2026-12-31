#!/usr/bin/env bash
# Builds the TinyASR static library and puts it, with its headers, where
# internal/tinyasr (build tag "tinyasr") links it from. Needs git and Rust.
#
# From source at a pinned commit: the crates.io release (0.1.0) is under
# GPL-3.0, this one under Apache-2.0. Only the source is fetched, not the
# repository's 1 GB of models.
set -euo pipefail

commit=c2e03f26442ab2e4b9e14c3919a85eede2f86d84
root="$(cd "$(dirname "$0")/.." && pwd)"
src="$root/tmp/tinyasr-src"
lib="$root/internal/tinyasr/lib"

if [ "$(cat "$lib/commit" 2>/dev/null || true)" = "$commit" ] && [ -f "$lib/libtinyasr.a" ]; then
  echo "TinyASR $commit is already built"
  exit 0
fi

rm -rf "$src"
git init -q "$src"
git -C "$src" remote add origin https://github.com/dkaraush/tinyasr.git
git -C "$src" config core.autocrlf false
# On stdin: as arguments, Git Bash on Windows would turn these into paths
# under its own install folder.
printf '%s\n' /src /include /Cargo.toml /LICENSE | git -C "$src" sparse-checkout set --no-cone --stdin
git -C "$src" fetch -q --depth 1 --filter=blob:none origin "$commit"
git -C "$src" checkout -q FETCH_HEAD

# Panic messages would otherwise carry the builder's folders.
export CARGO_ENCODED_RUSTFLAGS="--remap-path-prefix=$src=tinyasr"
target=()
out="$src/target/release"
case "$(uname -s)" in
  # cgo links with MinGW on Windows, so the library must be built for it
  # and not for Rust's default there (MSVC).
  MINGW* | MSYS* | CYGWIN*)
    rustup target add x86_64-pc-windows-gnu
    target=(--target x86_64-pc-windows-gnu)
    unset CARGO_ENCODED_RUSTFLAGS # Git Bash's /d/… paths mean nothing to rustc
    out="$src/target/x86_64-pc-windows-gnu/release"
    ;;
esac
export MACOSX_DEPLOYMENT_TARGET="${MACOSX_DEPLOYMENT_TARGET:-11.0}"
(cd "$src" && cargo build --release --features c-api ${target[@]+"${target[@]}"})

mkdir -p "$lib"
cp "$out/libtinyasr.a" "$src/include/tinyasr.h" "$src/include/tinylid.h" "$src/LICENSE" "$lib/"

# Rust's own standard library carries LLVM bitcode, which is only for
# link-time optimization (done by now). cgo refuses to link objects that
# still have it, so take it out, with the objcopy that comes with Rust.
sysroot="$(rustc --print sysroot)"
objcopy="$(find "$sysroot/lib/rustlib/" -name 'rust-objcopy*' | head -n 1)"
# On macOS, rustup's copy doesn't find the libLLVM next to rustc by itself.
DYLD_FALLBACK_LIBRARY_PATH="$sysroot/lib" "${objcopy:-objcopy}" \
  --remove-section __LLVM,__bitcode --remove-section __LLVM,__cmdline \
  --remove-section .llvmbc --remove-section .llvmcmd "$lib/libtinyasr.a"

echo "$commit" > "$lib/commit"
echo "Built $lib/libtinyasr.a"
