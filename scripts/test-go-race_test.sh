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
echo "race lane routing: ok"
