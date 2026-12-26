#!/usr/bin/env bash
# internal/quic-go is a copy of quic-go with a small change; its README.md says
# which and why. This script makes, checks and tests the copy. Its version is
# the one in go.mod, where the test that has the copy talk to the original
# needs it anyway.
#
# Usage: scripts/quic-go.sh update   make the copy again (after a new version in go.mod)
#        scripts/quic-go.sh check    fail unless the copy is quic-go plus the change
#        scripts/quic-go.sh test     run quic-go's own tests with the change applied
#        scripts/quic-go.sh vuln     fail on a known vulnerability in the copied packages
set -euo pipefail
cd "$(dirname "$0")/.."

module=github.com/quic-go/quic-go
copy=internal/quic-go
renamed=github.com/readori/RemoHop/$copy
# What is RemoHop's own in the copy; remohop.patch is the change to quic-go's files.
ours=(README.md remohop.patch remohop_test.go internal/congestion/loss_gate.go internal/congestion/loss_gate_test.go)

go mod download "$module"
src=$(go list -m -f '{{.Dir}}' "$module")
version=$(go list -m -f '{{.Version}}' "$module")
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# The packages the library is made of, on every system it may be built for.
packages() {
	local os
	for os in linux windows darwin freebsd android ios; do
		GOOS=$os GOARCH=arm64 go list -deps -f '{{with .Module}}{{.Path}}{{end}} {{.ImportPath}}' "$module"
	done | sed -n "s#^$module ##p" | sort -u
}

# What an import line has in front of the path.
import='^((import )?[[:space:]]*([A-Za-z_.]+ )?")'

# rename FROM TO DIR: another import path, in import lines only.
rename() {
	find "$3" -name '*.go' -exec sed -i.orig -E "s#$import$1([/\"])#\1$2\4#" {} +
	find "$3" -name '*.orig' -delete
	gofmt -w "$3"
}

# change DIR: apply remohop.patch to the quic-go in DIR.
change() {
	local patch=$PWD/$copy/remohop.patch
	(cd "$1" && GIT_CEILING_DIRECTORIES=$(dirname "$1") git apply "$patch") || {
		echo "remohop.patch does not fit quic-go $version: make the change by hand and write the patch again" >&2
		exit 1
	}
}

# build DIR: the copy as it has to be, with the files of ours as they are.
build() {
	local p f d
	for p in $(packages); do
		d=$1/${p#"$module"}
		mkdir -p "$d"
		for f in "$src/${p#"$module"}"/*.go; do
			case $f in *_test.go | */mockgen.go) ;; *) cp "$f" "$d/" ;; esac
		done
	done
	cp "$src/LICENSE" "$1/"
	chmod -R u+w "$1"
	change "$1"
	rename "$module" "$renamed" "$1"
	for f in "${ours[@]}"; do cp "$copy/$f" "$1/$f"; done
}

case "${1-}" in
update)
	build "$tmp/copy"
	rm -r "$copy"
	cp -R "$tmp/copy" "$copy"
	echo "$copy is quic-go $version with remohop.patch"
	;;
check)
	build "$tmp/copy"
	diff -r "$tmp/copy" "$copy" || {
		echo "$copy is not quic-go $version with remohop.patch: run scripts/quic-go.sh update" >&2
		exit 1
	}
	if grep -rlE --include='*.go' "$import$module[/\"]" . | grep -vxF "./$copy/remohop_test.go"; then
		echo "the files above use quic-go itself; RemoHop's is $renamed" >&2
		exit 1
	fi
	echo "$copy is quic-go $version with remohop.patch"
	;;
test)
	cp -R "$src" "$tmp/quic-go"
	chmod -R u+w "$tmp/quic-go"
	change "$tmp/quic-go"
	cp "$copy"/internal/congestion/loss_gate*.go "$tmp/quic-go/internal/congestion/"
	rename "$renamed" "$module" "$tmp/quic-go/internal/congestion"
	cd "$tmp/quic-go"
	# Switched off, the sender is quic-go's: its tests hold as they are.
	REMOHOP_QUIC_LOSS_GATE=0 go test -skip LossGate ./internal/congestion
	# Switched on, everybody else's do.
	go test -run LossGate ./internal/congestion
	go test $(go list . ./internal/... ./integrationtests/self | grep -v /internal/congestion$)
	;;
vuln)
	# govulncheck knows vulnerable code by the path of its module, which the
	# copy does not have: it is asked about the packages the copy was made
	# from. (What it reports without a package is in others, such as http3.)
	GOBIN=$tmp go install golang.org/x/vuln/cmd/govulncheck@v1.10.0
	for os in linux windows darwin; do
		GOOS=$os "$tmp/govulncheck" -scan=package -format json "$module" |
			jq -r --arg m "$module" '.finding // empty | select(.trace[0].module == $m and .trace[0].package)
				| .osv + " in " + .trace[0].package + ", fixed in " + (.fixed_version // "no version yet")'
	done | sort -u >"$tmp/found"
	if [ -s "$tmp/found" ]; then
		echo "known vulnerabilities in quic-go $version, and so in $copy:" >&2
		cat "$tmp/found" >&2
		exit 1
	fi
	echo "no known vulnerability in the packages of quic-go $version that $copy has"
	;;
*)
	sed -n '/^# Usage/,/vuln/s/^# //p' "$0" >&2
	exit 2
	;;
esac
