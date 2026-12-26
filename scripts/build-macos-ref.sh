#!/usr/bin/env bash
# Builds the unsigned macOS programs of a release into DIR, on a Mac with the
# Xcode of packaging/macos-sdk:
#
#   VERSION=v1.2.3 scripts/build-macos-ref.sh DIR
#     DIR/remohop-darwin-arm64, DIR/remohop-darwin-amd64   the command-line program
#     DIR/quick/macos/*.app                                the two apps
#
# The release compares the files that the CI repository signed with these
# (scripts/verify-macos-release.sh).
set -euo pipefail
dir="${1:?usage: VERSION=vX.Y.Z scripts/build-macos-ref.sh DIR}"
: "${VERSION:?set VERSION}"
cd "$(dirname "$0")/.."
mkdir -p "$dir"
dir="$(cd "$dir" && pwd)"
LDFLAGS="-s -w -X github.com/readori/RemoHop/internal/cli.Version=$VERSION" \
	scripts/build-darwin.sh ./cmd/remohop "$dir/remohop-darwin"
MACOS_LINKER=xcode OUT="$dir/quick" TARGETS=macos sh packaging/quick/build.sh
