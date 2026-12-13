#!/bin/sh
# Exercise the actual Go filters in a small module, including names with a
# shared prefix and tests that are not in the manifest.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
mkdir -p scripts internal/server internal/server/child
echo 'module example.com/ci' >go.mod
manifest=scripts/server-race-first-shard.txt
printf '%s\n' TestListed TestSecond >"$manifest"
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
check first TestMain TestListed TestListed/child TestSecond
check rest TestMain TestListedNew FuzzNew FuzzNew/seed#0 Example
check other TestChild

for invalid in '' 'Test.*' 'TestListed TestListed'; do
	printf '%s\n' "$invalid" | tr ' ' '\n' >"$manifest"
	if sh "$here/test-go-race.sh" first >/dev/null 2>&1; then
		echo "FAIL accepted invalid manifest: $invalid"
		exit 1
	fi
done
echo "race lane routing: ok"
