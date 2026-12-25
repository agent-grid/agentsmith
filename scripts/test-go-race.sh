#!/bin/sh
# Run one ordinary CI lane. Keep the 25-minute package timeout within the
# 30-minute job, including on small runners.
set -efu

# Leave SQLite's C code (translated to Go) and its C library out of race
# instrumentation: they took most of the race test time. Our own code, the
# standard library, database/sql and the SQLite driver stay instrumented, so a
# race in our code is still reported, around database calls included. Every go
# test call below passes the flags, so the packages are compiled once.
#
# Never widen this to modernc.org/...: the driver (modernc.org/sqlite and
# vtab) uses sync.Map, and the linker keeps one copy of a generic's code for the
# whole binary. An uninstrumented copy hides sync.Map's synchronization from the
# detector, which then reports false races in any code that uses one.
race_scope=
for package in sqlite/lib libc memory mathutil; do
	race_scope="$race_scope -gcflags=modernc.org/$package=-race=false"
done
# GOFLAGS could leave out more packages without a trace here.
case $(go env GOFLAGS) in
*gcflags*)
	echo "GOFLAGS must not set gcflags: it could turn off race checking for our own packages" >&2
	exit 2
	;;
esac
# The daily CI run checks SQLite too, and never reuses a cached result. It
# prints its slowest and skipped tests but keeps no timings: they would skew the
# lane weights.
if [ "${AGENTSMITH_RACE_SQLITE:-}" = true ]; then
	race_scope=-count=1
	AGENTSMITH_RACE_TIMINGS=${AGENTSMITH_RACE_TIMINGS:+/dev/null}
fi

case ${1:-} in
other)
	server=$(go list -race ./internal/server)
	packages=$(go list -race ./...)
	others=$(printf '%s\n' "$packages" | grep -Fvx "$server")
	# Go import paths and the race flags have no whitespace. Globbing is disabled above.
	# shellcheck disable=SC2086
	exec go test -race $race_scope -timeout 25m $others
	;;
compile)
	# For scripts/ci-warm-cache.sh: build every lane's test binaries with the
	# lanes' flags, but run and record no test.
	# shellcheck disable=SC2086 # The race flags are separate words.
	exec go test -race $race_scope -count=1 -exec true ./...
	;;
first|rest|third|fourth) lane=$1 ;;
*)
	echo "usage: $0 other|first|rest|third|fourth|compile" >&2
	exit 2
	;;
esac

here=$(cd "$(dirname "$0")" && pwd)
# shellcheck disable=SC2086 # The race flags are separate words.
listed=$(go test -race $race_scope -list '^(Test|Fuzz|Example)' ./internal/server)
pattern=$(printf '%s\n' "$listed" |
	go run "$here/server-race-shards.go" "$here/server-race-weights.json" "$lane")
# shellcheck disable=SC2086 # The race flags are separate words.
set -- -race $race_scope -timeout 25m -run "$pattern" ./internal/server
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
