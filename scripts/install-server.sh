#!/bin/sh
# Builds Agent Smith from this checkout and sets up the dashboard on this
# machine: build, install the binary, create the dashboard once, stage the
# release files new machines download, and run it as a service.
#
# Run it from the repository root as the account that will own the
# dashboard (not root; it uses sudo where it must). Safe to re-run: it
# rebuilds, reinstalls, re-stages dist/ and restarts the service, but never
# re-creates an existing dashboard or resets its password.
#
#   sh scripts/install-server.sh                 # dashboard on this machine's Tailscale address
#   sh scripts/install-server.sh --listen ADDR --public-url URL --insecure-http
#   sh scripts/install-server.sh --dry-run       # print the commands, change nothing
#
# Arguments other than the ones below go to `agentsmith server init` on the
# first run (default: --tailscale). See docs/setup.md for TLS and the rest.
#
#   --dry-run     print each command instead of running it
#   --no-service  skip `service install` (run `agentsmith server` yourself)
#   -h, --help    show this help
#
# Environment:
#   AGENTSMITH_BIN_DIR   where the binary goes (default /usr/local/bin)
#   AGENTSMITH_DATA_DIR  the dashboard's data directory
#                        (default ~/.agentsmith/server)

set -eu

dry_run=0
service=1
init_args=

usage() {
	sed -n '2,25p' "$0" | sed 's/^# \{0,1\}//'
}

die() {
	printf 'install-server: %s\n' "$*" >&2
	exit 1
}

# run prints the command; it runs it unless --dry-run.
run() {
	printf '+ %s\n' "$*"
	[ "$dry_run" -eq 1 ] || "$@"
}

for arg do
	case $arg in
		--dry-run) dry_run=1 ;;
		--no-service) service=0 ;;
		-h | --help) usage; exit 0 ;;
		*) init_args="$init_args $arg" ;;
	esac
done
[ -n "$init_args" ] || init_args=--tailscale

[ -f Makefile ] && [ -f cmd/agentsmith/main.go ] ||
	die "run this from the agentsmith repository root"
[ "$(id -u)" -ne 0 ] ||
	die "run this as the account that will own the dashboard, not as root"
for tool in make go; do
	command -v "$tool" >/dev/null 2>&1 || die "$tool is required"
done

bin_dir=${AGENTSMITH_BIN_DIR:-/usr/local/bin}
data_dir=${AGENTSMITH_DATA_DIR:-$HOME/.agentsmith/server}
bin=$bin_dir/agentsmith

# sudo only where this account cannot write.
sudo=
if [ ! -w "$bin_dir" ]; then
	command -v sudo >/dev/null 2>&1 || die "sudo is required to write $bin_dir"
	sudo=sudo
fi

# 1. Build the binary for this machine, and dist/ for the machines that join.
run make build dist

# 2. Install it (replacing an older one is fine).
run $sudo mkdir -p "$bin_dir"
run $sudo install -m 0755 bin/agentsmith "$bin"

# 3. Create the dashboard once. A second init would reset the password.
first_run=0
if [ -f "$data_dir/server.json" ]; then
	printf 'Dashboard already set up in %s: skipping server init, so the admin password stays the same.\n' "$data_dir"
else
	first_run=1
	# shellcheck disable=SC2086 # init_args holds separate words on purpose
	run "$bin" server init --data-dir "$data_dir" $init_args
fi

# 4. Stage the release files the dashboard serves to new machines.
run mkdir -p "$data_dir/dist"
run cp dist/agentsmith-darwin-amd64 dist/agentsmith-darwin-arm64 \
	dist/agentsmith-linux-amd64 dist/agentsmith-linux-arm64 \
	dist/checksums.txt dist/install.sh "$data_dir/dist/"

# 5. Run it as a service (re-running restarts it on the new binary).
if [ "$service" -eq 1 ]; then
	run sudo "$bin" service install server --user "$(id -un)" --data-dir "$data_dir"
fi

# Where to sign in.
url=
if [ -f "$data_dir/server.json" ]; then
	url=$(sed -n 's/.*"public_url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$data_dir/server.json" | head -n 1)
fi
echo
echo "Agent Smith dashboard: ${url:-the URL server init printed above}"
if [ "$first_run" -eq 1 ]; then
	echo "First login: the admin password server init printed above (shown once)."
else
	echo "First login: your existing admin password."
fi
echo "Lost it? Run: $bin server passwd --data-dir $data_dir"
