#!/bin/sh
# @@BASE_URL@@
#
# Agent Smith installer. Downloads the agentsmith binary for this machine,
# verifies its SHA-256 against checksums.txt and installs it. With --join it
# also enrolls the machine with a dashboard and installs the agent service.
#
#   curl --proto '=https' --proto-redir '=https' -fsSL <server-url>/install.sh |
#     AGENTSMITH_JOIN_TOKEN=asj_... sh -s -- --join <server-url>
#   curl --noproxy '*' -fsSL <server-url>/install.sh |   # plain http dashboard
#     AGENTSMITH_JOIN_TOKEN=asj_... sh -s -- --join <server-url> --allow-http
#   curl --proto '=https' --proto-redir '=https' -fsSL \
#     https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh | sh
#
# (The GitHub release URL works anonymously once the repository is public.)
# Downloads from an https:// base URL need curl; wget is only used for a plain
# http:// dashboard URL.
#
# Options:
#   --join URL      enroll with the dashboard at URL, then install the agent
#                   service. The join token is read from --join-token-file,
#                   AGENTSMITH_JOIN_TOKEN, or, when neither is given, prompted
#                   for on the terminal without echo (keeps it out of shell
#                   history).
#   --join-token-file FILE
#                   read the join token from the first line of FILE
#   --allow-http    passed to `agentsmith join` (plain HTTP over an encrypted
#                   overlay network only)
#   --name NAME     passed to `agentsmith join` (display name of this machine)
#   --non-interactive
#                   never prompt, even with a terminal: a missing join token
#                   is an error and sudo runs with -n (no password prompt).
#                   Also on when AGENTSMITH_NONINTERACTIVE=1 or when there is
#                   no terminal.
#   -h, --help      show this help
#
# Exit status: 0 done, 1 failed, 2 bad arguments; when `agentsmith join` fails
# its own exit code is passed through (3 not configured, 4 server unreachable,
# 5 join token refused; see SPEC.md §8).
#
# Environment:
#   AGENTSMITH_BASE_URL     download agentsmith-<os>-<arch> and checksums.txt
#                           from here instead of the GitHub release
#   AGENTSMITH_VERSION      release tag to install from GitHub (default: latest)
#   AGENTSMITH_INSTALL_DIR  install directory (default: /usr/local/bin, using
#                           sudo when needed, else ~/.local/bin)
#   AGENTSMITH_HOME         agent home (default: ~/.agentsmith); passed to
#                           join and to the service install explicitly
#   AGENTSMITH_JOIN_TOKEN   join token for --join (never pass it as an argument;
#                           leave it unset to be prompted instead)
#   AGENTSMITH_NONINTERACTIVE=1  same as --non-interactive
#
# For the dashboard server (GET /install.sh, SPEC.md §5.3): line 2 of this
# file is the base URL marker, the only line that contains it. Serve the file
# with that line replaced by (or with this line inserted after the shebang):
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

warn() {
	printf 'agentsmith: warning: %s\n' "$*" >&2
}

die() {
	printf 'agentsmith: error: %s\n' "$*" >&2
	exit 1
}

die_code() { # code message
	code=$1
	shift
	printf 'agentsmith: error: %s\n' "$*" >&2
	exit "$code"
}

die_usage() {
	die_code 2 "$*"
}

usage() {
	cat <<'EOF'
Install the agentsmith binary, and optionally enroll this machine.

  sh install.sh [--join URL [--join-token-file FILE] [--allow-http] [--name NAME]]
                [--non-interactive]

  --join URL      enroll with the dashboard at URL, then install the agent
                  service. The join token comes from --join-token-file,
                  AGENTSMITH_JOIN_TOKEN, or is prompted for on the terminal
                  without echo.
  --join-token-file FILE
                  read the join token from the first line of FILE
  --allow-http    allow a plain http:// dashboard URL (encrypted overlay only)
  --name NAME     display name for this machine on the dashboard
  --non-interactive
                  never prompt: no token prompt, sudo -n only

Exit status: 0 done, 1 failed, 2 bad arguments, or the exit code of
`agentsmith join` (3, 4, 5) when enrolling failed.

Environment: AGENTSMITH_BASE_URL, AGENTSMITH_VERSION, AGENTSMITH_INSTALL_DIR,
AGENTSMITH_HOME, AGENTSMITH_JOIN_TOKEN, AGENTSMITH_NONINTERACTIVE. See the
comments at the top of this script.
EOF
}

tmp_dir=""
tty_state=""
non_interactive=0
wget_proxy_off=""
cleanup() {
	if [ -n "$tty_state" ]; then
		stty "$tty_state" </dev/tty 2>/dev/null || true
		tty_state=""
		printf '\n' >/dev/tty 2>/dev/null || true
	fi
	if [ -n "$tmp_dir" ]; then
		rm -rf "$tmp_dir"
	fi
}

