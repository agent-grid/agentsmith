#!/bin/sh
# @@BASE_URL@@
#
# Agent Smith installer. Downloads the agentsmith binary for this machine,
# verifies its SHA-256 against checksums.txt and installs it. With --join it
# also enrolls the machine with a dashboard and installs the agent service.
#
#   curl -fsSL https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh | sh
#   curl -fsSL <server-url>/install.sh | AGENTSMITH_JOIN_TOKEN=asj_... sh -s -- --join <server-url>
#
# Options:
#   --join URL      enroll with the dashboard at URL, then install the agent
#                   service. The join token is read from AGENTSMITH_JOIN_TOKEN.
#   --allow-http    passed to `agentsmith join` (plain HTTP over an encrypted
#                   overlay network only)
#   --name NAME     passed to `agentsmith join` (display name of this machine)
#   -h, --help      show this help
#
# Environment:
#   AGENTSMITH_BASE_URL     download agentsmith-<os>-<arch> and checksums.txt
#                           from here instead of the GitHub release
#   AGENTSMITH_VERSION      release tag to install from GitHub (default: latest)
#   AGENTSMITH_INSTALL_DIR  install directory (default: /usr/local/bin, using
#                           sudo when needed, else ~/.local/bin)
#   AGENTSMITH_JOIN_TOKEN   join token for --join (never pass it as an argument)
#
# For the dashboard server (GET /install.sh, SPEC.md §5.3): serve this file
# with one line inserted right after the shebang (or replacing the
# "# @@BASE_URL@@" marker line, which is equivalent):
#
#   AGENTSMITH_BASE_URL='<public_url>/dl'
#
# Single-quote the value and refuse a public_url that contains a single quote,
# a backslash or a newline. Change nothing else. The served value wins over
# the caller's environment, so binaries always come from that dashboard.
#
# The script is wrapped in main() so a truncated download runs nothing.

set -eu

say() {
	printf 'agentsmith: %s\n' "$*"
}

die() {
	printf 'agentsmith: error: %s\n' "$*" >&2
	exit 1
}

usage() {
	cat <<'EOF'
Install the agentsmith binary, and optionally enroll this machine.

  sh install.sh [--join URL [--allow-http] [--name NAME]]

  --join URL      enroll with the dashboard at URL (token from the
                  AGENTSMITH_JOIN_TOKEN environment variable), then install
                  the agent service
  --allow-http    allow a plain http:// dashboard URL (encrypted overlay only)
  --name NAME     display name for this machine on the dashboard

Environment: AGENTSMITH_BASE_URL, AGENTSMITH_VERSION, AGENTSMITH_INSTALL_DIR,
AGENTSMITH_JOIN_TOKEN. See the comments at the top of this script.
EOF
}

tmp_dir=""
cleanup() {
	if [ -n "$tmp_dir" ]; then
		rm -rf "$tmp_dir"
	fi
}

have() {
	command -v "$1" >/dev/null 2>&1
}

detect_platform() {
	uname_s=$(uname -s)
	uname_m=$(uname -m)
	case "$uname_s" in
	Darwin) os=darwin ;;
	Linux) os=linux ;;
	*) die "unsupported operating system: $uname_s (supported: macOS and Linux)" ;;
	esac
	case "$uname_m" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "unsupported CPU architecture: $uname_m (supported: x86_64 and arm64)" ;;
	esac
	# An x86_64 shell under Rosetta 2 on Apple silicon: install the native binary.
	if [ "$os" = darwin ] && [ "$arch" = amd64 ] &&
		[ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then
		arch=arm64
	fi
}

download() { # url file
	if have curl; then
		curl -fsSL --retry 2 -o "$2" "$1"
	else
		wget -q -O "$2" "$1"
	fi
}

sha256_of() { # file
	if have sha256sum; then
		sha256sum "$1" | awk '{ print $1 }'
	else
		shasum -a 256 "$1" | awk '{ print $1 }'
	fi
}

