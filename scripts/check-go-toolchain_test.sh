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

# Every Go that CI installs is the one go.mod pins. /dev/null makes grep name the
# file also when there is only one.
pins=$(grep -rn 'go-version:' "$root/.github" /dev/null || :)
downloads=$(grep -n 'go\.dev/dl/go' "$root/scripts/ci-tool.sh" /dev/null || :)
if [ -z "$pins" ] || [ -z "$downloads" ]; then
	echo "FAIL found no Go version in .github or scripts/ci-tool.sh" >&2
	fail=1
fi
other=$(
	printf '%s\n' "$pins" | grep -vF "go-version: \"$want\"" || :
	printf '%s\n' "$downloads" | grep -vF "go.dev/dl/go$want." || :
)
if [ -n "$other" ]; then
	echo "FAIL not go$want, the toolchain in go.mod:" >&2
	printf '%s\n' "$other" >&2
	fail=1
else
	echo "ok   CI installs go$want everywhere"
fi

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
