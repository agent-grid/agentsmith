#!/bin/sh
# Run one ordinary CI lane. Keep the 25-minute package timeout within the
# 30-minute job, including on small runners.
set -efu

case ${1:-} in
other)
	server=$(go list -race ./internal/server)
	packages=$(go list -race ./...)
	others=$(printf '%s\n' "$packages" | grep -Fvx "$server")
	# Go import paths have no whitespace. Globbing is disabled above.
	# shellcheck disable=SC2086
	exec go test -race -timeout 25m $others
	;;
first) filter=-run ;;
rest)  filter=-skip ;;
*)
	echo "usage: $0 other|first|rest" >&2
	exit 2
	;;
esac

# Match whole top-level tests, keeping their subtests together. The manifest
# balances race time. New tests, fuzz seeds and examples run in the complement.
pattern=$(awk '
	!/^Test[A-Za-z0-9_]+$/ || seen[$0]++ { print "invalid or duplicate test: " $0 > "/dev/stderr"; exit 1 }
	{ printf "%s%s", (NR == 1 ? "^(" : "|"), $0 }
	END { if (NR == 0) exit 1; print ")$" }
' scripts/server-race-first-shard.txt)
exec go test -race -timeout 25m "$filter" "$pattern" ./internal/server
