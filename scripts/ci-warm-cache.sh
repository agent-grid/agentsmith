#!/bin/sh
# ci-warm-cache.sh [--release-builds]: fill a new CI machine's Go caches before
# its runner takes jobs. On an empty cache, the race jobs spend minutes compiling
# what they otherwise reuse.
#
# Run it from a checkout of main, as the account the runner runs as, with the
# runner's own GOCACHE, GOMODCACHE and HOME if its environment sets them.
# Dependencies are reused from any checkout. Our own packages are reused only in
# the same directory, so the runner's own workspace
# (_work/agentsmith/agentsmith) is the best place for the checkout.
#
# --release-builds adds the builds of the release snapshot. They take minutes and
# help only the first race-server-rest job that makes one: in the daily run and
# manual runs, and on the few pull requests and pushes that touch release files.
#
# It never blocks a machine's setup: it stops after 15 minutes (20 with the
# release builds), and any failure prints a warning and exits 0. What it built
# until then is still reused. From an empty cache it took 6 and 7 minutes on two
# busy 8-core machines (GOMAXPROCS=3, without the release builds). It is
# safe to run twice; the second run is quick. It needs no secrets, runs no tests
# and leaves the checkout as it was. It downloads only public files: the modules
# in go.sum and, if no Go is installed, Go itself, all checked against checksums
# pinned here. If another Go version is installed, that Go fetches the right one
# and checks it against Go's public checksum database.
set -eu

limit=900
warn() { echo "ci-warm-cache: warning: $*; the first jobs here will compile more" >&2; }

if [ "${1:-}" != --within-limit ]; then
	release=
	if [ "$#" -eq 1 ] && [ "$1" = --release-builds ]; then
		release=yes
		limit=1200
		shift
	fi
	if [ "$#" -ne 0 ]; then
		warn "nothing done: its only argument is --release-builds"
	elif [ "$(id -u)" -eq 0 ]; then
		warn "nothing done: run it as the runner's account, not root, since the caches are per account"
	elif ! command -v timeout >/dev/null 2>&1; then
		warn "nothing done: there is no timeout command to limit it with"
	elif ! tmp=$(mktemp -d); then
		warn "nothing done: no temporary directory"
	else
		job=
		# A build that is just being stopped may still write there: try twice, and
		# never let the cleanup decide the exit status.
		# shellcheck disable=SC2329 # the traps call it
		clean() {
			chmod -R u+w "$tmp" 2>/dev/null || :
			rm -rf "$tmp" 2>/dev/null || { sleep 1 && rm -rf "$tmp"; } || :
		}
		# timeout gives the builds a process group of their own, which a signal to
		# this script does not reach. timeout passes it on.
		# shellcheck disable=SC2329 # the traps call it
		stop() {
			trap '' HUP INT TERM
			if [ -n "$job" ]; then
				kill "$job" 2>/dev/null || :
				wait "$job" || :
			fi
			exit "$1"
		}
		trap clean EXIT
		trap 'stop 129' HUP
		trap 'stop 130' INT
		trap 'stop 143' TERM
		status=0
		timeout -k 15 "$limit" sh "$0" --within-limit "$tmp" "$release" &
		job=$!
		wait "$job" || status=$?
		case $status in
		0) ;;
		124 | 137) warn "stopped after $limit s" ;;
		*) warn "stopped by a failure (exit $status)" ;;
		esac
	fi
	exit 0
fi

tmp=$2
release=$3
# Go and ci-tool.sh leave their work files behind when they are stopped, so
# those go where the outer part removes them.
TMPDIR=$tmp
GOTMPDIR=$tmp
export TMPDIR GOTMPDIR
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
step "server update tests" env CGO_ENABLED=0 go test -count=1 -exec true ./internal/serverupdate
step "race test builds" race_tests
step "cross-builds" cross_builds
step "Windows builds and vet" windows
[ -z "$release" ] || step "release builds" release_builds
echo "ci-warm-cache: done in $(($(now) - begun)) s"
