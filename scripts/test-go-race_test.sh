#!/bin/sh
# Exercise actual Go discovery and filters without running the repo suite.
set -eu

# The daily CI run sets this for its lanes. The cases below set their own.
unset AGENTSMITH_RACE_SQLITE

here=$(cd "$(dirname "$0")" && pwd)
go test -race "$here/server-race-shards.go" "$here/server-race-shards_test.go"
tmp=$(mktemp -d)
script= # a lane in the background
# shellcheck disable=SC2329 # the trap calls it
clean() {
	if [ -n "$script" ]; then
		kill -s TERM "$script" 2>/dev/null || :
		wait "$script" || :
	fi
	rm -rf "$tmp"
}
trap clean EXIT
cd "$tmp"
mkdir -p internal/server/child internal/store internal/burst scripts
cp "$here/test-go-race.sh" "$here/server-race-shards.go" "$here/race-test-timings.go" scripts/
# The fixture has allowances and weights of its own, so correcting the real ones
# never moves a test here. The sixteen big tests fill one process each, in lane
# order, and Example then goes to the lightest, the eighth lane's second. A new
# fixture weight or allowance must keep these totals well apart: a few seconds
# can be enough to move a test.
sed -i.bak 's/^var allowancesMS = .*/var allowancesMS = []int{10_000, 20_000, 30_000, 40_000, 50_000, 60_000, 70_000, 80_000}/' scripts/server-race-shards.go
grep -q '{10_000, 20_000, 30_000, 40_000, 50_000, 60_000, 70_000, 80_000}' scripts/server-race-shards.go
# Tests without a weight go by their hash alone here. The planner's own tests
# check what they count for.
sed -i.bak 's/^const unmeasuredMS = .*/const unmeasuredMS = 0/' scripts/server-race-shards.go
grep -q '^const unmeasuredMS = 0$' scripts/server-race-shards.go
cat >scripts/server-race-weights.json <<'EOF'
{"weights_ms":{"TestListed":900000,"FuzzNew":800000,"TestSecond":700000,"TestHeavy":600000,
"TestThird":500000,"TestThirdToo":400000,"TestFourth":300000,"TestFourthToo":200000,
"TestFifth":150000,"TestFifthToo":100000,"TestSixth":80000,"TestSixthToo":60000,
"TestSeventh":40000,"TestSeventhToo":30000,"TestEighth":15000,"TestEighthToo":10000,"Example":5000}}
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
func TestThird(t *testing.T) {}
func TestThirdToo(t *testing.T) {}
func TestFourth(t *testing.T) {}
func TestFourthToo(t *testing.T) {}
func TestFifth(t *testing.T) {}
func TestFifthToo(t *testing.T) {}
func TestSixth(t *testing.T) {}
func TestSixthToo(t *testing.T) {}
func TestSeventh(t *testing.T) {}
func TestSeventhToo(t *testing.T) {}
func TestEighth(t *testing.T) {}
func TestEighthToo(t *testing.T) {}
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

func TestTaggedRace(t *testing.T) {}
EOF
cat >internal/server/child/child_test.go <<'EOF'
//go:build race

package child
import "testing"
func TestChild(t *testing.T) {}
EOF
for package in store burst; do
	cat >"internal/$package/${package}_test.go" <<EOF
package $package

import "testing"

func Test_$package(t *testing.T) {}
EOF
done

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
	cat executed-first executed-rest executed-third executed-fourth executed-fifth executed-sixth executed-seventh executed-eighth | sort >executed
	go test -race -list '^(Test|Fuzz|Example)' ./internal/server >listed
	awk '$0 != "TestMain" && /^(Test|Fuzz|Example)[[:alnum:]_]*$/' listed | sort >discovered
	diff -u discovered executed
}
# These assignments are independent expectations for known weights and hashes.
# TestMain runs once in each of a lane's two processes.
check first TestMain TestMain TestTaggedRace TestListed TestListed/child FuzzNew FuzzNew/seed#0
check rest TestMain TestMain TestSecond TestHeavy
check third TestMain TestMain TestThird TestThirdToo
check fourth TestMain TestMain TestListedNew TestUnlisted TestFourth TestFourthToo
check fifth TestMain TestMain TestFifth TestFifthToo
check sixth TestMain TestMain TestExternal TestSixth TestSixthToo
check seventh TestMain TestMain TestSeventh TestSeventhToo
check eighth TestMain TestMain TestEighth TestEighthToo Example
check_coverage
check other TestChild
check store-and-burst Test_store Test_burst

