#!/bin/sh
# Tests scripts/check-go-toolchain.sh with a fake `go` that prints a chosen
# `go version -m` first line, plus one real binary built from this module.
#
#   sh scripts/check-go-toolchain_test.sh
set -eu

root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
check=$root/scripts/check-go-toolchain.sh
want=$(awk '$1 == "toolchain" { sub(/^go/, "", $2); print $2 }' "$root/go.mod")
major_minor=${want%.*}
major=${major_minor%.*}
minor=${major_minor#*.}
patch=${want##*.}
# The minor release before: there is one for every pin, also for go1.X.0.
older=$major.$((minor - 1)).9
newer=$major_minor.$((patch + 1))

work=$(mktemp -d "${TMPDIR:-/tmp}/check-go-toolchain-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/fake bin" "$work/dir with spaces"
cat >"$work/fake bin/go" <<'FAKE'
#!/bin/sh
# usage: go version -m -- <path>; prints "<path>: $FAKE_GO_VERSION" and a module line.
printf '%s: %s\n\tpath\texample.com/x\n' "$4" "$FAKE_GO_VERSION"
FAKE
chmod +x "$work/fake bin/go"

fail=0
# expect <pass|fail> <fake version line> <binary path>
expect() {
	verdict=$1 version=$2 path=$3
	if FAKE_GO_VERSION=$version PATH="$work/fake bin:$PATH" sh "$check" "$path" >/dev/null 2>&1; then
		got=pass
	else
		got=fail
	fi
	if [ "$got" = "$verdict" ]; then
		echo "ok   $verdict: $version, $path"
	else
		echo "FAIL want $verdict, got $got: $version, $path" >&2
		fail=1
	fi
}

# Every Go that CI installs is the one go.mod pins. Each setup-go step has one
# go-version line with nothing else on it, and each download of Go in ci-tool.sh
# one url line; whatever else names a Go version there fails. A step may also
# read go.mod itself, as release.yml does.
pattern=$(printf '%s' "$want" | sed 's/\./\\./g')
pin_line=" *(go-version: \"$pattern\"|go-version-file: go\\.mod)\$"
url_line="[[:space:]]*url=https://go\\.dev/dl/go$pattern\\.[a-z0-9-]+\\.tar\\.gz\$"
go_pins_ok() { # go_pins_ok GITHUB_DIR CI_TOOL: prints what is wrong
	# A step goes from its list item to the next one. Prints each setup-go step
	# and how many version lines it has.
	steps=$(pin="^$pin_line" find "$1" -name '*.y*ml' -exec awk '
		function done() { if (go) print FILENAME ":" go ": setup-go step, version lines: " pins; go = pins = 0 }
		FNR == 1 { done() }
		/^ *#/ { next }
		/^ *- / { done() }
		/actions\/setup-go@/ { go = FNR }
		$0 ~ ENVIRON["pin"] { pins++ }
		END { done() }' {} \;)
	unpinned=$(printf '%s\n' "$steps" | grep -v ' 1$' || :)
	urls=$(grep -cE "^$url_line" "$2" || :)
	wrong=$(
		grep -rn 'go-version' "$1" | grep -vE ":[0-9]+:$pin_line" || :
		grep -nE 'go\.dev/dl|dl\.google\.com/go' "$2" /dev/null | grep -vE ":[0-9]+:$url_line" || :
	)
	if [ -n "$wrong" ]; then
		printf 'not go%s, the toolchain in go.mod:\n%s\n' "$want" "$wrong"
		return 1
	fi
	if [ -z "$steps" ] || [ -n "$unpinned" ] || [ "$urls" -eq 0 ]; then
		printf 'each setup-go step needs one version line, and ci-tool.sh a Go download (has %s):\n%s\n' "$urls" "$unpinned"
		return 1
	fi
}
if go_pins_ok "$root/.github" "$root/scripts/ci-tool.sh" >&2; then
	echo "ok   CI installs go$want everywhere"
else
	echo "FAIL CI does not install go$want everywhere" >&2
	fail=1
fi
good_pin="go-version: \"$want\""
good_url="url=https://go.dev/dl/go$want.linux-arm64.tar.gz"
# expect_pins <pass|fail> <what is tested> <the step's version line> <second download line>
expect_pins() {
	mkdir -p "$work/pins"
	printf '      - uses: actions/setup-go@0123 # v7\n        with:\n          %s\n' \
		"$good_pin" "$3" >"$work/pins/w.yml"
	printf '\t%s\n' "url=https://go.dev/dl/go$want.linux-amd64.tar.gz" "$4" >"$work/ci-tool.sh"
	got=fail
	if go_pins_ok "$work/pins" "$work/ci-tool.sh" >/dev/null; then got=pass; fi
	if [ "$got" = "$1" ]; then
		echo "ok   $1: $2"
	else
		echo "FAIL want $1, got $got: $2" >&2
		fail=1
	fi
}
other_pin="go-version: \"$older\""
other_url="url=https://go.dev/dl/go$older.linux-arm64.tar.gz"
expect_pins pass "the same Go everywhere" "$good_pin" "$good_url"
expect_pins pass "a step that reads go.mod" "go-version-file: go.mod" "$good_url"
expect_pins fail "a step with another version" "$other_pin" "$good_url"
expect_pins fail "a step with another version, the right one in a comment" "$other_pin # $good_pin" "$good_url"
expect_pins fail "a step that reads another file" "go-version-file: other/go.mod" "$good_url"
expect_pins fail "a step without a version" "cache: false" "$good_url"
expect_pins fail "a step without a version after one with two" "$good_pin
          go-version-file: go.mod
      - uses: actions/setup-go@0123 # v7" "$good_url"
expect_pins fail "another download" "$good_pin" "$other_url"
expect_pins fail "another download, the right one in a comment" "$good_pin" "$other_url # $good_url"

expect pass "go$want" "$work/agentsmith"
expect pass "go$newer" "$work/agentsmith"
expect fail "go$older" "$work/agentsmith"
expect fail "go$older" "$work/dir with spaces/agentsmith"
expect fail "go$older" "$work/dir with spaces/old bin go$newer"
expect fail "go$older" "$work/dir: go$newer/agentsmith"
expect pass "go$want" "$work/dir with spaces/agentsmith"
expect pass "go$want X:nocoverageredesign" "$work/dir with spaces/agentsmith"
expect fail "go$older X:nocoverageredesign" "$work/dir with spaces/agentsmith"
expect fail "devel go$newer-abcdef" "$work/agentsmith"
expect fail "go${major_minor}rc1" "$work/agentsmith"
expect fail "" "$work/agentsmith"

# A real binary, built inside the module so the go.mod toolchain applies, to a
# path with spaces.
(cd "$root" && CGO_ENABLED=0 go build -o "$work/dir with spaces/real bin" ./cmd/agentsmith)
if sh "$check" "$work/dir with spaces/real bin" >/dev/null 2>&1; then
	echo "ok   real binary in a path with spaces"
else
	echo "FAIL real binary in a path with spaces " >&2
	fail=1
fi

exit "$fail"
