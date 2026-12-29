#!/bin/sh
# Tests that `make dist` refuses a Go older than go.mod's toolchain. It runs
# the real Makefile and scripts/check-go-toolchain.sh in a copy of the few
# files they need, with a fake `go` given as GO: `go build` writes a file that
# holds the fake's version, and `go version -m` prints it back. No real build.
#
#   sh scripts/make-dist-go_test.sh
set -eu

root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
want=$(awk '$1 == "toolchain" { sub(/^go/, "", $2); print $2 }' "$root/go.mod")
major_minor=${want%.*}
major=${major_minor%.*}
minor=${major_minor#*.}
patch=${want##*.}
# The minor release before: there is one for every pin, also for go1.X.0.
older=$major.$((minor - 1)).9
newer=$major_minor.$((patch + 1))

work=$(mktemp -d "${TMPDIR:-/tmp}/make-dist-go-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/repo/scripts" "$work/fake"
cp "$root/Makefile" "$root/go.mod" "$work/repo/"
cp "$root/scripts/check-go-toolchain.sh" "$root/scripts/install.sh" "$root/scripts/install.ps1" "$work/repo/scripts/"
cat >"$work/fake/go" <<'FAKE'
#!/bin/sh
# go build ... -o <path> <pkg>: writes $FAKE_GO_VERSION to <path>; the build
# of the target named $FAKE_GO_BREAK (GOOS/GOARCH) fails instead.
# go version -m -- <path>: prints "<path>: <what the file holds>".
case $1 in
build)
	out=
	while [ "$#" -gt 0 ]; do
		if [ "$1" = -o ]; then out=$2; fi
		shift
	done
	if [ "$GOOS/$GOARCH" = "${FAKE_GO_BREAK:-}" ]; then
		echo "fake go: compile error" >&2
		exit 1
	fi
	printf '%s\n' "$FAKE_GO_VERSION" >"$out"
	;;
version) printf '%s: %s\n\tpath\texample.com/x\n' "$4" "$(cat "$4")" ;;
*) exit 2 ;;
esac
FAKE
chmod +x "$work/fake/go"

fail=0
# expect <pass|fail> <fake go version> [<text a failure must print>]
expect() {
	verdict=$1 version=$2
	# An earlier dist/ must not survive a refused build.
	mkdir -p "$work/repo/dist" && : >"$work/repo/dist/checksums.txt"
	if FAKE_GO_VERSION=$version make -C "$work/repo" dist GO="$work/fake/go" VERSION=test >"$work/out" 2>&1; then
		got=pass
	else
		got=fail
	fi
	problem=
	if [ "$got" != "$verdict" ]; then
		problem="want $verdict, got $got"
	elif [ "$got" = pass ]; then
		n=$(find "$work/repo/dist" -name 'agentsmith-*' | wc -l | tr -d ' ')
		lines=$(grep -c . "$work/repo/dist/checksums.txt" || true)
		if [ "$n" != 6 ] || [ "$lines" != 8 ]; then problem="$n binaries, $lines checksum lines; want 6 and 8"; fi
	elif [ -e "$work/repo/dist" ]; then
		problem="a refused build left dist/: $(ls "$work/repo/dist" | tr '\n' ' ')"
	elif ! grep -q "${3:-check-go-toolchain: .*dist/agentsmith-}" "$work/out"; then
		problem="the output lacks: ${3:-the check and the binary}"
	fi
	if [ -z "$problem" ]; then
		echo "ok   $verdict: make dist with $version${3:+, $3}"
	else
		echo "FAIL make dist with $version: $problem" >&2
		sed 's/^/     /' "$work/out" >&2
		fail=1
	fi
}

expect pass "go$want"
expect pass "go$newer"
expect fail "go$older"
expect fail "devel go$newer-abcdef"
expect fail "go${major_minor}rc1"
if [ "$patch" -gt 0 ]; then
	expect fail "go$major_minor.$((patch - 1))"
fi
# A compile error at the third target removes the two binaries built before it.
FAKE_GO_BREAK=linux/amd64 expect fail "go$want" 'fake go: compile error'

exit "$fail"