cat >internal/server/added_test.go <<'EOF'
package server

import "testing"

func TestAdded(t *testing.T) {}
EOF
check first TestMain TestMain TestTaggedRace TestListed TestListed/child FuzzNew FuzzNew/seed#0
check rest TestMain TestMain TestSecond TestHeavy
check third TestMain TestMain TestAdded TestThird TestThirdToo
check fourth TestMain TestMain TestListedNew TestUnlisted TestFourth TestFourthToo
check fifth TestMain TestMain TestFifth TestFifthToo
check sixth TestMain TestMain TestExternal TestSixth TestSixthToo
check seventh TestMain TestMain TestSeventh TestSeventhToo
check eighth TestMain TestMain TestEighth TestEighthToo Example
check_coverage

fail() {
	echo "$*" >&2
	exit 1
}
# timed LANE NAME: run a lane as CI does, into NAME-1.json, NAME-2.json and
# NAME-log. Force fresh timings for this small fixture only.
timed() {
	GOFLAGS=-count=1 AGENTSMITH_RACE_TIMINGS="$tmp/$2.json" sh scripts/test-go-race.sh "$1" >"$2-log" 2>&1
}
# Timing mode still runs the selected tests, each process with a report of its
# own, and uploads no test output or arbitrary subtest names.
timed first timing
grep -q '"test": "TestListed"' timing-1.json
grep -q '"test": "FuzzNew"' timing-2.json
for process in 1 2; do
	grep -q '"cached": false' "timing-$process.json"
done
[ "$(grep -c 'Slowest top-level tests' timing-log)" = 2 ] || fail "the log must list both processes' slowest tests"
if grep -Eq 'TestListed/child|TestListedNew|TestMain|seed#0' timing-1.json timing-2.json; then
	fail "timing report included unexpected test names or output"
fi
# The weights script reads both reports of a lane.
for run in 1 2 3; do
	mkdir -p "$run/server-race-first-timings-1"
	cp timing-1.json timing-2.json "$run/server-race-first-timings-1/"
done
python3 "$here/regenerate-server-race-weights.py" regenerated.json 1 2 3
[ "$(grep -cE '"(TestListed|TestTaggedRace|FuzzNew)": [0-9]' regenerated.json)" = 3 ] ||
	fail "the weights script missed a test"

# TestFailureEarly routes to the first lane's first process, next to the
# passing TestListed, and TestFailureOther to its second.
plant() { # plant NAME BODY
	cat >"internal/server/$1_test.go" <<EOF
package server

import ("fmt"; "os"; "syscall"; "testing"; "time")

var _, _, _, _ = fmt.Sprint, os.Getpid, syscall.Kill, time.Sleep

func $1(t *testing.T) { $2 }
EOF
}
outcome() { # outcome REPORT: the package's outcome, not a test's
	sed -n 's/^  "outcome": "\(.*\)",$/\1/p' "$1"
}
for failing in 1 2 '1 2'; do
	want1=pass want2=pass
	for process in $failing; do
		case $process in
		1) want1=fail; plant TestFailureEarly 't.Fatal("intentional failure 1")' ;;
		2) want2=fail; plant TestFailureOther 't.Fatal("intentional failure 2")' ;;
		esac
	done
	if timed first failed; then
		fail "a failure in process $failing was concealed"
	fi
	[ "$(outcome failed-1.json) $(outcome failed-2.json)" = "$want1 $want2" ] ||
		fail "wrong outcomes for a failure in process $failing"
	for process in $failing; do
		grep -q "intentional failure $process" failed-log || fail "the log lacks the failure of process $process"
	done
	# The process that passed still ran and reported its tests.
	grep -q '"test": "TestListed"' failed-1.json
	grep -q '"test": "FuzzNew"' failed-2.json
	if grep -Eq 'passing fixture marker|TestListed/child' failed-log; then
		fail "failure log replayed unrelated passing test output"
	fi
	if grep -Eq 'intentional failure|passing fixture marker|TestListed/child' failed-1.json failed-2.json; then
		fail "timing report included failure output"
	fi
	rm -f internal/server/TestFailure*_test.go
done

