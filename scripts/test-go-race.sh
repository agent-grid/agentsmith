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

# Discover the actual race-enabled suite, including external-package tests.
# Hash whole names to keep subtests together and avoid changing a test's
# lane when unrelated tests are added. Use one pattern and its complement.
listed=$(go test -race -list '^(Test|Fuzz|Example)' ./internal/server)
names=$(printf '%s\n' "$listed" | awk '/^(Test|Fuzz|Example)[[:alnum:]_]*$/')
pattern=
while IFS= read -r name; do
	[ -n "$name" ] || continue
	checksum=$(printf '%s' "$name" | cksum)
	if [ "$((${checksum%% *} % 2))" -eq 0 ]; then
		pattern="${pattern:+$pattern|}$name"
	fi
done <<EOF
$names
EOF
if [ -z "$pattern" ]; then
	echo "could not identify the first server race shard" >&2
	exit 1
fi
set -- -race -timeout 25m "$filter" "^($pattern)$" ./internal/server
if [ -z "${AGENTSMITH_RACE_TIMINGS:-}" ]; then
	exec go test "$@"
fi

# Keep raw runner output in a temporary file. Only the timing report is uploaded.
raw=$(mktemp)
trap 'rm -f "$raw"' EXIT
status=0
go test -json "$@" >"$raw" || status=$?
if ! go run "$(dirname "$0")/race-test-timings.go" "$AGENTSMITH_RACE_TIMINGS" "$status" <"$raw"; then
	echo "could not generate server race timing report" >&2
fi
exit "$status"