# Prints the checksum listed for $2 in checksums file $1. Fails unless there
# is exactly one entry. Accepts "<hex>  <name>" and "<hex> *<name>".
expected_sha256() { # checksums-file name
	tr -d '\r' <"$1" | awk -v f="$2" '
		$2 == f || $2 == ("*" f) { print $1; n++ }
		END { if (n != 1) exit 1 }'
}

choose_install_dir() {
	use_sudo=0
	if [ -n "${AGENTSMITH_INSTALL_DIR:-}" ]; then
		install_dir=$AGENTSMITH_INSTALL_DIR
	elif [ "$(id -u)" = 0 ] || [ -w /usr/local/bin ] ||
		{ [ ! -e /usr/local/bin ] && [ -w /usr/local ]; }; then
		install_dir=/usr/local/bin
	elif have sudo; then
		install_dir=/usr/local/bin
		use_sudo=1
	else
		install_dir=${HOME:?HOME is not set}/.local/bin
	fi
}

install_binary() { # src
	if [ "$use_sudo" = 1 ]; then
		say "installing to $install_dir with sudo (it may ask for your password)"
		if sudo mkdir -p "$install_dir" && sudo install -m 0755 "$1" "$install_dir/agentsmith"; then
			return 0
		fi
		install_dir=${HOME:?HOME is not set}/.local/bin
		use_sudo=0
		say "sudo failed; installing to $install_dir instead"
	fi
	mkdir -p "$install_dir" || die "cannot create $install_dir"
	install -m 0755 "$1" "$install_dir/agentsmith" || die "cannot write $install_dir/agentsmith"
}

clear_quarantine() { # file
	if [ "$os" = darwin ] && have xattr &&
		xattr -p com.apple.quarantine "$1" >/dev/null 2>&1; then
		if [ "$use_sudo" = 1 ]; then
			sudo xattr -d com.apple.quarantine "$1" || true
		else
			xattr -d com.apple.quarantine "$1" || true
		fi
	fi
}

join_and_install_service() { # bin
	bin=$1
	set -- join "$join_url"
	if [ "$allow_http" = 1 ]; then
		set -- "$@" --allow-http
	fi
	if [ -n "$join_name" ]; then
		set -- "$@" --name "$join_name"
	fi
	say "enrolling with $join_url"
	# The token reaches agentsmith only through its environment; it is never
	# an argument and never printed.
	if ! AGENTSMITH_JOIN_TOKEN=$join_token "$bin" "$@" </dev/null; then
		die "join failed; agentsmith is installed at $bin but this machine is not enrolled"
	fi
	join_token=""

	user=$(id -un)
	if [ "$(id -u)" = 0 ]; then
		say "installing the agent service (system service running as root)"
		say "note: managed runners refuse to run as root; prefer a regular account"
		"$bin" service install agent --user "$user" </dev/null ||
			die "service install failed; enrollment is saved, retry with: $bin service install agent --user $user"
	elif have sudo && sudo -n true </dev/null >/dev/null 2>&1; then
		say "installing the agent service (system service running as $user)"
		sudo "$bin" service install agent --user "$user" </dev/null ||
			die "service install failed; enrollment is saved, retry with: sudo $bin service install agent --user $user"
	else
		say "installing the agent service (user service; passwordless sudo is not available)"
		"$bin" service install agent </dev/null ||
			die "service install failed; enrollment is saved, retry with: $bin service install agent"
		if [ "$os" = linux ]; then
			say "note: a user service stops when you log out. To keep it running, run once:"
			printf '  sudo loginctl enable-linger %s\n' "$user"
		fi
	fi
	say "done; this machine should appear on the dashboard within 15 seconds"
}

