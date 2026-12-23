#!/usr/bin/env bash
# CI and releases build on Linux. A separate workflow can smoke-test a published version on macOS.
set -euo pipefail

version=${1:?usage: build-macos-arm64.sh <version-or-commit-sha>}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Zig bundles a Darwin cross-compiler and libc headers for Linux hosts.
zig_version=0.15.2
zig_sha256=958ed7d1e00d0ea76590d27666efbf7a932281b3d7ba0c6b01b0ff26498f667f
curl -fsSL --retry 3 --connect-timeout 20 --speed-limit 1024 --speed-time 30 --max-time 900 \
  "https://ziglang.org/download/$zig_version/zig-aarch64-linux-$zig_version.tar.xz" \
  -o "$work/zig.tar.xz"
echo "$zig_sha256  $work/zig.tar.xz" | sha256sum --check
tar -xJf "$work/zig.tar.xz" -C "$work" --strip-components=1

# Compile sqlite-vec against the same SQLite version that go-sqlite3 embeds.
sqlite=$(go mod download -json github.com/mattn/go-sqlite3 | jq -er .Dir)
mkdir -p "$work/include/mach"
ln -s "$sqlite/sqlite3-binding.h" "$work/include/sqlite3.h"

# Zig ships the types and libSystem symbol but lacks the Mach declaration
# used by the Prometheus process memory collector.
cat > "$work/include/mach/mach_vm.h" <<'HEADER'
#include <mach/vm_region.h>
kern_return_t mach_vm_region(vm_map_read_t, mach_vm_address_t *, mach_vm_size_t *,
    vm_region_flavor_t, vm_region_info_t, mach_msg_type_number_t *, mach_port_t *);
HEADER

# sqlite-vec references symbols from a separate cgo package. Allow these
# during cgo's per-package link, then resolve them in Go's final link.
mkdir -p dist
binary=dist/memory-service
CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 \
  CC="$work/zig cc -target aarch64-macos" \
  CGO_CFLAGS="-I$work/include -O2 -g" \
  CGO_LDFLAGS="-Wl,-undefined,dynamic_lookup" \
  go build -buildvcs=false -tags "sqlite_fts5 sqlite_json" \
    -ldflags "-linkmode internal -X main.Version=$version" -o "$binary" .

# Linux cannot execute Mach-O. Check the target, version and SQLite linkage.
file -b "$binary" | grep -E '^Mach-O 64-bit.*arm64'
go version -m "$binary" | grep -F "main.Version=$version"
go tool nm "$binary" > "$work/symbols"
grep -E ' T _sqlite3_open_v2$' "$work/symbols"
grep -E ' T _sqlite3_vec_init$' "$work/symbols"
if grep -E ' U _sqlite3_' "$work/symbols"; then
  echo "Unexpected dynamic SQLite dependency" >&2
  exit 1
fi