have() {
	command -v "$1" >/dev/null 2>&1
}

have_tty() {
	(: </dev/tty) 2>/dev/null
}

# sudo never prompts in non-interactive mode or without a terminal: with -n
# it fails at once instead of waiting for a password nobody will type.
run_sudo() {
	if [ "$non_interactive" = 1 ]; then
		sudo -n "$@"
	else
		sudo "$@"
	fi
}

# Reads the join token from the terminal into $join_token. Echo is turned off
# before the prompt appears, and the exit trap restores it on interruption.
prompt_join_token() {
	tty_state=$(stty -g </dev/tty) || die "cannot read the terminal settings"
	stty -echo </dev/tty
	printf 'Join token (input hidden): ' >/dev/tty
	IFS= read -r join_token </dev/tty || join_token=""
	stty "$tty_state" </dev/tty
	tty_state=""
	printf '\n' >/dev/tty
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

# HTTPS downloads need curl: it can refuse a redirect to plain http, and wget
# cannot (its --https-only applies to recursive downloads only). wget is used
# only when the base URL itself is plain http (a dashboard on a private
# overlay network).
check_downloader() {
	if have curl; then
		return 0
	fi
	case "$base_url" in
	https://*) die "need curl to download over HTTPS (wget cannot refuse a redirect to plain http)" ;;
	esac
	have wget || die "need curl or wget"
	# GNU wget turns a configured proxy off with --no-proxy; BusyBox wget
	# rejects that option and uses -Y off instead.
	if wget --help 2>&1 | grep -q -- --no-proxy; then
		wget_proxy_off=gnu
	else
		wget_proxy_off=busybox
	fi
}

# A plain http base URL is a dashboard on a private overlay network: fetch it
# directly, never through a configured proxy, since the binary and its
# checksum come over the same path.
download() { # url file
	if have curl; then
		case "$1" in
		https://*) curl -fsSL --retry 2 --proto '=https' --proto-redir '=https' -o "$2" "$1" ;;
		*) curl -fsSL --retry 2 --noproxy '*' -o "$2" "$1" ;;
		esac
	elif [ "$wget_proxy_off" = gnu ]; then
		wget -q --no-proxy -O "$2" "$1"
	else
		wget -q -Y off -O "$2" "$1"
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
		if [ "$non_interactive" = 1 ]; then
			say "installing to $install_dir with sudo -n"
		else
			say "installing to $install_dir with sudo (it may ask for your password)"
		fi
		if run_sudo mkdir -p "$install_dir" && run_sudo install -m 0755 "$1" "$install_dir/agentsmith"; then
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
			run_sudo xattr -d com.apple.quarantine "$1" || true
		else
			xattr -d com.apple.quarantine "$1" || true
		fi
	fi
}

# True when PATH (following symlinks) is owned by root and not writable by its
# group or others, so no unprivileged account can replace what root will run.
root_owned() { # path
	# shellcheck disable=SC2012 # only the mode and owner fields are read
	ls -ldL "$1" 2>/dev/null |
		awk '{ exit !($3 == "root" && substr($1, 6, 1) != "w" && substr($1, 9, 1) != "w") }'
}

# True when sudo itself declined to run a command (password needed, terminal
# needed, or not permitted), judging by its messages under LC_ALL=C.
sudo_declined() { # stderr-file
	grep -E -q '^sudo: |is not allowed to execute|not in the sudoers|may not run sudo' "$1"
}

# True when only the owner may access FILE: no group or other permission
# bits in the mode `ls -ln` shows (characters 5-10 of the mode field).
private_file() { # file
	# shellcheck disable=SC2012 # only the mode field is read
	LC_ALL=C ls -lnd -- "$1" 2>/dev/null | awk '{ exit !(substr($1, 5, 6) == "------") }'
}

# Prints "<inode> <type> <uid>" for a path, as `ls -lnid` shows it;
# fd_identity follows the link, for /dev/fd/N.
file_identity() { # path
	# shellcheck disable=SC2012 # only the inode, mode and owner fields are read
	LC_ALL=C ls -lnid -- "$1" 2>/dev/null | awk '{ print $1, substr($2, 1, 1), $4 }'
}
fd_identity() { # /dev/fd/N
	# shellcheck disable=SC2012 # only the inode, mode and owner fields are read
	LC_ALL=C ls -lnidL -- "$1" 2>/dev/null | awk '{ print $1, substr($2, 1, 1), $4 }'
}

