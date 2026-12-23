#!/bin/sh
# Run one ordinary CI lane. Keep the 25-minute package timeout within the
# 30-minute job, including on small runners.
set -efu

# Leave the third-party SQLite packages (C translated to Go) out of race
# instrumentation: they took most of the race test time. Our own code, the
# standard library and database/sql stay instrumented, so a race in our code is
# still reported, around database calls included. Every go test call below
# passes the flag, so the packages are compiled once.
race_scope='-gcflags=modernc.org/...=-race=false'
# GOFLAGS could leave out more packages without a trace here.
case $(go env GOFLAGS) in
*gcflags*)
	echo "GOFLAGS must not set gcflags: it could turn off race checking for our own packages" >&2
	exit 2
	;;
esac
# The daily CI run checks SQLite too, and never reuses a cached result. It
# writes no timings: they would skew the lane weights.
if [ "${AGENTSMITH_RACE_SQLITE:-}" = true ]; then
	race_scope=-count=1
	unset AGENTSMITH_RACE_TIMINGS
fi

case ${1:-} in
other)
	server=$(go list -race ./internal/server)
	packages=$(go list -race ./...)
	others=$(printf '%s\n' "$packages" | grep -Fvx "$server")
	# Go import paths have no whitespace. Globbing is disabled above.
	# shellcheck disable=SC2086
	exec go test -race "$race_scope" -timeout 25m $others
	;;
first|rest|third) lane=$1 ;;
*)
	echo "usage: $0 other|first|rest|third" >&2
	exit 2
	;;
esac

here=$(cd "$(dirname "$0")" && pwd)
listed=$(go test -race "$race_scope" -list '^(Test|Fuzz|Example)' ./internal/server)
pattern=$(printf '%s\n' "$listed" |
	go run "$here/server-race-shards.go" "$here/server-race-weights.json" "$lane")
set -- -race "$race_scope" -timeout 25m -run "$pattern" ./internal/server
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
