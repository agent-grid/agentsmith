#!/bin/sh
# Exercise actual Go discovery and filters without running the repo suite.
set -eu

# The daily CI run sets this for its lanes. The cases below set their own.
unset AGENTSMITH_RACE_SQLITE

here=$(cd "$(dirname "$0")" && pwd)
go test -race "$here/server-race-shards.go" "$here/server-race-shards_test.go"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
mkdir -p internal/server/child scripts
cp "$here/test-go-race.sh" "$here/server-race-shards.go" "$here/race-test-timings.go" scripts/
# The big tests fill one lane each, lightest allowance first: rest, first, third,
# fourth. Their totals then leave Example to the third lane. If a correction
# changes the order of the allowances, reorder these weights too.
cat >scripts/server-race-weights.json <<'EOF'
{"weights_ms":{"TestSecond":500000,"TestListed":400000,"FuzzNew":230000,"TestHeavy":220000,"Example":5000}}
EOF
# Use the real module path, so excluding our packages from race instrumentation
# also excludes the fixture and fails the planted-race check below.
echo 'module github.com/agent-grid/agentsmith' >go.mod
cat >internal/server/server_test.go <<'EOF'
package server
import ("testing"; "fmt"; "os")
func TestMain(m *testing.M) { fmt.Println("TestMain"); os.Exit(m.Run()) }
func TestListed(t *testing.T) {
	t.Run("child", func(t *testing.T) { t.Log("passing fixture marker") })
}
func TestSecond(t *testing.T) {}
func TestHeavy(t *testing.T) {}
func TestListedNew(t *testing.T) {}
func TestUnlisted(t *testing.T) {}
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

func TestRaceTag(t *testing.T) {}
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
	GOFLAGS=-v sh scripts/test-go-race.sh "$lane" >out || { cat out; exit 1; }
	awk '/^TestMain$/ || /^=== RUN/ {print $NF}' out | sort >got
	if [ "$lane" != other ]; then
		awk '/^=== RUN/ && $NF !~ /\// {print $NF}' out >"executed-$lane"
	fi
	printf '%s\n' "$@" | sort >want
	diff -u want got
}
check_coverage() {
	# Compare the sorted multiset of executed parent names with the Go suite
	# listing. A missing or duplicated test fails the same comparison.
	cat executed-first executed-rest executed-third executed-fourth | sort >executed
	go test -race -list '^(Test|Fuzz|Example)' ./internal/server >listed
	awk '$0 != "TestMain" && /^(Test|Fuzz|Example)[[:alnum:]_]*$/' listed | sort >discovered
	diff -u discovered executed
}
# These assignments are independent expectations for known weights and hashes.
check first TestMain TestRaceTag TestListed TestListed/child
check rest TestMain TestSecond
check third TestMain TestExternal TestListedNew FuzzNew FuzzNew/seed#0 Example
check fourth TestMain TestUnlisted TestHeavy
check_coverage
check other TestChild

cat >internal/server/added_test.go <<'EOF'
package server

import "testing"

func TestAdded(t *testing.T) {}
EOF
check first TestMain TestRaceTag TestListed TestListed/child
check rest TestMain TestAdded TestSecond
check third TestMain TestExternal TestListedNew FuzzNew FuzzNew/seed#0 Example
check fourth TestMain TestUnlisted TestHeavy
check_coverage
# Timing mode still runs the selected tests and uploads no test output or
# arbitrary subtest names. Force fresh timing for this small fixture only.
GOFLAGS=-count=1 AGENTSMITH_RACE_TIMINGS="$tmp/timing.json" \
	sh scripts/test-go-race.sh first >timing-log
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

func TestFailureOutput(t *testing.T) { t.Fatal("intentional fixture failure") }
EOF
# TestFailureOutput routes to the first lane, next to the passing TestListed.
if GOFLAGS=-count=1 AGENTSMITH_RACE_TIMINGS="$tmp/failed.json" \
	sh scripts/test-go-race.sh first >failure-log; then
	echo "timing mode concealed a failing test" >&2
	exit 1
fi
grep -q 'intentional fixture failure' failure-log
grep -q '"test": "TestFailureOutput"' failed.json
grep -q '"outcome": "fail"' failed.json
if grep -Eq 'passing fixture marker|TestListed/child' failure-log; then
	echo "failure log replayed unrelated passing test output" >&2
	exit 1