main() {
	join_url=""
	join_name=""
	allow_http=0
	while [ $# -gt 0 ]; do
		case "$1" in
		--join)
			[ $# -ge 2 ] || die "--join needs a URL"
			join_url=$2
			shift 2
			;;
		--join=*)
			join_url=${1#--join=}
			shift
			;;
		--name)
			[ $# -ge 2 ] || die "--name needs a value"
			join_name=$2
			shift 2
			;;
		--name=*)
			join_name=${1#--name=}
			shift
			;;
		--allow-http)
			allow_http=1
			shift
			;;
		-h | --help)
			usage
			exit 0
			;;
		*)
			die "unknown argument: $1 (see --help)"
			;;
		esac
	done

	# Take the join token out of the environment so only `agentsmith join`
	# ever sees it.
	join_token=${AGENTSMITH_JOIN_TOKEN:-}
	unset AGENTSMITH_JOIN_TOKEN
	if [ -n "$join_url" ]; then
		case "$join_url" in
		http://?* | https://?*) ;;
		*) die "--join needs an http:// or https:// URL" ;;
		esac
		[ -n "$join_token" ] || die "--join needs the join token in the AGENTSMITH_JOIN_TOKEN environment variable"
	elif [ "$allow_http" = 1 ] || [ -n "$join_name" ]; then
		die "--allow-http and --name only apply with --join"
	fi

	if [ -n "${AGENTSMITH_BASE_URL:-}" ]; then
		base_url=${AGENTSMITH_BASE_URL%/}
	elif [ -n "${AGENTSMITH_VERSION:-}" ]; then
		case "$AGENTSMITH_VERSION" in
		*[!A-Za-z0-9._-]*) die "AGENTSMITH_VERSION must be a release tag such as v0.1.0" ;;
		esac
		base_url=https://github.com/agent-grid/agentsmith/releases/download/$AGENTSMITH_VERSION
	else
		base_url=https://github.com/agent-grid/agentsmith/releases/latest/download
	fi
	case "$base_url" in
	http://?* | https://?*) ;;
	*) die "AGENTSMITH_BASE_URL must start with http:// or https://" ;;
	esac

	detect_platform
	have curl || have wget || die "need curl or wget"
	have sha256sum || have shasum || die "need sha256sum or shasum to verify the download"
	have awk || die "need awk"

	asset=agentsmith-$os-$arch
	tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/agentsmith.XXXXXX") || die "cannot create a temporary directory"
	trap cleanup EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM HUP

	say "downloading $asset from $base_url"
	download "$base_url/$asset" "$tmp_dir/$asset" || die "download failed: $base_url/$asset"
	download "$base_url/checksums.txt" "$tmp_dir/checksums.txt" || die "download failed: $base_url/checksums.txt"

	want=$(expected_sha256 "$tmp_dir/checksums.txt" "$asset") ||
		die "checksums.txt has no single entry for $asset; refusing to install"
	want=$(printf '%s' "$want" | tr 'A-F' 'a-f')
	case "$want" in
	*[!0-9a-f]*) die "checksums.txt entry for $asset is malformed; refusing to install" ;;
	esac
	[ ${#want} -eq 64 ] || die "checksums.txt entry for $asset is malformed; refusing to install"
	got=$(sha256_of "$tmp_dir/$asset" | tr 'A-F' 'a-f')
	[ "$got" = "$want" ] || die "SHA-256 mismatch for $asset; refusing to install"
	say "checksum ok"

	choose_install_dir
	install_binary "$tmp_dir/$asset"
	install_dir=$(CDPATH='' cd -- "$install_dir" && pwd)
	bin=$install_dir/agentsmith
	clear_quarantine "$bin"
	version=$("$bin" version </dev/null) || die "installed $bin but it does not run"
	say "installed $bin ($version)"

	case ":${PATH:-}:" in
	*":$install_dir:"*) ;;
	*)
		say "note: $install_dir is not on your PATH; add this to your shell profile:"
		# shellcheck disable=SC2016 # $PATH is meant literally here
		printf '  export PATH="%s:$PATH"\n' "$install_dir"
		;;
	esac

	if [ -n "$join_url" ]; then
		join_and_install_service "$bin"
	fi
}

main "$@"