# A test binary that is killed ends no test. The log still shows what the test
# it was running had said, and nothing of the tests that passed.
for process in 1 2; do
	name=TestFailureEarly
	[ "$process" = 1 ] || name=TestFailureOther
	plant "$name" "t.Log(\"last words $process\"); syscall.Kill(os.Getpid(), syscall.SIGKILL); time.Sleep(time.Minute)"
	if timed first died; then
		fail "a killed test binary in process $process was concealed"
	fi
	[ "$(outcome "died-$process.json") $(outcome "died-$((3 - process)).json")" = "fail pass" ] ||
		fail "wrong outcomes for a killed test binary in process $process"
	grep -q "last words $process" died-log || fail "the log lacks the killed test's output, process $process"
	if grep -q 'passing fixture marker' died-log; then
		fail "the log of a killed test binary replayed a passing test"
	fi
	rm "internal/server/${name}_test.go"
done

# A killed Go fails the lane, and no test binary outlives the script: not that
# one, and neither of the two when the script itself is stopped.
gone() {
	for file in "$tmp"/pids/*; do
		pid=$(cat "$file")
		tries=0
		while kill -0 "$pid" 2>/dev/null; do
			tries=$((tries + 1))
			[ "$tries" -lt 50 ] || fail "a test process outlived the lane script"
			sleep 0.1
		done
	done
	rm "$tmp"/pids/*
}
mkdir pids
note='os.WriteFile("'$tmp'/pids/" + t.Name(), []byte(fmt.Sprint(os.Getpid())), 0o600)'
# Go itself exits with 2 on SIGABRT.
for signal in SIGKILL SIGABRT; do
	plant TestFailureOther "$note; syscall.Kill(os.Getppid(), syscall.$signal); time.Sleep(time.Minute)"
	if timed first killed; then
		fail "a go test ended by $signal was concealed"
	fi
	grep -q 'could not generate server race timing report' killed-log
	[ -s pids/TestFailureOther ]
	gone
done
plant TestFailureEarly "$note; time.Sleep(time.Minute)"
plant TestFailureOther "$note; time.Sleep(time.Minute)"
GOFLAGS=-count=1 sh scripts/test-go-race.sh first >stopped-log 2>&1 &
script=$!
tries=0
until [ -s pids/TestFailureEarly ] && [ -s pids/TestFailureOther ]; do
	tries=$((tries + 1))
	[ "$tries" -lt 600 ] || fail "the lane's two processes did not run at the same time"
	sleep 0.1
done
kill -s TERM "$script"
result=0
wait "$script" || result=$?
script=
[ "$result" = 143 ] || fail "a stopped lane ended with $result"
gone
rm internal/server/TestFailure*_test.go

# The lanes must still report a data race in our own packages, in the first
# process (TestPlantedRace, in the eighth lane) as in the second (TestPlantedToo,
# in the lane "rest"). Only the third-party SQLite packages may be left out of race instrumentation.
for planted in server:TestPlantedRace server:TestPlantedToo server/child:TestPlantedRace store:TestPlantedRace; do
	package=${planted%:*} name=${planted#*:}
	cat >"internal/$package/${name}_test.go" <<EOF
package ${package##*/}

import "testing"

func $name(t *testing.T) {
	n := 0
	done := make(chan struct{})
	go func() { n++; close(done) }()
	n++
	<-done
	t.Log(n)
}
EOF
done
raced=
for lane in first rest third fourth fifth sixth seventh eighth; do
	# Without -count=1, Go lists the tests only once for all lanes.
	GOFLAGS='' AGENTSMITH_RACE_TIMINGS="$tmp/raced-$lane.json" sh scripts/test-go-race.sh "$lane" \
		>"raced-$lane-log" 2>&1 || raced="$raced $lane"
done
[ "$raced" = " rest eighth" ] || fail "planted data races failed the wrong lanes:$raced"
[ "$(outcome raced-rest-2.json) $(outcome raced-eighth-1.json)" = "fail fail" ] ||
	fail "planted data races failed the wrong processes"
[ "$(cat raced-*-log | grep -c 'WARNING: DATA RACE')" = 2 ] ||
	fail "the server race lanes did not report each planted data race exactly once"
for word in other store-and-burst; do
	if GOFLAGS=-count=1 sh scripts/test-go-race.sh "$word" >"$word-race-log" 2>&1 ||
		! grep -q 'WARNING: DATA RACE' "$word-race-log"; then
		fail "$word did not report a planted data race"
	fi
