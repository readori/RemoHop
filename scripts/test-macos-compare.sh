#!/usr/bin/env bash
# Tries the release's comparison (scripts/machocmp) on the programs that
# scripts/build-macos-ref.sh wrote to DIR, on a Mac: signed ad hoc as the
# signing workflow signs them they must be accepted, and with one byte of the
# code changed before signing they must not. So a linker whose files the
# comparison cannot read shows before a release, not in it.
#
#   scripts/test-macos-compare.sh DIR
set -euo pipefail
ref="$(cd "${1:?usage: test-macos-compare.sh DIR}" && pwd)"
cd "$(dirname "$0")/.."
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/machocmp" ./scripts/machocmp
ents=packaging/quick/RemoHop.entitlements
sign() { codesign --force --sign - --options runtime "$@" 2>"$tmp/codesign.log" || { cat "$tmp/codesign.log" >&2; exit 1; }; }
# ticket APP: a stand-in for the notarization ticket that stapler adds after
# signing. The comparison wants the file there; what is in it is stapler's to check.
ticket() { printf 'stand-in ticket' >"$1/Contents/CodeResources"; }
# refused COMMAND...: it must fail, and because of the code.
refused() {
	local out
	! out="$("$@" 2>&1)" || return 1
	grep -q 'differs from the rebuild' <<<"$out" || { echo "$out" >&2; return 1; }
}
fail() { echo "test-macos-compare.sh: $*" >&2; exit 1; }
# flip FILE: changes one byte in the middle of the program's first slice.
flip() {
	python3 - "$1" <<'PY'
import struct, sys
with open(sys.argv[1], "r+b") as f:
    head = f.read(28)
    off, size = struct.unpack(">2I", head[16:24]) if head[:4] == b"\xca\xfe\xba\xbe" else (0, 4 << 20)
    f.seek(off + size // 4)
    b = f.read(1)
    f.seek(-1, 1)
    f.write(bytes([b[0] ^ 1]))
PY
}

cli() { "$tmp/machocmp" -runtime -id com.remohop.cli "$1" "$ref/remohop-darwin-arm64" "$ref/remohop-darwin-amd64"; }
lipo -create -output "$tmp/remohop" "$ref/remohop-darwin-arm64" "$ref/remohop-darwin-amd64"
cp "$tmp/remohop" "$tmp/changed"
sign --identifier com.remohop.cli "$tmp/remohop"
cli "$tmp/remohop" || fail "the signed remohop is not accepted"
flip "$tmp/changed"
sign --identifier com.remohop.cli "$tmp/changed"
refused cli "$tmp/changed" || fail "a changed remohop is not refused for its code"

while IFS='|' read -r name id exe; do
	app="$ref/quick/macos/$name.app"
	cmp_app() { "$tmp/machocmp" -runtime -id "$id" -entitlements "$ents" -app "$1" "$app"; }
	ditto "$app" "$tmp/good/$name.app"
	ditto "$app" "$tmp/bad/$name.app"
	sign --entitlements "$ents" "$tmp/good/$name.app"
	ticket "$tmp/good/$name.app"
	cmp_app "$tmp/good/$name.app" || fail "the signed $name.app is not accepted"
	flip "$tmp/bad/$name.app/Contents/MacOS/$exe"
	sign --entitlements "$ents" "$tmp/bad/$name.app"
	ticket "$tmp/bad/$name.app"
	refused cmp_app "$tmp/bad/$name.app" || fail "a changed $name.app is not refused for its code"
done <<'APPS'
RemoHop|com.remohop.quick|RemoHop
RemoHop Quick Support|com.remohop.quicksupport|RemoHop-QuickSupport
APPS
echo "the comparison accepts the signed programs and refuses changed ones"