# True when DIR (followed if it is a symlink) belongs to this user or root,
# and group and others cannot write to it unless it is sticky: then nobody
# else can swap the entries in it.
dir_safe() { # dir
	# shellcheck disable=SC2012 # only the mode and owner fields are read
	LC_ALL=C ls -lndL -- "$1" 2>/dev/null | awk -v me="$(id -u)" '{
		m = $1
		if ($3 != me && $3 != 0) exit 1
		if (substr(m, 6, 1) != "w" && substr(m, 9, 1) != "w") exit 0
		exit !(substr(m, 10, 1) == "t" || substr(m, 10, 1) == "T")
	}'
}

# Reads the first line of a token file into $join_token. The file must be a
# private regular file owned by this user, in a directory nobody else can
# change. The checks and the read refer to the same file: the file is opened
# once, the open descriptor is compared with the checked inode through
# /dev/fd, and the path is checked again after the read. No message repeats
# the path (a token may have been passed in its place). See SPEC.md §8 for
# what POSIX sh cannot rule out.
read_join_token_file() { # file
	f=$1
	case "$f" in
	*/*) d=${f%/*} ;;
	*) d=. ;;
	esac
	[ -n "$d" ] || d=/
	dir_safe "$d" ||
		die_usage "the --join-token-file directory must belong to you or root and not be writable by group or others (unless sticky)"
	if [ -L "$f" ] || [ ! -f "$f" ] || [ -p "$f" ] || [ ! -r "$f" ]; then
		die_usage "--join-token-file must name a regular file you can read, not a symlink"
	fi
	before=$(file_identity "$f")
	case "$before" in
	*" - $(id -u)") ;;
	*) die_usage "--join-token-file must name a regular file you own" ;;
	esac
	private_file "$f" ||
		die_usage "the --join-token-file file is accessible to group or others; run chmod 600 on it and retry"
	opened=""
	join_token=""
	# Re-checked right before the one open: a FIFO here would block.
	if [ -f "$f" ] && [ ! -p "$f" ] && [ ! -L "$f" ]; then
		{
			opened=$(fd_identity /dev/fd/3)
			IFS= read -r join_token <&3 || true
		} 3<"$f" || die_usage "cannot read the --join-token-file file"
	else
		die_usage "--join-token-file must name a regular file you can read, not a symlink"
	fi
	after=$(file_identity "$f")
	# /dev/fd may be missing on some systems; then before/after must agree.
	if [ "$after" != "$before" ] || { [ -n "$opened" ] && [ "${opened%% *}" != "${before%% *}" ]; }; then
		join_token=""
		die_usage "the --join-token-file file changed while it was read; refusing"
	fi
	[ -n "$join_token" ] || die_usage "the --join-token-file file is empty"
}

file_sum() { # file; prints nothing when it does not exist
	if [ -f "$1" ]; then
		cksum <"$1" 2>/dev/null || true
	fi
}

join_machine() { # bin; sets $runner_failed
	bin=$1
	runner_failed=0
	set -- join "$join_url" -
	if [ "$allow_http" = 1 ]; then
		set -- "$@" --allow-http
	fi
	if [ -n "$join_name" ]; then
		set -- "$@" --name "$join_name"
	fi
	agent_json=$agent_home/agent.json
	before=$(file_sum "$agent_json")
	say "enrolling with $join_url"
	# The token goes to agentsmith on stdin ("-"): never in argv, never in an
	# environment, never printed. printf is a shell builtin, so the token does
	# not appear in the process list either.
	set +e
	printf '%s\n' "$join_token" | AGENTSMITH_HOME=$agent_home "$bin" "$@"
	join_rc=$?
	set -e
	join_token=""
	if [ "$join_rc" = 0 ]; then
		return 0
	fi
	after=$(file_sum "$agent_json")
	if [ -n "$after" ] && [ "$after" != "$before" ]; then
		# `agentsmith join` saves the enrollment before it sets up a runner from
		# the token's runner spec, so this failure was the runner only.
		runner_failed=1
		warn "this machine is enrolled, but creating its runner failed (see the error above)"
		warn "installing the agent service anyway; add the runner later with: $bin runner add --repo OWNER/REPO --token -"
		return 0
	fi
	case "$join_rc" in
	2 | 3 | 4 | 5) ;;
	*) join_rc=1 ;;
	esac
	die_code "$join_rc" "join failed; agentsmith is installed at $bin but this machine is not enrolled; fix the error above and rerun the installer"
}

install_service() { # bin
	bin=$1
	user=$(id -un)
	if [ "$(id -u)" = 0 ]; then
		say "installing the agent service (system service running as root)"
		AGENTSMITH_HOME=$agent_home "$bin" service install agent --user "$user" </dev/null ||
			die "service install failed; the enrollment is saved in $agent_home; retry with: AGENTSMITH_HOME=$agent_home $bin service install agent --user $user"
		return 0
	fi
	# A system service runs the binary as root, so only try one when root owns
	# the binary and its directory. `sudo -l` is no answer (sudoers can list a
	# command it will not run without a password), so run the command itself
	# with sudo -n. If sudo declines, fall back to a user service; if the
	# service install itself fails, stop with its error.
	if root_owned "$install_dir" && root_owned "$bin" && have sudo; then
		set -- env AGENTSMITH_HOME="$agent_home" "$bin" service install agent --user "$user"
		say "installing the agent service (system service running as $user)"
		sudo_err=$tmp_dir/sudo.err
		if LC_ALL=C sudo -n "$@" </dev/null 2>"$sudo_err"; then
			cat "$sudo_err" >&2
			return 0
		fi
		if sudo_declined "$sudo_err"; then
			say "sudo will not run that without a password; installing a user service instead"
		else
			cat "$sudo_err" >&2
			die "service install failed; the enrollment is saved in $agent_home; retry with: sudo $*"
		fi
	fi
	say "installing the agent service (user service)"
	AGENTSMITH_HOME=$agent_home "$bin" service install agent </dev/null ||
		die "service install failed; the enrollment is saved in $agent_home; retry with: AGENTSMITH_HOME=$agent_home $bin service install agent"
	if [ "$os" = linux ]; then
		say "note: a user service stops when you log out. To keep it running, run once:"
		printf '  sudo loginctl enable-linger %s\n' "$user"
	else
		say "note: a LaunchAgent runs only while $user is logged in; on a headless Mac, turn on automatic login for $user"
	fi
}

main() {
	# The join token passes through shell variables: no tracing, no
	# auto-export. Read it first, then drop it from the environment before any
	# other command runs.
	set +x +a
	unset join_token
	join_token=${AGENTSMITH_JOIN_TOKEN:-}
	unset AGENTSMITH_JOIN_TOKEN

	join_set=0
	join_url=""
	join_token_file=""
	if [ "${AGENTSMITH_NONINTERACTIVE:-}" = 1 ]; then
		non_interactive=1
	fi
	join_name=""
	allow_http=0
	while [ $# -gt 0 ]; do
		case "$1" in
		--join)
			[ $# -ge 2 ] || die_usage "--join needs a URL"
			join_set=1
			join_url=$2
			shift 2
			;;
		--join=*)
			join_set=1
			join_url=${1#--join=}
			shift
			;;
		--join-token-file)
			[ $# -ge 2 ] || die_usage "--join-token-file needs a file"
			join_token_file=$2
			shift 2
			;;
		--join-token-file=*)
			join_token_file=${1#--join-token-file=}
			shift
			;;
		--non-interactive)
			non_interactive=1
			shift
			;;
		--name)
			[ $# -ge 2 ] || die_usage "--name needs a value"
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
			# Never repeat it: a token may have been passed in the wrong place.
			die_usage "unexpected argument (see --help)"
			;;
		esac
	done

	trap cleanup EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM HUP

	agent_home=${AGENTSMITH_HOME:-${HOME:?HOME is not set}/.agentsmith}
	if [ "$join_set" = 1 ]; then
		case "$join_url" in
		http://?* | https://?*) ;;
		*) die_usage "--join needs an http:// or https:// URL" ;;
		esac
		if [ "$(id -u)" = 0 ]; then
			warn "running as root: this machine will enroll, but managed runners refuse to run as root, so no runner can be created here; run the installer as a regular account to get managed runners"
		fi
		if [ -n "$join_token_file" ]; then
			[ -z "$join_token" ] || die_usage "give the join token once: AGENTSMITH_JOIN_TOKEN or --join-token-file, not both"
			read_join_token_file "$join_token_file"
		fi
		if [ -z "$join_token" ]; then
			if [ "$non_interactive" = 1 ] || ! have_tty; then
				die_usage "--join needs a join token: set AGENTSMITH_JOIN_TOKEN or pass --join-token-file FILE (create one with: agentsmith server token create)"
			fi
			prompt_join_token
			[ -n "$join_token" ] || die_usage "no join token entered"
		fi
	elif [ "$allow_http" = 1 ] || [ -n "$join_name" ] || [ -n "$join_token_file" ]; then
		die_usage "--allow-http, --name and --join-token-file only apply with --join"
	fi
	# Without a terminal nobody can answer a sudo password prompt.
	if ! have_tty; then
		non_interactive=1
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
	check_downloader
	have sha256sum || have shasum || die "need sha256sum or shasum to verify the download"
	have awk || die "need awk"

	asset=agentsmith-$os-$arch
	tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/agentsmith.XXXXXX") || die "cannot create a temporary directory"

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

	if [ "$join_set" = 1 ]; then
		join_machine "$bin"
		install_service "$bin"
		if [ "$runner_failed" = 1 ]; then
			die "enrolled and the agent service is installed, but the runner was not created (see the warning above)"
		fi
		say "done; this machine should appear on the dashboard within 15 seconds"
	fi
}

main "$@"