done

# In this repository, "other", "store-and-burst" and the server lanes together
# cover every package exactly once. Real Go lists the packages here, but the
# tests are only recorded. The server lanes all test ./internal/server alone
# (checked below).
mkdir record
cat >record/go <<'EOF'
#!/bin/sh
[ "$1" = test ] || exec "$REAL_GO" "$@"
for word do
	case $word in
	./* | github.com/*) echo "$word" >>"$RECORD" ;;
	esac
done
EOF
chmod +x record/go
real_go=$(command -v go)
: >recorded
for word in other store-and-burst; do
	(cd "$here/.." && PATH="$tmp/record:$PATH" REAL_GO=$real_go RECORD="$tmp/recorded" \
		sh scripts/test-go-race.sh "$word")
done
echo ./internal/server >>recorded
(cd "$here/.." && go list -race ./...) >listed-packages
sort listed-packages >all-packages
# Not through go list, which prints a doubled package only once. The fixture has
# this repository's module path.
sed "s|^\./|$(go list -m)/|" recorded | sort >covered-packages
diff -u all-packages covered-packages || fail "a package is not race-tested exactly once"

# Check every go test call's exact arguments with a stub, so no other flag can
# leave our packages out. The daily run must race-test SQLite as well.
mkdir stub
cat >stub/go <<'EOF'
#!/bin/sh
case "$*" in
"env GOFLAGS") echo "${GOFLAGS:-}" ;;
"list -race ./internal/server ./internal/store ./internal/burst") printf 'server\nstore\nburst\n' ;;
list*) printf 'server\nstore\napi\nburst\nx/web\n' | grep -vx "${STUB_MISSING:-none}" ;;
*/race-test-timings.go*) cat >/dev/null; echo report >"$3"; echo "timings ${5##*/}" >>"$STUB_LOG" ;;
run*) cat >/dev/null; printf '^(TestX)$\n^(TestY)$\n' ;;
*) echo "$*" >>"$STUB_LOG" ;;
esac
EOF
chmod +x stub/go
# check_arguments DAILY SCOPE TIMINGS JSON: JSON is what a server lane adds.
check_arguments() {
	: >"$tmp/arguments"
	for lane in other store-and-burst first rest third fourth fifth sixth seventh eighth compile; do
		PATH="$tmp/stub:$PATH" STUB_LOG="$tmp/arguments" GOFLAGS='' AGENTSMITH_RACE_SQLITE=$1 \
			AGENTSMITH_RACE_TIMINGS=$3 sh scripts/test-go-race.sh "$lane"
	done
	{
		echo "test -race $2 -timeout 25m x/web api"
		echo "test -race $2 -timeout 25m ./internal/store ./internal/burst"
		for lane in first rest third fourth fifth sixth seventh eighth; do
			echo "test -race $2 -list ^(Test|Fuzz|Example) ./internal/server"
			echo "test $4-race $2 -timeout 25m -run ^(TestX)\$ ./internal/server"
			echo "test $4-race $2 -timeout 25m -run ^(TestY)\$ ./internal/server"
		done
		echo "test -race $2 -count=1 -exec true ./..."
		# Each of the sixteen summaries gets the weights, except in the daily run.
		if [ -n "$4" ]; then
			weights=server-race-weights.json
			[ "$1" = false ] || weights=
			for process in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16; do
				echo "timings $weights"
			done
		fi
	} | sort >"$tmp/wanted-arguments"
	# The two processes of a lane start in any order.
	sort "$tmp/arguments" | diff -u "$tmp/wanted-arguments" -
}
usual='-gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc=-race=false'
usual="$usual -gcflags=modernc.org/memory=-race=false -gcflags=modernc.org/mathutil=-race=false"
check_arguments false "$usual" '' ''
# CI sets a timings path, which takes the -json branch. The daily run keeps no
# timings there.
check_arguments false "$usual" "$tmp/stub-timings.json" '-json '
rm "$tmp/stub-timings-1.json" "$tmp/stub-timings-2.json" # fails unless the lanes wrote them
check_arguments true -count=1 '' ''
check_arguments true -count=1 "$tmp/stub-timings.json" '-json '
if [ -e "$tmp/stub-timings.json" ] || [ -e "$tmp/stub-timings-1.json" ] || [ -e "$tmp/stub-timings-2.json" ]; then
	echo "the daily run kept its timings" >&2
	exit 1
