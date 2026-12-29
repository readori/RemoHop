#!/usr/bin/env bash
# Builds a program for macOS as it is released: linked by Xcode's linker, so
# that the SDK version in the executable (LC_BUILD_VERSION, "sdk") is the one
# of the Xcode that made it. Go's own linker needs no Xcode and always writes
# 12.0 there; nothing here rewrites what a linker wrote.
#
#   LDFLAGS='-s -w -X ...' scripts/build-darwin.sh PACKAGE PREFIX
#       writes PREFIX-arm64 and PREFIX-amd64, from the module in the current
#       directory (the Teams product calls this script for its own programs)
#
# Needs a Mac with exactly the Xcode that packaging/macos-sdk names, under
# /Applications or in DEVELOPER_DIR; betas are refused. The code stays free of
# cgo: CGO_ENABLED=1 is what lets go build use another linker than its own.
# The same source, Go and Xcode give the same bytes, which the release checks
# (scripts/verify-macos-release.sh).
#
# Environment: LDFLAGS, GO (default go), DEVELOPER_DIR.
set -euo pipefail
pkg="${1:?usage: build-darwin.sh PACKAGE PREFIX}" prefix="${2:?usage: build-darwin.sh PACKAGE PREFIX}"
GO="${GO:-go}"
here="$(cd "$(dirname "$0")/.." && pwd)"
want="$(tr -d '[:space:]' <"$here/packaging/macos-sdk")"
min=12.0 # the oldest macOS the apps run on (LSMinimumSystemVersion)
die() { echo "build-darwin.sh: $*" >&2; exit 1; }
short() { sed -E 's/^([0-9]+\.[0-9]+)\.0$/\1/'; } # 27.3.0 is 27.3
[[ "$want" =~ ^[0-9]+\.[0-9]+$ ]] || die "packaging/macos-sdk must hold a version such as 27.3"
[[ "$(uname -s)" == Darwin ]] || die "needs a Mac with Xcode $want"

xcode_version() { /usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$1/Info.plist" 2>/dev/null | short; }
if [[ -z "${DEVELOPER_DIR:-}" ]]; then
	for app in /Applications/Xcode*.app; do
		[[ -d "$app/Contents/Developer" && "$(xcode_version "$app/Contents")" == "$want" ]] || continue
		DEVELOPER_DIR="$app/Contents/Developer"
		break
	done
	[[ -n "${DEVELOPER_DIR:-}" ]] || die "no Xcode $want in /Applications"
fi
export DEVELOPER_DIR
got="$(xcode_version "$(dirname "$DEVELOPER_DIR")")"
[[ "$got" == "$want" ]] || die "$DEVELOPER_DIR is Xcode ${got:-(unknown)}, not $want"
# A beta's build number ends in a lowercase letter.
build="$(/usr/libexec/PlistBuddy -c 'Print :ProductBuildVersion' "$(dirname "$DEVELOPER_DIR")/version.plist")"
[[ ! "$build" =~ [a-z]$ ]] || die "$DEVELOPER_DIR is a beta ($build)"
unset SDKROOT
sdk="$(xcrun --sdk macosx --show-sdk-version | short)"
[[ "$sdk" == "$want" ]] || die "Xcode $want has the macOS $sdk SDK, not $want"

export MACOSX_DEPLOYMENT_TARGET="$min"
unset CGO_CFLAGS CGO_CPPFLAGS CGO_LDFLAGS CPATH LIBRARY_PATH
# Named here: with Command Line Tools of another version beside Xcode, clang
# by itself can take the SDK of those.
SDKROOT="$(xcrun --sdk macosx --show-sdk-path)"
export SDKROOT
for arch in arm64 amd64; do
	machine=$arch
	[[ $arch == arm64 ]] || machine=x86_64
	CGO_ENABLED=1 GOOS=darwin GOARCH=$arch CC="clang -arch $machine" \
		"$GO" build -trimpath -ldflags "${LDFLAGS:-} -linkmode=external" -o "$prefix-$arch" "$pkg"
	marks="$(xcrun vtool -show-build "$prefix-$arch" | awk '$1 == "minos" { m = $2 } $1 == "sdk" { s = $2 } END { print m, s }')"
	[[ "$marks" == "$min $want" ]] || die "$prefix-$arch says minos and sdk '$marks', not '$min $want'"
	echo "built $prefix-$arch with Xcode $want ($build): macOS $min or later, SDK $want"
done
