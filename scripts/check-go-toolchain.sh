#!/bin/sh
# Fails when a built binary reports an older Go toolchain than the `toolchain`
# directive in go.mod (the patched release this repo pins; see GO-2026-6859).
#
# usage: scripts/check-go-toolchain.sh <binary>...
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
want=$(awk '$1 == "toolchain" { sub(/^go/, "", $2); print $2 }' "$root/go.mod")
if [ -z "$want" ]; then
  echo "check-go-toolchain: no toolchain directive in go.mod" >&2
  exit 2
fi
[ "$#" -gt 0 ] || { echo "usage: $0 <binary>..." >&2; exit 2; }

for bin in "$@"; do
  # First line of `go version -m` is "<path>: go1.X.Y".
  got=$(go version -m "$bin" | awk 'NR == 1 { sub(/^go/, "", $2); print $2 }')
  if [ -z "$got" ]; then
    echo "check-go-toolchain: cannot read the Go version of $bin" >&2
    exit 1
  fi
  oldest=$(printf '%s\n%s\n' "$want" "$got" | sort -V | head -n 1)
  if [ "$oldest" != "$want" ]; then
    echo "check-go-toolchain: $bin was built with go$got, older than go$want" >&2
    exit 1
  fi
  echo "check-go-toolchain: $bin go$got (>= go$want)"
done