fi
if grep -Eq 'intentional fixture failure|passing fixture marker|TestListed/child' failed.json; then
	echo "timing report included failure output" >&2
	exit 1
fi

# The lanes must still report a data race in our own packages. Only the
# third-party SQLite packages may be left out of race instrumentation.
rm internal/server/fail_test.go
for package in server server/child; do
	cat >"internal/$package/planted_test.go" <<EOF
package ${package##*/}

import "testing"

func TestPlantedRace(t *testing.T) {
	n := 0
	done := make(chan struct{})
	go func() { n++; close(done) }()
	n++
	<-done
	t.Log(n)
}
EOF
done
raced=0
for lane in first rest third fourth; do
	GOFLAGS=-count=1 sh scripts/test-go-race.sh "$lane" >>race-log 2>&1 || raced=$((raced + 1))
done
if [ "$raced" != 1 ] || ! grep -q 'WARNING: DATA RACE' race-log; then
	echo "the server race lanes did not report a planted data race exactly once" >&2
	exit 1
fi
if GOFLAGS=-count=1 sh scripts/test-go-race.sh other >other-race-log 2>&1 ||
	! grep -q 'WARNING: DATA RACE' other-race-log; then
	echo "the other race lane did not report a planted data race" >&2
	exit 1
fi
# Check every go test call's exact arguments with a stub, so no other flag can
# leave our packages out. The daily run must race-test SQLite as well.
mkdir stub
cat >stub/go <<'EOF'
#!/bin/sh
case "$*" in
"env GOFLAGS") echo "${GOFLAGS:-}" ;;
"list -race ./internal/server") echo server ;;
list*) printf 'server\nstore\n' ;;
*/race-test-timings.go*) cat >/dev/null; echo report >"$3" ;;
run*) cat >/dev/null; echo '^(TestX)$' ;;
*) echo "$*" >>"$STUB_LOG" ;;
esac
EOF
chmod +x stub/go
# check_arguments DAILY SCOPE TIMINGS JSON: JSON is what a server lane adds.
check_arguments() {
	: >"$tmp/arguments"
	for lane in other first rest third fourth compile; do
		PATH="$tmp/stub:$PATH" STUB_LOG="$tmp/arguments" GOFLAGS='' AGENTSMITH_RACE_SQLITE=$1 \
			AGENTSMITH_RACE_TIMINGS=$3 sh scripts/test-go-race.sh "$lane"
	done
	{
		echo "test -race $2 -timeout 25m store"
		for lane in first rest third fourth; do
			echo "test -race $2 -list ^(Test|Fuzz|Example) ./internal/server"
			echo "test $4-race $2 -timeout 25m -run ^(TestX)\$ ./internal/server"
		done
		echo "test -race $2 -count=1 -exec true ./..."
	} | diff -u - "$tmp/arguments"
}
usual='-gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc=-race=false'
usual="$usual -gcflags=modernc.org/memory=-race=false -gcflags=modernc.org/mathutil=-race=false"
check_arguments false "$usual" '' ''
# CI sets a timings path, which takes the -json branch. The daily run keeps no
# timings there.
check_arguments false "$usual" "$tmp/stub-timings.json" '-json '
rm "$tmp/stub-timings.json" # fails unless the lanes wrote it
check_arguments true -count=1 '' ''
check_arguments true -count=1 "$tmp/stub-timings.json" '-json '
if [ -e "$tmp/stub-timings.json" ]; then
	echo "the daily run kept its timings" >&2
	exit 1
fi
if GOFLAGS='-gcflags=./internal/server=-race=false' sh scripts/test-go-race.sh first >/dev/null 2>&1; then
	echo "the race lanes accepted gcflags from GOFLAGS" >&2
	exit 1
fi

