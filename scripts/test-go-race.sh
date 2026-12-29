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

# Two of the longest packages outside internal/server. race-server-eighth runs
# them side by side, so the second one costs it little.
store_and_burst="./internal/store ./internal/burst"

case ${1:-} in
other)
	# What other steps run. A package that they name but that is not in the list
	# is an error here, so that none is lost or run twice unnoticed.
	# shellcheck disable=SC2086 # The packages are separate words.
	elsewhere=$(go list -race ./internal/server $store_and_burst)
	packages=$(go list -race ./...)
	# Go starts packages in this order. web takes longest by far, so it goes first
	# and the others run beside it.
	others=$(printf '%s\n' "$packages" | ELSEWHERE=$elsewhere awk '
		BEGIN {n = split(ENVIRON["ELSEWHERE"], names, "\n"); for (i = 1; i <= n; i++) missing[names[i]] = skip[names[i]] = 1}
		$0 in skip {delete missing[$0]; next}
		/\/web$/ {print; next}
		{rest = rest $0 "\n"}
		END {
			printf "%s", rest
			for (name in missing) {print name " is not in the package list" | "cat >&2"; failed = 1}
			exit failed
		}')
	if [ -z "$others" ]; then
		echo "no packages found besides those of the other steps" >&2
		exit 1
	fi
	# Go import paths and the race flags have no whitespace. Globbing is disabled above.
	# shellcheck disable=SC2086
	exec go test -race $race_scope -timeout 25m $others
	;;
store-and-burst)
	# shellcheck disable=SC2086 # The race flags and packages are separate words.
	exec go test -race $race_scope -timeout 25m $store_and_burst
	;;
compile)
	# For scripts/ci-warm-cache.sh: build every lane's test binaries with the
	# lanes' flags, but run and record no test.
	# shellcheck disable=SC2086 # The race flags are separate words.
	exec go test -race $race_scope -count=1 -exec true ./...
	;;
first|rest|third|fourth|fifth|sixth|seventh|eighth) lane=$1 ;;
*)
	echo "usage: $0 other|store-and-burst|first|rest|third|fourth|fifth|sixth|seventh|eighth|compile" >&2
	exit 2
	;;
esac

here=$(cd "$(dirname "$0")" && pwd)
# shellcheck disable=SC2086 # The race flags are separate words.
listed=$(go test -race $race_scope -list '^(Test|Fuzz|Example)' ./internal/server)
patterns=$(printf '%s\n' "$listed" |
	go run "$here/server-race-shards.go" "$here/server-race-weights.json" "$lane")
# One filter per process below: a filter without a process would skip its tests.
filters=$(printf '%s\n' "$patterns" | grep -c . || :)
if [ "$filters" -ne 2 ]; then
	echo "the planner gave $((filters)) test filters for the 2 processes of lane $lane" >&2
	exit 1
fi

# The server tests run mostly one after another in a process and use little more
# than one core, so a lane runs its share in two processes side by side. Each has its
# own raw output and its own timing report: Go may take one from its cache.
timings=${AGENTSMITH_RACE_TIMINGS:-}
json=${timings:+-json}
raw=$(mktemp -d)
pids=
# Each process leads its own process group, so stopping it also stops the test
# binary that Go started. A shell ignores SIGINT and SIGQUIT in background
# commands, and Python ignores SIGPIPE: undo that for the tests.
own_group='import os, signal, sys
os.setpgid(0, 0)
for s in (signal.SIGINT, signal.SIGQUIT, signal.SIGPIPE):
    signal.signal(s, signal.SIG_DFL)
os.execvp(sys.argv[1], sys.argv[1:])'
# shellcheck disable=SC2329 # the traps call it
clean() {
	for pid in $pids; do
		kill -s KILL -- "-$pid" 2>/dev/null || kill -s KILL "$pid" 2>/dev/null || :
	done
	rm -rf "$raw"
}
trap clean EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

for process in 1 2; do
	pattern=$(printf '%s\n' "$patterns" | sed -n "${process}p")
	if [ -z "$pattern" ]; then # -run '' would run every test
		echo "no test filter for process $process of lane $lane" >&2
		exit 1
	fi
	# Each may run Go code on two cores at once. The tests rarely use the
	# second, so both together stay near the three cores a job may use.
	# shellcheck disable=SC2086 # The race flags are separate words.
	GOMAXPROCS=2 python3 -c "$own_group" go test $json -race $race_scope -timeout 25m \
		-run "$pattern" ./internal/server >"$raw/$process" &
	pids="$pids $!"
done

status=0
process=0
for pid in $pids; do
	process=$((process + 1))
	result=0
	wait "$pid" || result=$?
	# 1 is a normal failure. If a signal ended Go itself (Go exits with 2 on
	# some), its test binary may still run.
	[ "$result" -le 1 ] || kill -s KILL -- "-$pid" 2>/dev/null || :
	pids=${pids#" $pid"}
	echo "Server race tests, lane $lane, process $process of 2"
	if [ -z "$timings" ]; then
		cat "$raw/$process"
	else
		# The log gets a summary. If the process failed, it also gets the
		# package's own messages and the output of failed and unfinished tests.
		# The timing report is uploaded, never the raw output.
		# It also names slow tests without a weight, but not in the daily run,
		# where every test takes longer.
		report=$timings weights=
		if [ "$report" != /dev/null ]; then
			report=${timings%.json}-$process.json
			weights=$here/server-race-weights.json
		fi
		if ! go run "$here/race-test-timings.go" "$report" "$result" ${weights:+"$weights"} <"$raw/$process"; then
			echo "could not generate server race timing report" >&2
			[ "$result" = 0 ] || cat "$raw/$process"
		fi
	fi
	[ "$result" = 0 ] || status=$result
done
exit "$status"