fi
# "other" runs nothing if a package that it leaves to another step is not in the
# package list.
for package in server store burst; do
	: >arguments
	if PATH="$tmp/stub:$PATH" STUB_LOG="$tmp/arguments" STUB_MISSING=$package GOFLAGS='' \
		sh scripts/test-go-race.sh other >missing-log 2>&1; then
		fail "other accepted a package list without $package"
	fi
	grep -qx "$package is not in the package list" missing-log || fail "other did not name the missing $package"
	[ ! -s arguments ] || fail "other ran tests although $package is missing"
done
if GOFLAGS='-gcflags=./internal/server=-race=false' sh scripts/test-go-race.sh first >/dev/null 2>&1; then
	echo "the race lanes accepted gcflags from GOFLAGS" >&2
	exit 1
fi
# A planner for another number of processes than the script starts fails the
# lane before any test runs.
for processes in 1 3; do
	sed -i.bak "s/^const laneProcesses = .*/const laneProcesses = $processes/" scripts/server-race-shards.go
	if sh scripts/test-go-race.sh first >filters-log 2>&1; then
		fail "a lane ran with test filters for $processes processes"
	fi
	grep -q "the planner gave $processes test filters for the 2 processes of lane first" filters-log
	if grep -q '^Server race tests' filters-log; then
		fail "a lane with the wrong number of test filters ran tests"
	fi
done

# A planner that succeeds but prints nothing gives no filter, not one empty one.
mkdir empty-planner
printf '#!/bin/sh\n[ "$1" = run ] || exec "%s" "$@"\n' "$(command -v go)" >empty-planner/go
chmod +x empty-planner/go
if PATH="$tmp/empty-planner:$PATH" sh scripts/test-go-race.sh first >filters-log 2>&1; then
	fail "a lane ran without any test filter"
fi
grep -q "the planner gave 0 test filters for the 2 processes of lane first" filters-log ||
	fail "an empty list of test filters was not counted as none"
if grep -q '^Server race tests' filters-log; then
	fail "a lane without test filters ran tests"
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
# With the weights file, a notice names the passed tests that have no weight and
# take longer than the planner assumes, and nothing else.
echo '{"weights_ms":{"TestMeasured":1}}' >notice-weights.json
cat >notice-events.json <<'EOF'
{"Action":"pass","Package":"example.com/server","Test":"TestSlowNew/case","Elapsed":46}
{"Action":"pass","Package":"example.com/server","Test":"TestSlowNew","Elapsed":46}
{"Action":"pass","Package":"example.com/server","Test":"TestSlowToo","Elapsed":3.01}
{"Action":"pass","Package":"example.com/server","Test":"TestQuickNew","Elapsed":3}
{"Action":"pass","Package":"example.com/server","Test":"TestMeasured","Elapsed":90}
{"Action":"skip","Package":"example.com/server","Test":"TestSkippedNew","Elapsed":8}
{"Action":"pass","Package":"example.com/server","Elapsed":151}
EOF
go run "$here/race-test-timings.go" "$tmp/notice.json" 0 notice-weights.json <notice-events.json >notice-log
grep '^::' notice-log >notice
grep -q '^::notice title=[^:]*::TestSlowNew (46.00 s), TestSlowToo (3.01 s)\. The race lanes count each as 3 s (12 s for the first test that uses sharedPerf)\. ' notice
[ "$(wc -l <notice)" -eq 1 ] || fail "want one notice"
go run "$here/race-test-timings.go" "$tmp/notice.json" 0 <notice-events.json >notice-log
if grep -q '^::' notice-log; then
	fail "a notice without a weights file"
fi
# A weights file that can't be read costs the notice, not the report.
rm "$tmp/notice.json"
echo '{' >broken-weights.json
echo '{"weights":{}}' >other-weights.json
for weights in broken-weights.json other-weights.json no-weights.json; do
	go run "$here/race-test-timings.go" "$tmp/notice.json" 0 "$weights" <notice-events.json >notice-log 2>&1
	grep -q 'could not look for tests without a weight' notice-log
	grep -q 'TestSkippedNew: ' notice-log
	grep -q '"test": "TestSlowNew"' "$tmp/notice.json"
	rm "$tmp/notice.json"
done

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
