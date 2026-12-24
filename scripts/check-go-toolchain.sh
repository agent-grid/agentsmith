#!/bin/sh
# Fails when a built binary reports an older Go toolchain than the `toolchain`
# directive in go.mod (the patched release this repo pins; see GO-2026-6859).
# Paths may contain spaces. Anything that is not a plain release version
# (go1.X.Y, optionally with GOEXPERIMENT flags) fails closed.
#
# usage: scripts/check-go-toolchain.sh <binary>...
#   GO  the go command that reads the binaries (default: go), as in the Makefile
# tests: sh scripts/check-go-toolchain_test.sh, sh scripts/make-dist-go_test.sh
set -eu

root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
want=$(awk '$1 == "toolchain" { sub(/^go/, "", $2); print $2 }' "$root/go.mod")
case $want in
'' | *[!0-9.]* | .* | *.)
	echo "check-go-toolchain: no usable toolchain directive in go.mod" >&2
	exit 2
	;;
esac
[ "$#" -gt 0 ] || {
	echo "usage: $0 <binary>..." >&2
	exit 2
}

for bin in "$@"; do
	# The first line of `go version -m` is "<path>: go1.X.Y". The path may hold
	# spaces or even ": go1.9.9", so match the version at the end of the line.
	line=$("${GO:-go}" version -m -- "$bin" | sed -n '1p')
	got=$(printf '%s\n' "$line" | sed -n 's/^.*: go\([0-9][0-9]*\.[0-9][0-9]*\(\.[0-9][0-9]*\)\{0,1\}\)\( X:[^ ]*\)\{0,1\}$/\1/p')
	if [ -z "$got" ]; then
		echo "check-go-toolchain: unrecognized Go version for $bin: $line" >&2
		exit 1
	fi
	oldest=$(printf '%s\n%s\n' "$want" "$got" | sort -V | sed -n '1p')
	if [ "$oldest" != "$want" ]; then
		echo "check-go-toolchain: $bin was built with go$got, older than go$want" >&2
		exit 1
	fi
	echo "check-go-toolchain: $bin go$got (>= go$want)"
done
