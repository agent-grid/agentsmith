#!/bin/sh
# Exercise actual Go discovery and filters without running the repo suite.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
mkdir -p internal/server/child
echo 'module example.com/ci' >go.mod
cat >internal/server/server_test.go <<'EOF'
package server
import ("testing"; "fmt"; "os")
func TestMain(m *testing.M) { fmt.Println("TestMain"); os.Exit(m.Run()) }
func TestListed(t *testing.T) { t.Run("child", func(t *testing.T) {}) }
func TestSecond(t *testing.T) {}
func TestListedNew(t *testing.T) {}
func FuzzNew(f *testing.F) { f.Add(1); f.Fuzz(func(t *testing.T, i int) {}) }
func Example() {
	fmt.Println("example")
	// Output: example
}
EOF
cat >internal/server/external_test.go <<'EOF'
package server_test

import "testing"

func TestExternal(t *testing.T) {}
EOF
cat >internal/server/race_test.go <<'EOF'
//go:build race

package server

import "testing"

func TestRaceOnly(t *testing.T) {}
EOF
cat >internal/server/child/child_test.go <<'EOF'
//go:build race

package child
import "testing"
func TestChild(t *testing.T) {}
EOF

check() {
	lane=$1
	shift
	GOFLAGS=-v sh "$here/test-go-race.sh" "$lane" >out || { cat out; exit 1; }
	awk '/^TestMain$/ || /^=== RUN/ {print $NF}' out | sort >got
	printf '%s\n' "$@" | sort >want
	diff -u want got
}
# The expected selections are fixed independently of the implementation.
check first TestMain TestExternal TestListed TestListed/child TestRaceOnly TestSecond
check rest TestMain TestListedNew FuzzNew FuzzNew/seed#0 Example
check other TestChild

cat >internal/server/added_test.go <<'EOF'
package server

import "testing"

func TestAdded(t *testing.T) {}
EOF
check first TestMain TestExternal TestListed TestListed/child TestRaceOnly TestSecond
check rest TestMain TestAdded TestListedNew FuzzNew FuzzNew/seed#0 Example
# Timing mode still runs the selected tests and uploads no test output or
# arbitrary subtest names. Force fresh timing for this small fixture only.
GOFLAGS=-count=1 AGENTSMITH_RACE_TIMINGS="$tmp/timing.json" \
	sh "$here/test-go-race.sh" first >timing-log
grep -q '"test": "TestListed"' timing.json
grep -q '"cached": false' timing.json
grep -q 'Slowest top-level tests' timing-log
if grep -Eq 'TestListed/child|TestListedNew|TestMain' timing.json; then
	echo "timing report included unexpected test names or output" >&2
	exit 1
fi

cat >internal/server/fail_test.go <<'EOF'
package server

import "testing"

func TestFailure(t *testing.T) { t.Fatal("intentional fixture failure") }
EOF
# TestFailure routes to the first lane.
if GOFLAGS=-count=1 AGENTSMITH_RACE_TIMINGS="$tmp/failed.json" \
	sh "$here/test-go-race.sh" first >failure-log; then
	echo "timing mode concealed a failing test" >&2
	exit 1
fi
grep -q 'intentional fixture failure' failure-log
grep -q '"test": "TestFailure"' failed.json
grep -q '"outcome": "fail"' failed.json
if grep -q 'intentional fixture failure' failed.json; then
	echo "timing report included failure output" >&2
	exit 1
fi

# Cached Go results replay test events. Omit those cached per-test timings.
go run "$here/race-test-timings.go" "$tmp/cached.json" 0 >cached-log <<'EOF'
{"Action":"pass","Package":"example.com/ci/internal/server","Test":"TestCached","Elapsed":1}
{"Action":"output","Package":"example.com/ci/internal/server","Output":"ok   example.com/ci/internal/server (cached)\n"}
{"Action":"pass","Package":"example.com/ci/internal/server","Elapsed":0}
EOF
grep -q '"cached": true' cached.json
grep -q '"tests": \[\]' cached.json
grep -q '(cached)' cached-log
echo "race lane routing and timings: ok"