# Abrupt failures may print diagnostics without a terminal test event.
cat > abrupt-events.json <<'EOF'
{"Action":"output","Package":"example.com/ci/internal/server","Output":"package diagnostic\n"}
{"Action":"output","Package":"example.com/ci/internal/server","Test":"TestPanic","Output":"panic: fixture\n"}
{"Action":"output","Package":"example.com/ci/internal/server","Test":"TestRace","Output":"WARNING: DATA RACE\n"}
{"Action":"output","Package":"example.com/ci/internal/server","Test":"TestPassing","Output":"unrelated verbose output\n"}
{"Action":"fail","Package":"example.com/ci/internal/server","Elapsed":1}
EOF
go run "$here/race-test-timings.go" "$tmp/abrupt.json" 1 <abrupt-events.json >abrupt-log
grep -q 'package diagnostic' abrupt-log
grep -q 'panic: fixture' abrupt-log
grep -q 'WARNING: DATA RACE' abrupt-log
if grep -q 'unrelated verbose output' abrupt-log; then
	echo "abrupt failure replayed unrelated verbose output" >&2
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
# Go leaves parallel subtests out of their parent's elapsed time. The report
# takes the clock's then, but not for a test that itself waited for others.
go run "$here/race-test-timings.go" "$tmp/parallel.json" 0 >parallel-log <<'EOF'
{"Time":"2026-05-10T10:00:00Z","Action":"run","Package":"example.com/server","Test":"TestCases"}
{"Time":"2026-05-10T10:00:00Z","Action":"run","Package":"example.com/server","Test":"TestCases/a"}
{"Time":"2026-05-10T10:00:00Z","Action":"pause","Package":"example.com/server","Test":"TestCases/a"}
{"Time":"2026-05-10T10:00:00Z","Action":"cont","Package":"example.com/server","Test":"TestCases/a"}
{"Time":"2026-05-10T10:00:07Z","Action":"pass","Package":"example.com/server","Test":"TestCases/a","Elapsed":7}
{"Time":"2026-05-10T10:00:07.5Z","Action":"pass","Package":"example.com/server","Test":"TestCases","Elapsed":0}
{"Time":"2026-05-10T10:00:08Z","Action":"run","Package":"example.com/server","Test":"TestWaits"}
{"Time":"2026-05-10T10:00:08Z","Action":"pause","Package":"example.com/server","Test":"TestWaits"}
{"Time":"2026-05-10T10:00:20Z","Action":"cont","Package":"example.com/server","Test":"TestWaits"}
{"Time":"2026-05-10T10:00:20Z","Action":"run","Package":"example.com/server","Test":"TestWaits/a"}
{"Time":"2026-05-10T10:00:20Z","Action":"pause","Package":"example.com/server","Test":"TestWaits/a"}
{"Time":"2026-05-10T10:00:20Z","Action":"cont","Package":"example.com/server","Test":"TestWaits/a"}
{"Time":"2026-05-10T10:00:21Z","Action":"pass","Package":"example.com/server","Test":"TestWaits/a","Elapsed":1}
{"Time":"2026-05-10T10:00:21Z","Action":"pass","Package":"example.com/server","Test":"TestWaits","Elapsed":1}
{"Time":"2026-05-10T10:00:21Z","Action":"pass","Package":"example.com/server","Elapsed":21}
EOF
grep -A2 '"test": "TestCases"' "$tmp/parallel.json" | grep -q '"seconds": 7.5$'
grep -A2 '"test": "TestWaits"' "$tmp/parallel.json" | grep -q '"seconds": 1$'
if grep -q 'Skipped tests' parallel-log; then
	echo "the log lists skipped tests where none was skipped" >&2
	exit 1
fi
# The log names each skipped case and its reason. The daily run's report goes to
# /dev/null.
go run "$here/race-test-timings.go" /dev/null 0 >skipped-log <<'EOF'
{"Action":"run","Package":"example.com/server","Test":"TestCases"}
{"Action":"output","Package":"example.com/server","Test":"TestCases/b","Output":"=== RUN   TestCases/b\n"}
{"Action":"output","Package":"example.com/server","Test":"TestCases/b","Output":"    cases_test.go:3: measured only: runs daily\n"}
{"Action":"output","Package":"example.com/server","Test":"TestCases/b","Output":"--- SKIP: TestCases/b (0.00s)\n"}
{"Action":"skip","Package":"example.com/server","Test":"TestCases/b","Elapsed":0}
{"Action":"pass","Package":"example.com/server","Test":"TestCases","Elapsed":1}
{"Action":"pass","Package":"example.com/server","Elapsed":1}
EOF
grep -qx '  TestCases/b: cases_test.go:3: measured only: runs daily' skipped-log

echo "race lane routing and timings: ok"
