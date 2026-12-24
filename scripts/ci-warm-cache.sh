#!/bin/sh
# ci-warm-cache.sh: fill a new CI machine's Go caches before its runner takes
# jobs. On an empty cache, the race jobs spend minutes compiling what they
# otherwise reuse.
#
# Run it from a checkout of main, as the account the runner runs as, with the
# runner's own GOCACHE, GOMODCACHE and HOME if its environment sets them.
# Dependencies are reused from any checkout. Our own packages are reused only in
# the same directory, so the runner's own workspace
# (_work/agentsmith/agentsmith) is the best place for the checkout.
#
# It never blocks a machine's setup: it stops after 10 minutes, and any failure
# prints a warning and exits 0. What it built until then is still reused. It is
# safe to run twice; the second run is quick. It needs no secrets, runs no tests
# and leaves the checkout as it was. It downloads only public files (Go, if none
# is installed, and the modules in go.sum), checked against pinned checksums.
set -eu

limit=600
warn() { echo "ci-warm-cache: warning: $*; the first jobs here will compile more" >&2; }

if [ "${1:-}" != --within-limit ]; then
	if [ "$#" -ne 0 ]; then
		warn "nothing done: it takes no arguments"
	elif [ "$(id -u)" -eq 0 ]; then
		warn "nothing done: run it as the runner's account, not root, since the caches are per account"
	elif ! command -v timeout >/dev/null 2>&1; then
		warn "nothing done: there is no timeout command to limit it with"
	elif ! tmp=$(mktemp -d); then
		warn "nothing done: no temporary directory"
	else
		trap 'chmod -R u+w "$tmp" 2>/dev/null; rm -rf "$tmp"' EXIT
		trap 'exit 129' HUP
		trap 'exit 130' INT
		trap 'exit 143' TERM
		status=0
		timeout -k 15 "$limit" sh "$0" --within-limit "$tmp" || status=$?
		case $status in
		0) ;;
		124 | 137) warn "stopped after $limit s" ;;
		*) warn "stopped by a failure (exit $status)" ;;
		esac
	fi
	exit 0
fi

tmp=$2
cd "$(dirname "$0")/.."

now() { date +%s; }
begun=$(now)
step() {
	name=$1
	shift
	from=$(now)
	"$@"
	echo "ci-warm-cache: $name: $(($(now) - from)) s"
}

# The jobs' own Go version. Go's cache does not depend on where Go is installed.
version=$(sed -n 's/^toolchain //p' go.mod)
if ! command -v go >/dev/null 2>&1; then
	step "download Go" sh scripts/ci-tool.sh go "$tmp"
	PATH="$tmp/go/bin:$PATH"
	export PATH
fi
unset GOFLAGS
GOTOOLCHAIN=$version
export GOTOOLCHAIN
if [ "$(go env GOVERSION)" != "$version" ]; then
	echo "ci-warm-cache: need $version, have $(go env GOVERSION)" >&2
	exit 1
fi
echo "ci-warm-cache: $version, build cache $(go env GOCACHE), modules $(go env GOMODCACHE)"

# The same commands as in .github/workflows/ci.yml. The jobs vet and build with
# different settings, and each has its own cache entries.
cross_builds() {
	for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
		GOOS=${target%/*} GOARCH=${target#*/} CGO_ENABLED=0 go build -o "$tmp/agentsmith" ./cmd/agentsmith
	done
}
windows() {
	for arch in amd64 arm64; do
		GOOS=windows GOARCH=$arch CGO_ENABLED=0 go build ./...
		GOOS=windows GOARCH=$arch CGO_ENABLED=0 go vet ./...
	done
}
# The compile settings of .goreleaser.yaml.
release_builds() {
	for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do
		GOOS=${target%/*} GOARCH=${target#*/} CGO_ENABLED=0 \
			go build -trimpath -ldflags '-s -w' -o "$tmp/agentsmith" ./cmd/agentsmith
	done
}
race_tests() { CGO_ENABLED=1 sh scripts/test-go-race.sh compile >/dev/null; }

step "modules" go mod download
step "vet" go vet ./...
step "race test builds" race_tests
step "cross-builds" cross_builds
step "Windows builds and vet" windows
step "release builds" release_builds
echo "ci-warm-cache: done in $(($(now) - begun)) s"
