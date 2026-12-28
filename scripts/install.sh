#!/bin/sh
# @@BASE_URL@@
# agentsmith-installer-level: 3
#
# AgentSmith installer. Downloads the agentsmith binary for this machine,
# verifies its SHA-256 against checksums.txt and installs it. With --server it
# also sets up the dashboard on this machine; with --join it enrolls the
# machine with a dashboard and installs the agent service; with --upgrade it
# upgrades the agent of an enrolled machine.
#
# The dashboard, in one line (as root or as an account that can use sudo):
#
#   curl --proto '=https' -fsSL https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh | sh -s -- --server
#
# (--proto '=https' also holds for every redirect, so --proto-redir adds
# nothing; -f keeps an HTTP error page out of sh. A failed download leaves
# sh nothing to run, and the pipe exits 0 after curl's error line; scripts
# use `curl ... -o install.sh && sh install.sh --server`.)
#
# or from a clone: make dist && sh scripts/install.sh --server --from-dist dist
#
# The dashboard shows these commands. The script is fetched in full from that
# one origin (a redirect is an error, never a body) and runs only when the
# fetch succeeded with a final HTTP 200 (curl appends the status):
#
#   if as_sh=$(curl -fsS --connect-timeout 10 --proto '=https' -L --max-redirs 0 -w '%{http_code}' '<server-url>/install.sh'); then
#     case $as_sh in *200) printf '%s\n' "${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=asj_... sh -s -- --join '<server-url>';;
#     *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac
#   else (curl 6, 7, 28: "Can't reach the dashboard at <server-url>. …"); false; fi
#   (plain http dashboard: --noproxy '*' instead of --proto '=https', and --allow-http after the URL)
#   (upgrade: the same, with `sh -s -- --upgrade '<server-url>'` and no token)
#   curl --proto '=https' -fsSL \
#     https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh | sh
#
# (The GitHub release URL works anonymously once the repository is public.)
# Downloads from an https:// base URL need curl; wget is only used for a plain
# http:// dashboard URL.
#
# Options:
#   --server        set up the dashboard on this machine: the binary, the
#                   system account 'agentsmith-server', `agentsmith server
#                   init` (first run only), the release files it serves to
#                   joining machines in <data-dir>/dist, and its system
#                   service. Safe to re-run. See "The dashboard" below.
#   --listen ADDR, --public-url URL, --insecure-http
#                   with --server: passed to the first `server init`
#                   (default: this machine's Tailscale address, port 7878)
#   --from-dist DIR with --server: take the files from a clone's `make dist`
#                   output instead of downloading them (still checked
#                   against DIR/checksums.txt). DIR, its parents and its
#                   files must be owned by root or you and closed to
#                   group and others, or nothing is done
#   --join URL      enroll with the dashboard at URL, then install the agent
#                   service. The join token is read from --join-token-file,
#                   AGENTSMITH_JOIN_TOKEN, or, when neither is given, prompted
#                   for on the terminal without echo (keeps it out of shell
#                   history). On a machine already enrolled with URL it
#                   upgrades instead, and no token is read or used.
#   --join-token-file FILE
#                   read the join token from the first line of FILE (only when
#                   the machine is not enrolled with URL)
#   --upgrade URL   upgrade the agent of a machine enrolled with URL to the
#                   dashboard's build (`agentsmith upgrade`). No token.
#   --allow-http    allow a plain http:// dashboard URL (encrypted overlay
#                   network only)
#   --allow-downgrade  passed to `agentsmith upgrade`
#   --re-enroll     with --join: enroll again under a new identity
#   --name NAME     passed to `agentsmith join` (display name of this machine)
#   --user NAME     as root, with --join: run the agent as this existing
#                   account instead of 'agentsmith' (see "As root" below);
#                   with --server: run the dashboard as this existing
#                   account instead of 'agentsmith-server'
#   --non-interactive
#                   never prompt, even with a terminal: a missing join token
#                   is an error and sudo runs with -n (no password prompt).
#                   Also on when AGENTSMITH_NONINTERACTIVE=1 or when there is
#                   no terminal.
#   -h, --help      show this help
#
# Exit status: 0 done, 1 failed, 2 bad arguments; when `agentsmith join` fails
# its own exit code is passed through (3 not configured, 4 server unreachable,
# 5 join token refused; see SPEC.md §8), and so is the exit code of
# `agentsmith upgrade` (3 restored to the old version, 4 not confirmed).
#
# Environment:
#   AGENTSMITH_BASE_URL     download agentsmith-<os>-<arch> and checksums.txt
#                           from here instead of the GitHub release; no
#                           redirect is followed from it
#   AGENTSMITH_VERSION      release tag to install from GitHub (default: latest)
#   AGENTSMITH_INSTALL_DIR  install directory (default: /usr/local/bin, using
#                           sudo when needed, else ~/.local/bin)
#   AGENTSMITH_HOME         agent home (default: ~/.agentsmith); passed to
#                           join and to the service install explicitly
#   AGENTSMITH_JOIN_TOKEN   join token for --join (never pass it as an argument;
#                           leave it unset to be prompted instead)
#   AGENTSMITH_NONINTERACTIVE=1  same as --non-interactive
#   AGENTSMITH_ACCOUNT_HOME home of the 'agentsmith' account a root --join
#                           creates (default /var/lib/agentsmith-agent)
#   AGENTSMITH_SERVER_ACCOUNT_HOME
#                           home of the 'agentsmith-server' account --server
#                           creates (default /var/lib/agentsmith-server)
#
# As root, --join creates the system account 'agentsmith' when it is missing
# (no login, no password, no sudo, no admin group), enrolls as it and installs
# the system service for it, so managed runners can run (they refuse root).
# An account with sudo rights, an admin group or SSH login keys is refused.
# Every curl has --connect-timeout 10; an unreachable dashboard stops with
# "Can't reach the dashboard at <url>. Is this machine on the same network
# (Tailscale)?".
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
# Line 3 is the installer level the server's manifest reports (level 2 adds
# --upgrade; level 3 adds the join-link presets below).
#
# Join link (GET /join/<code>, SPEC.md §5.3): the dashboard serves this file
# with line 2 replaced by single-quoted presets,
#
#   AGENTSMITH_BASE_URL='<public_url>/dl'; as_preset_join='<public_url>'; as_preset_allow_http=1; as_preset_token='asc_<16>'
#
# (as_preset_allow_http only for an approved plain-http public_url), for
# `curl -fsS --connect-timeout 10 [-x ''] <public_url>/join/<code> | sh`. The presets win:
# --join, --upgrade, --join-token-file, --allow-http and AGENTSMITH_JOIN_TOKEN
# are refused (exit 2), so the code only ever goes to the baked URL. --name,
# --non-interactive and --re-enroll still work through `sh -s -- …`. The
# served /install.sh sets the presets empty.
#
# When root is needed, root runs only bytes it has checked: the verified file
# is copied into the root-owned install directory under a fresh name, and one
# root shell re-checks the directory ancestry and the copy, hashes it, and
# only on a match uses it. Root never executes a file from a user's temporary
# directory.
#
# The script is wrapped in main() so a truncated download runs nothing.

set -eu

# --server is what a new user runs first, so it prints a header, numbered
# steps with indented details, and a closing summary ($pretty). The other
# modes keep one "agentsmith: ..." line per event.
pretty=0
step_n=0
step_total=7
admin_pw=""
recover_hint=""

say() {
	if [ "$pretty" = 1 ]; then
		printf '      %s\n' "$*"
	else
		printf 'agentsmith: %s\n' "$*"
	fi
}

step() { # what
	[ "$pretty" = 1 ] || return 0
	step_n=$((step_n + 1))
	printf '\n[%d/%d] %s\n' "$step_n" "$step_total" "$*"
}

warn() {
	printf 'agentsmith: warning: %s\n' "$*" >&2
}

# After `server init` the admin password is on screen (step 5). If the run
# then stops (an error, Ctrl-C, TERM), the exit trap says so and how to set
# a new one, since a re-run skips init. Only the hint, never the password.
remind_password() {
	if [ -n "$recover_hint" ]; then
		printf '\nThe dashboard was created: its admin password is shown in step 5 above. Lost it? Set a new one with:\n  %s\n' "$recover_hint" >&2
		recover_hint=""
	fi
}

die() {
	[ "$pretty" = 0 ] || printf '\n' >&2
	printf 'agentsmith: error: %s\n' "$*" >&2
	exit 1
}

# die_fix PROBLEM FIX...: the problem on one line, then each way to fix it
# on its own indented line.
die_fix() {
	[ "$pretty" = 0 ] || printf '\n' >&2
	printf 'agentsmith: error: %s\n' "$1" >&2
	shift
	for l; do
		printf '  %s\n' "$l" >&2
	done
	exit 1
}

die_code() { # code message
	code=$1
	shift
	[ "$pretty" = 0 ] || printf '\n' >&2
	printf 'agentsmith: error: %s\n' "$*" >&2
	exit "$code"
}

die_usage() {
	die_code 2 "$*"
}

usage() {
	cat <<'EOF'
Install the agentsmith binary, and optionally set up the dashboard, or
enroll or upgrade this machine.

  sh install.sh --server [--from-dist DIR] [--listen ADDR] [--public-url URL]
                [--insecure-http] [--user NAME] [--non-interactive]
  sh install.sh [--join URL [--join-token-file FILE] [--allow-http] [--name NAME]
                [--re-enroll] [--user NAME] [--provision-allow LIST]] [--non-interactive]
  sh install.sh --upgrade URL [--allow-http] [--allow-downgrade] [--non-interactive]

  --server           set up the dashboard on this machine (as root or with
                     sudo): the binary, the system account 'agentsmith-server',
                     server init (first run only), the release files joining
                     machines download, and the system service. Prints the
                     URL and how to sign in. Safe to re-run.
  --listen ADDR, --public-url URL, --insecure-http
                     with --server: passed to the first server init
                     (default: this machine's Tailscale address, port 7878)
  --from-dist DIR    with --server: use a clone's make dist output instead
                     of downloading the release; DIR, its parents and its
                     files must be owned by root or you, closed to others

  --join URL         enroll with the dashboard at URL, then install the agent
                     service. The join token comes from --join-token-file,
                     AGENTSMITH_JOIN_TOKEN, or is prompted for on the terminal
                     without echo. On a machine already enrolled with URL it
                     upgrades instead and reads no token.
  --join-token-file FILE
                     read the join token from the first line of FILE
  --upgrade URL      upgrade the agent of a machine enrolled with URL
  --allow-http       allow a plain http:// dashboard URL (encrypted overlay only)
  --allow-downgrade  let --upgrade install an older or unordered build
  --re-enroll        with --join: enroll again under a new identity
  --provision-allow LIST
                     with --join: accept the dashboard's runner orders for
                     these repos (owner/repo) or whole owners, comma-separated.
                     Written root-owned; allowing an owner trusts every repo
                     admin in it. New entries use the current default role (ci).
                     To allow size roles, use agent provision allow with
                     --labels size-s,size-m on the machine.
  --name NAME        display name for this machine on the dashboard
  --user NAME        as root, with --join: run the agent as this existing
                     account instead of the 'agentsmith' account the
                     installer creates (it must have no sudo, no admin group
                     and no SSH login keys); with --server: run the dashboard
                     as this existing account instead of 'agentsmith-server'
  --non-interactive  never prompt: no token prompt, sudo -n only

Exit status: 0 done, 1 failed, 2 bad arguments, or the exit code of
`agentsmith join` (3, 4, 5) when enrolling failed, or of `agentsmith upgrade`
(3, 4) when upgrading failed.

Environment: AGENTSMITH_BASE_URL, AGENTSMITH_VERSION, AGENTSMITH_INSTALL_DIR,
AGENTSMITH_HOME, AGENTSMITH_JOIN_TOKEN, AGENTSMITH_NONINTERACTIVE,
AGENTSMITH_ACCOUNT_HOME, AGENTSMITH_SERVER_ACCOUNT_HOME. See the
comments at the top of this script.
EOF
}

tmp_dir=""
root_copy=""
tty_state=""
wget_proxy_off=""
non_interactive=0
cleanup() {
	remind_password
	if [ -n "$tty_state" ]; then
		stty "$tty_state" </dev/tty 2>/dev/null || true
		tty_state=""
		printf '\n' >/dev/tty 2>/dev/null || true
	fi
	if [ -n "$tmp_dir" ]; then
		rm -rf "$tmp_dir"
	fi
	if [ -n "$root_copy" ]; then
		if [ "$(id -u)" = 0 ]; then
			rm -f "${root_copy:?}"
		else
			sudo -n rm -f "${root_copy:?}" 2>/dev/null || true
		fi
		root_copy=""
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
	*) die "unsupported operating system: $uname_s. AgentSmith runs on macOS and Linux. Nothing was downloaded" ;;
	esac
	case "$uname_m" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "unsupported CPU architecture: $uname_m. AgentSmith runs on x86_64 (amd64) and arm64. Nothing was downloaded" ;;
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
# overlay network), and for a base URL the dashboard preset only when it can
# refuse every redirect (GNU wget; BusyBox wget always follows them).
check_downloader() {
	if have curl; then
		return 0
	fi
	case "$base_url" in
	https://*) die "need curl to download over HTTPS (wget cannot refuse a redirect to plain http). Install curl (for example: sudo apt-get install curl), then run this again. Nothing was downloaded" ;;
	esac
	have wget || die "need curl or wget. Install curl (for example: sudo apt-get install curl), then run this again. Nothing was downloaded"
	# GNU wget turns a configured proxy off with --no-proxy; BusyBox wget
	# rejects that option and uses -Y off instead.
	if wget --help 2>&1 | grep -q -- --no-proxy; then
		wget_proxy_off=gnu
	else
		wget_proxy_off=busybox
		if [ "$pinned" = 1 ]; then
			die "need curl or GNU wget: BusyBox wget cannot refuse a redirect away from $base_url"
		fi
	fi
}

# unreachable RC: after a failed curl. A host that cannot be resolved or
# reached (curl 6, 7 or 28: the connect timeout) stops with one line naming
# the dashboard; any other failure returns 1 to the caller.
unreachable() {
	case "$1" in
	6 | 7 | 28)
		if [ "$pinned" = 1 ]; then
			die "Can't reach the dashboard at ${base_url%/dl}. Is this machine on the same network (Tailscale)?"
		fi
		die "Can't reach $base_url. Check this machine's network and DNS."
		;;
	esac
	return 1
}

# A plain http base URL is a dashboard on a private overlay network: fetch it
# directly, never through a configured proxy, since the binary and its
# checksum come over the same path. A base URL the dashboard preset ($pinned)
# keeps every download on that origin: no redirect is followed, and a 3xx is
# an error, never a body. The GitHub release keeps HTTPS-only redirects.
download() { # url file
	if have curl; then
		if [ "$pinned" = 1 ]; then
			# curl exits 0 for a 3xx it does not follow (a 302 without a
			# Location header), so the final status must be 200 as well.
			case "$1" in
			https://*) status=$(curl -fsS --connect-timeout 10 --retry 2 --proto '=https' -L --max-redirs 0 -w '%{http_code}' -o "$2" "$1") || unreachable $? ;;
			*) status=$(curl -fsS --connect-timeout 10 --retry 2 --noproxy '*' -L --max-redirs 0 -w '%{http_code}' -o "$2" "$1") || unreachable $? ;;
			esac
			if [ "$status" != 200 ]; then
				rm -f "${2:?}"
				return 1
			fi
			return 0
		fi
		case "$1" in
		https://*) curl -fsSL --connect-timeout 10 --retry 2 --proto '=https' --proto-redir '=https' -o "$2" "$1" || unreachable $? ;;
		*) curl -fsSL --connect-timeout 10 --retry 2 --noproxy '*' -o "$2" "$1" || unreachable $? ;;
		esac
	elif [ "$wget_proxy_off" = gnu ]; then
		# With --max-redirect=0 GNU wget fails on every 3xx, one without a
		# Location header included ("Redirection without location").
		if [ "$pinned" = 1 ]; then
			wget -q --no-proxy --max-redirect=0 -O "$2" "$1"
		else
			wget -q --no-proxy -O "$2" "$1"
		fi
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
	explicit_dir=0
	if [ -n "${AGENTSMITH_INSTALL_DIR:-}" ]; then
		install_dir=$AGENTSMITH_INSTALL_DIR
		explicit_dir=1
		# A root-owned directory chosen explicitly needs root to write.
		if [ "$(id -u)" != 0 ] && [ -d "$install_dir" ] && root_owned "$install_dir" && have sudo; then
			use_sudo=1
		fi
	elif [ "$mode" = upgrade ] && [ -e /usr/local/bin/agentsmith ]; then
		install_dir=/usr/local/bin
	elif [ "$mode" = upgrade ] && [ -e "${HOME:?HOME is not set}/.local/bin/agentsmith" ]; then
		install_dir=$HOME/.local/bin
	elif [ "$(id -u)" = 0 ] || [ -w /usr/local/bin ] ||
		{ [ ! -e /usr/local/bin ] && [ -w /usr/local ]; }; then
		install_dir=/usr/local/bin
	elif have sudo; then
		install_dir=/usr/local/bin
		use_sudo=1
	else
		install_dir=${HOME:?HOME is not set}/.local/bin
	fi
	if [ "$mode" = upgrade ] && [ "$(id -u)" != 0 ] && [ "$use_sudo" = 0 ] &&
		[ -d "$install_dir" ] && [ ! -w "$install_dir" ] && have sudo; then
		use_sudo=1
	fi
}

# The checks root makes before it copies, hashes or runs anything. They are
# one constant script: install.sh passes it to `sh -c` as a single argument
# and every value as a positional argument, so nothing is interpolated into
# code that root runs. `ls -n` shows numeric owners; field 1 (2 with -i) is
# the mode string, then the link count and the uid.
#
#   root_script MODE DIR STAGE WANT [ARGS...]
#   MODE check:   DIR and its ancestry only
#   MODE install: verify DIR/STAGE, check DIR/agentsmith and
#                 DIR/agentsmith.prev, then rename STAGE to DIR/agentsmith
#   MODE run:     verify DIR/STAGE, run it with ARGS, then remove it
#   MODE exec:    verify DIR/STAGE (the installed binary), then run it
# shellcheck disable=SC2016 # expanded by the root shell, not here
root_script='
set -u
mode=$1 dir=$2 stage=$3 want=$4
shift 4
fail() {
	printf "agentsmith: error: %s\n" "$*" >&2
	if [ "$mode" = run ] || [ "$mode" = install ]; then rm -f "${dir:?}/${stage:?}"; fi
	exit 1
}
safe_dir() {
	ls -ldn "$1" 2>/dev/null | awk "{ exit !(substr(\$1, 1, 1) == \"d\" && \$3 == 0 && substr(\$1, 6, 1) != \"w\" && substr(\$1, 9, 1) != \"w\" && substr(\$1, 11, 1) != \"+\") }"
}
case "$dir" in /*) ;; *) fail "install directory is not absolute" ;; esac
safe_dir / || fail "/ is not owned by root or is writable by group or others"
p="" rest=${dir#/}
while [ -n "$rest" ]; do
	c=${rest%%/*}
	case "$rest" in */*) rest=${rest#*/} ;; *) rest="" ;; esac
	[ -n "$c" ] || continue
	p=$p/$c
	[ -L "$p" ] && fail "$p is a symbolic link; use the physical install directory"
	safe_dir "$p" || fail "$p must be a directory owned by root and not writable by group or others"
done
[ "$mode" = check ] && exit 0
trusted_file() {
	ls -ldn "$1" 2>/dev/null | awk "{ exit !(substr(\$1, 1, 1) == \"-\" && \$3 == 0 && substr(\$1, 6, 1) != \"w\" && substr(\$1, 9, 1) != \"w\" && substr(\$1, 11, 1) != \"+\") }"
}
identity() {
	ls -ldni "$1" 2>/dev/null | awk "substr(\$2, 1, 1) == \"-\" && \$4 == 0 { print \$1 \":\" \$3 }"
}
f=$dir/$stage
[ -L "$f" ] && fail "$f is a symbolic link"
trusted_file "$f" || fail "$f must be a regular file owned by root and not writable by group or others"
id1=$(identity "$f")
[ -n "$id1" ] || fail "cannot read $f"
if [ "$mode" != exec ]; then
	case "$id1" in *:1) ;; *) fail "$f has more than one link" ;; esac
fi
if command -v sha256sum >/dev/null 2>&1; then
	got=$(sha256sum "$f" | awk "{ print \$1 }")
else
	got=$(shasum -a 256 "$f" | awk "{ print \$1 }")
fi
got=$(printf "%s" "$got" | tr "A-F" "a-f")
[ "$got" = "$want" ] || fail "the protected copy $f does not have the verified SHA-256; nothing was run"
[ "$(identity "$f")" = "$id1" ] || fail "$f changed while it was checked"
case "$mode" in
install)
	for old in "$dir/agentsmith" "$dir/agentsmith.prev"; do
		if [ -e "$old" ] || [ -L "$old" ]; then
			{ [ ! -L "$old" ] && trusted_file "$old"; } ||
				fail "$old is not a root-owned file closed to group and others, so another account could have changed it; remove it or fix its owner and mode, then retry"
		fi
	done
	mv -f "$f" "$dir/agentsmith" || fail "cannot install $dir/agentsmith"
	;;
run)
	rc=0
	"$f" "$@" || rc=$?
	rm -f "${f:?}" 2>/dev/null
	exit "$rc"
	;;
exec)
	exec "$f" "$@"
	;;
esac
'

# as_root CMD...: runs CMD as root, through run_sudo unless this shell is
# root (sudo -n in non-interactive mode).
as_root() {
	if [ "$(id -u)" = 0 ]; then
		"$@"
	else
		run_sudo "$@"
	fi
}

# The note before a sudo step.
sudo_note() { # what
	if [ "$pretty" = 1 ]; then
		say "$1 with sudo"
	elif [ "$non_interactive" = 1 ]; then
		say "$1 with sudo -n"
	else
		say "$1 with sudo (it may ask for your password)"
	fi
}

# True when PATH (following symlinks) is owned by root and not writable by its
# group or others, so no unprivileged account can replace what root will run.
root_owned() { # path
	# shellcheck disable=SC2012 # only the mode and owner fields are read
	ls -ldLn "$1" 2>/dev/null |
		awk '{ exit !($3 == 0 && substr($1, 6, 1) != "w" && substr($1, 9, 1) != "w") }'
}

# True when FILE exists and its group or others may write it, so another
# account could have changed its bytes.
foreign_writable() { # file
	[ -e "$1" ] || return 1
	# shellcheck disable=SC2012 # only the mode field is read
	ls -ldLn "$1" 2>/dev/null | awk '{ exit !(substr($1, 6, 1) == "w" || substr($1, 9, 1) == "w") }'
}

random_suffix() {
	od -An -N8 -tx1 /dev/urandom 2>/dev/null | tr -d ' \n'
}

# Copies the verified file into the root-owned install directory under a
# fresh name, as root, after root checked the directory ancestry. From here no
# other account can change it.
protected_copy() { # src; sets $stage
	install_dir=$(CDPATH='' cd -P -- "$install_dir" && pwd -P) || die "cannot resolve $install_dir"
	as_root /bin/sh -c "$root_script" sh check "$install_dir" - "$want" ||
		die "refusing to use $install_dir as root: every directory from / down must be owned by root and closed to group and others"
	stage=.agentsmith-install-$(random_suffix)
	[ "$stage" != .agentsmith-install- ] || die "cannot make a temporary name"
	# Until a root step consumes it, the exit trap removes the copy.
	root_copy=$install_dir/$stage
	as_root install -m 0755 -o 0 -g 0 "$1" "$install_dir/$stage" ||
		die "cannot copy the binary into $install_dir"
}

# Creates the install directory as root when it is missing, inside a parent
# root has checked.
make_root_dir() {
	[ -d "$install_dir" ] && return 0
	parent=$install_dir
	while [ ! -d "$parent" ]; do parent=$(dirname -- "$parent"); done
	parent=$(CDPATH='' cd -P -- "$parent" && pwd -P)
	as_root /bin/sh -c "$root_script" sh check "$parent" - "$want" ||
		die "refusing to create $install_dir as root: $parent and its parents must be owned by root and closed to group and others"
	as_root mkdir -p -m 0755 "$install_dir" || die "cannot create $install_dir"
}

install_binary() { # src
	if [ "$use_sudo" = 1 ] || [ "$(id -u)" = 0 ]; then
		if [ "$use_sudo" = 1 ]; then
			sudo_note "installing to $install_dir"
		fi
		if (make_root_dir && protected_copy "$1" &&
			as_root /bin/sh -c "$root_script" sh install "$install_dir" "$stage" "$want"); then
			return 0
		fi
		if [ "$use_sudo" != 1 ] || [ "$explicit_dir" = 1 ]; then
			die "cannot install into $install_dir"
		fi
		install_dir=${HOME:?HOME is not set}/.local/bin
		use_sudo=0
		say "sudo failed; installing to $install_dir instead"
	fi
	mkdir -p "$install_dir" || die "cannot create $install_dir"
	for old in "$install_dir/agentsmith" "$install_dir/agentsmith.prev"; do
		if foreign_writable "$old"; then
			die "$old is writable by group or others, so another account could have changed it; remove it or chmod go-w it, then retry"
		fi
	done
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

# True when sudo itself declined to run a command (password needed, terminal
# needed, or not permitted), judging by its messages under LC_ALL=C.
sudo_declined() { # stderr-file
	grep -E -q '^sudo: |is not allowed to execute|not in the sudoers|may not run sudo' "$1"
}

# file_stamp FILE: inode, mode, size and time of a regular file, from its
# metadata only: never opened, so a FIFO or link swapped in by the account
# that owns the directory cannot block or redirect root. Prints nothing
# when it is not a regular file.
file_stamp() {
	# shellcheck disable=SC2012 # one known path, metadata only
	LC_ALL=C ls -ldni -- "$1" 2>/dev/null | awk 'substr($2, 1, 1) == "-" { print $1, $2, $6, $7, $8, $9 }'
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

# True for a loopback http URL, which the agent accepts without --allow-http.
loopback_url() { # url
	case "$1" in
	http://127.* | http://localhost | http://localhost[:/]* | http://\[::1\] | http://\[::1\][:/]*) return 0 ;;
	esac
	return 1
}

# Asks the verified download whether this machine is enrolled with
# $server_url. It prints one word and changes nothing anywhere. As root it
# never runs the file in the temporary directory: the probe is the protected
# copy in the root-owned install directory, run by the root script after it
# re-checked the ancestry, the copy's identity and its SHA-256, and removed
# right after.
# --- The agent's account (root installs) ---------------------------------------
#
# Run as root, --join does not leave a root agent (which only observes
# runners): it creates the system account 'agentsmith' when it is missing,
# with no login shell, no password, no sudo and no admin group, and its home
# in AGENTSMITH_ACCOUNT_HOME (default /var/lib/agentsmith-agent: not
# /var/lib/agentsmith, which is a root server's private data directory). The
# agent enrolls as that account, so its agent home ($home/.agentsmith) is its
# own, and the system service runs as it. --user NAME picks another existing
# account. An account with sudo, in an admin group or with SSH login keys is
# refused: the agent would hand runner jobs a way to root or a login.
service_account=agentsmith
account_home_default=/var/lib/agentsmith-agent
# The installer marks an account it created with this root-owned 0600 file
# in the account's home. An 'agentsmith' account without it was made by
# someone else (often the dashboard's own service account) and is never
# taken over silently.
account_marker=.agentsmith-installer-account
svc_created=0

account_exists() { # name
	id -u "$1" >/dev/null 2>&1
}

account_home() { # name; prints the account's home directory
	if have getent; then
		getent passwd "$1" | awk -F: 'NR == 1 { print $6 }'
	elif have dscl; then
		dscl . -read "/Users/$1" NFSHomeDirectory 2>/dev/null | awk 'NR == 1 { print $2 }'
	fi
}

nologin_shell() {
	for sh_path in /usr/sbin/nologin /sbin/nologin /usr/bin/false /bin/false; do
		if [ -x "$sh_path" ]; then
			printf '%s\n' "$sh_path"
			return 0
		fi
	done
	printf '/bin/false\n'
}

# free_id DIR KEY: the first ID from 400 to 499 that no macOS record uses.
free_id() {
	used=$(dscl . -list "$1" "$2" 2>/dev/null | awk '{ print $2 }')
	i=400
	while [ "$i" -lt 500 ]; do
		if ! printf '%s\n' "$used" | grep -qx "$i"; then
			printf '%s\n' "$i"
			return 0
		fi
		i=$((i + 1))
	done
	return 1
}

# test_sbin: the installer tests' stand-in for /usr/sbin and /sbin
# (AGENTSMITH_INSTALLER_TEST_SBIN), honoured only when nothing this run
# starts can be root: the process is not root (asked of /usr/bin/id, not
# the PATH's id, which the tests' fake root replaces) and the sudo it would
# use is not setuid. Anywhere root runs the result, it is ignored.
test_sbin() {
	t_dir=${AGENTSMITH_INSTALLER_TEST_SBIN:-}
	[ -n "$t_dir" ] || return 1
	t_uid=$(/usr/bin/id -u 2>/dev/null) || return 1
	[ -n "$t_uid" ] && [ "$t_uid" != 0 ] || return 1
	t_sudo=$(command -v sudo 2>/dev/null) || t_sudo=""
	if [ -n "$t_sudo" ] && [ -u "$t_sudo" ]; then
		return 1
	fi
	printf '%s\n' "$t_dir"
}

# sbin_tool NAME: the account tool root runs, from /usr/sbin or /sbin only,
# never through PATH (an ordinary user's PATH on Debian has neither, and
# what root runs must not be chosen by the caller's environment).
sbin_tool() {
	if t_dir=$(test_sbin); then
		set -- "$1" "$t_dir"
	else
		set -- "$1" /usr/sbin /sbin
	fi
	t_name=$1
	shift
	for t_dir; do
		if [ -f "$t_dir/$t_name" ] && [ -x "$t_dir/$t_name" ]; then
			printf '%s\n' "$t_dir/$t_name"
			return 0
		fi
	done
	return 1
}

create_account() { # name home [comment]; root steps go through as_root
	shell=$(nologin_shell)
	comment=${3:-Agent Smith agent}
	say "creating the system account '$1' (home $2; no login, no password, no sudo)"
	if useradd_bin=$(sbin_tool useradd); then
		as_root "$useradd_bin" --system --user-group --home-dir "$2" --no-create-home --shell "$shell" --comment "$comment" "$1" </dev/null ||
			die "could not create the account '$1'; create it yourself and rerun with --user NAME"
	elif adduser_bin=$(sbin_tool adduser) && addgroup_bin=$(sbin_tool addgroup); then
		# BusyBox (Alpine)
		{ as_root "$addgroup_bin" -S "$1" && as_root "$adduser_bin" -S -D -H -h "$2" -s "$shell" -G "$1" -g "$comment" "$1"; } </dev/null ||
			die "could not create the account '$1'; create it yourself and rerun with --user NAME"
	elif have dscl; then
		# macOS: a hidden account with an ID below 500, like other service accounts.
		# An existing group of that name keeps its members and ID: refuse it.
		if dscl . -read "/Groups/$1" >/dev/null 2>&1; then
			die "a group '$1' already exists; remove it or rerun with --user NAME to choose an existing account"
		fi
		if ! uid=$(free_id /Users UniqueID) || ! gid=$(free_id /Groups PrimaryGroupID); then
			die "no free ID from 400 to 499 for the account '$1'; create it yourself and rerun with --user NAME"
		fi
		{
			as_root dscl . -create "/Groups/$1" &&
				as_root dscl . -create "/Groups/$1" PrimaryGroupID "$gid" &&
				as_root dscl . -create "/Groups/$1" Password '*' &&
				as_root dscl . -create "/Users/$1" &&
				as_root dscl . -create "/Users/$1" UniqueID "$uid" &&
				as_root dscl . -create "/Users/$1" PrimaryGroupID "$gid" &&
				as_root dscl . -create "/Users/$1" UserShell /usr/bin/false &&
				as_root dscl . -create "/Users/$1" NFSHomeDirectory "$2" &&
				as_root dscl . -create "/Users/$1" RealName "$comment" &&
				as_root dscl . -create "/Users/$1" IsHidden 1 &&
				as_root dscl . -create "/Users/$1" Password '*'
		} </dev/null || die "could not create the account '$1'; create it yourself and rerun with --user NAME"
	else
		die "cannot create the account '$1' (no useradd, adduser or dscl); create it yourself and rerun with --user NAME"
	fi
	# The home: new, the account's, closed to group and others; every
	# directory above it stays root's, which the agent's path trust check
	# requires. chown -h never follows a link. The marker says this
	# installer made the account.
	# The marker is written while the directory is still root's, so the
	# account can never have put a link or file in its place.
	# shellcheck disable=SC2016 # expanded by the root shell
	if ! { as_root mkdir "$2" && as_root /bin/sh -c 'umask 077 && : >"$1" && chmod 0600 "$1"' sh "$2/$account_marker"; }; then
		die "could not prepare and mark $2 for the account '$1'"
	fi
	if ! { as_root chown -h "$1:$(id -gn "$1")" "$2" && as_root chmod 0750 "$2"; }; then
		die "could not prepare $2 for the account '$1'"
	fi
	svc_created=1
}

# check_account_home PATH [VAR [DEFAULT]]: the new account's home (VAR,
# default AGENTSMITH_ACCOUNT_HOME) must be a new, absolute
# directory below an existing one, never / or a system directory.
check_account_home() {
	var=${2:-AGENTSMITH_ACCOUNT_HOME}
	dflt=${3:-$account_home_default}
	case "$1" in
	/*) ;;
	*) die_usage "$var must be an absolute path" ;;
	esac
	case "${1%/}" in
	'' | /bin | /boot | /dev | /etc | /home | /lib | /lib32 | /lib64 | /libx32 | /media | /mnt | /opt | /proc | /root | /run | /sbin | /srv | /sys | /tmp | /usr | /usr/* | /var | /var/lib | /var/tmp | /var/log | /var/run | /Users | /Applications | /Library | /System | /private | /private/* | /Volumes | /cores)
		die_usage "$var=$1 is a system directory; choose a new one such as $dflt"
		;;
	esac
	case "$1" in
	*/../* | */.. | */./* | */.) die_usage "$var must not contain . or .. components" ;;
	esac
	if [ -e "$1" ] || [ -L "$1" ]; then
		die "$var=$1 already exists; the installer only gives a new account a new home, so choose a path that does not exist"
	fi
	[ -d "$(dirname -- "$1")" ] || die "the parent of $var=$1 does not exist"
}

# created_by_installer NAME HOME: the root-owned 0600 marker is there.
created_by_installer() {
	m=$2/$account_marker
	# A regular file (not a link), root's, 0600. As root through as_root, as
	# the account's home is closed to others.
	# shellcheck disable=SC2012 # one known path, metadata only
	line=$(as_root env LC_ALL=C ls -ldn -- "$m" 2>/dev/null) && [ -n "$line" ] || return 1
	printf '%s\n' "$line" | awk 'NR == 1 { exit !(substr($1, 1, 10) == "-rw-------" && $3 == 0) }'
}

# runs_dashboard NAME HOME: the account holds a dashboard's data directory or
# runs the dashboard service. Never an agent account, even with --user.
runs_dashboard() {
	for f in "$2/.agentsmith/server/server.json" "$2/.agentsmith/server/agentsmith.db"; do
		if [ -e "$f" ] || [ -L "$f" ]; then
			return 0
		fi
	done
	if [ -f /etc/systemd/system/agentsmith-server.service ] &&
		grep -qx "User=$1" /etc/systemd/system/agentsmith-server.service 2>/dev/null; then
		return 0
	fi
	if [ -f /Library/LaunchDaemons/dev.agentsmith.server.plist ] &&
		tr -d ' \t\n' </Library/LaunchDaemons/dev.agentsmith.server.plist 2>/dev/null | grep -q "<key>UserName</key><string>$1</string>"; then
		return 0
	fi
	return 1
}

# only_pause SUDO_LIST: all that it allows is the one command of the local
# pause, by its checksum and without arguments, as `agentsmith pause install`
# writes it (SPEC.md §3.10). Older versions of sudo print the quotes as \".
only_pause() {
	printf '%s\n' "$1" | awk '
		/may run the following/ { list = 1; next }
		list && NF {
			rules++
			gsub(/\\/, "")
			if ($0 ~ /^ *\(root\) NOPASSWD: sha256:[0-9a-f]+ \/usr\/local\/libexec\/agentsmith-pause ""$/) ours++
		}
		END { exit !(rules == 1 && ours == 1) }'
}

# check_account NAME: stops with one line when the agent must not run as it.
check_account() {
	# Every lookup fails closed: an answer we cannot read refuses the account.
	groups=$(id -Gn "$1" 2>/dev/null) || die "could not read the groups of '$1'; nothing was installed"
	[ -n "$groups" ] || die "could not read the groups of '$1'; nothing was installed"
	for g in $groups; do
		case "$g" in
		sudo | wheel | admin | root | docker | lxd | incus | incus-admin | libvirt | libvirtd | disk)
			die "the account '$1' is in the '$g' group, which can become root; use an account without admin rights, or leave out --user to use 'agentsmith'"
			;;
		esac
	done
	if have sudo; then
		sudo_out=$(LC_ALL=C sudo -n -l -U "$1" 2>&1 </dev/null) || true
		case "$sudo_out" in
		*"may run the following"*)
			only_pause "$sudo_out" ||
				die "the account '$1' can run commands with sudo; use an account without sudo rights, or leave out --user to use 'agentsmith'"
			;;
		*"not allowed to run sudo"*) ;;
		*) die "could not check the sudo rights of '$1'; nothing was installed" ;;
		esac
	fi
	# A rootful Docker socket the account can open is root, whatever the
	# group is called.
	for sock in /var/run/docker.sock /run/docker.sock; do
		if [ -S "$sock" ]; then
			# shellcheck disable=SC2012 # one known path, metadata only
			sock_ids=$(LC_ALL=C ls -ldnL -- "$sock" 2>/dev/null | awk '{ print $3, $4 }') ||
				die "could not read the owner of $sock; nothing was installed"
			[ -n "$sock_ids" ] || die "could not read the owner of $sock; nothing was installed"
			acct_ids=" $(id -u "$1") $(id -G "$1" 2>/dev/null) " ||
				die "could not read the groups of '$1'; nothing was installed"
			case "$acct_ids" in
			*" ${sock_ids%% *} "* | *" ${sock_ids##* } "*)
				die "the account '$1' can use the Docker socket $sock, which is root; use an account without Docker access, or leave out --user to use 'agentsmith'"
				;;
			esac
		fi
	done
	# doas (Alpine, BSD-style): a rule naming the account or one of its groups.
	if [ -e /etc/doas.conf ] || [ -e /etc/doas.d ]; then
		doas_rules=$(cat /etc/doas.conf /etc/doas.d/*.conf 2>/dev/null) || [ -n "${doas_rules:-}" ] ||
			die "could not read the doas rules for '$1'; nothing was installed"
		# shellcheck disable=SC2086 # $groups is a word list
		for who in "$1" $(printf ':%s ' $groups); do
			if printf '%s\n' "$doas_rules" | grep -v '^[[:space:]]*#' | grep -Eq -- "[[:space:]]$who([[:space:]]|\$)"; then
				die "the account '$1' can run commands with doas; use an account without doas rights, or leave out --user to use 'agentsmith'"
			fi
		done
	fi
	h=$(account_home "$1")
	for k in .ssh/authorized_keys .ssh/authorized_keys2; do
		if [ -n "$h" ] && [ -s "$h/$k" ]; then
			die "the account '$1' has SSH login keys ($h/$k); use an account nobody logs in to, or leave out --user to use 'agentsmith'"
		fi
	done
}

# resolve_service_account: sets $svc_user, $svc_home and, unless
# AGENTSMITH_HOME is set, $agent_home. Root installs only.
resolve_service_account() {
	if [ -z "$svc_user" ] && [ -z "${AGENTSMITH_HOME:-}" ] && [ -f "${HOME:-/nonexistent}/.agentsmith/agent.json" ]; then
		# Enrolled as root by an earlier installer: keep that enrollment.
		svc_user=root
		svc_home=$HOME
		warn "this machine was enrolled as root by an earlier installer, so its agent only observes runners; to move it to 'agentsmith' keeping its state, see \"Move a root agent\" in docs/agents.md"
		return 0
	fi
	if [ "$svc_user" = root ]; then
		svc_home=$HOME
		warn "--user root: the agent runs as root, which only observes runners and never creates managed ones"
		return 0
	fi
	# A repeat join: the installed agent service already names its account
	# (an earlier --user, or 'agentsmith'); check enrollment as that one.
	if [ -z "$svc_user" ]; then
		u=$(installed_agent_account)
		case "$u" in
		'' | root) ;;
		*[!A-Za-z0-9._-]* | -*) die "the installed agent service names an unexpected account; nothing was changed" ;;
		*) if account_exists "$u"; then svc_user=$u; fi ;;
		esac
	fi
	if [ -z "$svc_user" ]; then
		svc_user=$service_account
		if ! account_exists "$svc_user"; then
			check_account_home "${AGENTSMITH_ACCOUNT_HOME:-$account_home_default}"
			create_account "$svc_user" "${AGENTSMITH_ACCOUNT_HOME:-$account_home_default}"
		else
			h=$(account_home "$svc_user")
			if [ -z "$h" ] || ! created_by_installer "$svc_user" "$h"; then
				die "an '$svc_user' account already exists; rerun with --user NAME to choose a dedicated account"
			fi
			svc_created=1
		fi
	elif ! account_exists "$svc_user"; then
		die_usage "--user $svc_user: no such account"
	fi
	[ "$(id -u "$svc_user")" != 0 ] || die "the account '$svc_user' has user ID 0; use an account without root rights"
	svc_home=$(account_home "$svc_user")
	[ -n "$svc_home" ] || die "cannot find the home directory of '$svc_user'"
	if runs_dashboard "$svc_user" "$svc_home"; then
		die "the account '$svc_user' runs an AgentSmith dashboard (its data or service); CI jobs must never run as it, so choose another account with --user NAME"
	fi
	check_account "$svc_user"
	if [ -z "${AGENTSMITH_HOME:-}" ]; then
		agent_home=$svc_home/.agentsmith
	fi
}

# detach CMD...: runs CMD in a new session, so it has no controlling
# terminal. A step root runs as another account must not keep root's
# terminal: a job on that account could ptrace the step (same UID) and push
# keystrokes into root's terminal with TIOCSTI, which root would run.
# Linux: util-linux or BusyBox setsid (-w waits for the command and returns
# its status). macOS has no setsid command; /usr/bin/perl ships with it, and
# perl forks, calls setsid() in the child and execs CMD there while the
# parent waits and passes the status on. Without either it refuses.
detach() {
	if have setsid; then
		if setsid -w true </dev/null >/dev/null 2>&1; then
			setsid -w "$@"
		else
			# BusyBox setsid has no -w. Inside $( ) this shell is not a
			# process group leader, so setsid does not fork and the status
			# is the command's.
			setsid "$@"
		fi
	elif have perl; then
		# shellcheck disable=SC2016 # perl code, not shell
		perl -MPOSIX -e '
			defined(my $pid = fork) or die "agentsmith: fork: $!\n";
			if ($pid) { waitpid($pid, 0); exit(($? & 127) ? 128 + ($? & 127) : $? >> 8); }
			POSIX::setsid() != -1 or die "agentsmith: setsid: $!\n";
			exec { $ARGV[0] } @ARGV or die "agentsmith: cannot run $ARGV[0]: $!\n";' "$@"
	else
		die "cannot run a step as another account without this terminal: no setsid or perl on this machine; install util-linux (setsid) and run this again"
	fi
}

# as_account_run NAME CMD...: CMD as that account, in a new session, with
# nothing of root's beyond what it is given: a fresh environment (env -i:
# PATH, HOME, USER, LOGNAME, LANG and the agent home) and no descriptors
# above 2. A job on the account can read the step's /proc/<pid>/environ.
as_account_run() {
	u=$1
	shift
	set -- env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME="$svc_home" USER="$u" LOGNAME="$u" LANG=C \
		AGENTSMITH_HOME="$agent_home" "$@"
	if have runuser; then
		detach runuser -u "$u" -- "$@" 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&-
	elif have sudo; then
		detach sudo -n -u "$u" -- "$@" 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&-
	else
		# shellcheck disable=SC2016 # expanded by the account's shell
		detach su -s /bin/sh "$u" -c 'exec "$0" "$@"' "$@" 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&-
	fi
}

# installed_agent_account: the account the installed system agent service
# runs as (systemd User=, launchd UserName), or nothing.
# AGENTSMITH_INSTALLER_TEST_ROOT (installer tests only) prefixes the unit paths.
installed_agent_account() {
	unit=${AGENTSMITH_INSTALLER_TEST_ROOT:-}/etc/systemd/system/agentsmith-agent.service
	plist=${AGENTSMITH_INSTALLER_TEST_ROOT:-}/Library/LaunchDaemons/dev.agentsmith.agent.plist
	if [ -f "$unit" ]; then
		sed -n 's/^User=//p' "$unit" 2>/dev/null | head -n 1
	elif [ -f "$plist" ]; then
		tr -d ' \t\n' <"$plist" 2>/dev/null |
			sed -n 's/.*<key>UserName<\/key><string>\([^<]*\)<\/string>.*/\1/p'
	fi
}

# upgrade_account: for --upgrade as root, the agent's account: the installed
# service's, else an 'agentsmith' account this installer made. Its probe
# then runs as that account, like a --join's.
upgrade_account() {
	u=$(installed_agent_account)
	if [ -z "$u" ] && account_exists "$service_account"; then
		h=$(account_home "$service_account")
		if [ -n "$h" ] && created_by_installer "$service_account" "$h"; then
			u=$service_account
		fi
	fi
	case "$u" in
	'' | root) return 0 ;;
	*[!A-Za-z0-9._-]* | -*) die "the installed agent service names an unexpected account; nothing was changed" ;;
	esac
	account_exists "$u" || return 0
	svc_user=$u
	svc_home=$(account_home "$u")
	[ -n "$svc_home" ] || die "cannot find the home directory of '$u'"
	if [ -z "${AGENTSMITH_HOME:-}" ]; then
		agent_home=$svc_home/.agentsmith
	fi
}

# as_account NAME CMD...: runs CMD as that account with no controlling
# terminal. stdin is the caller's (a pipe, or /dev/null); stdout and stderr go
# into a pipe that root reads and relays line by line once CMD is done, so
# the account never holds a descriptor of root's terminal. Returns CMD's
# status. Root only.
as_account() {
	acct_out=$(as_account_run "$@" 2>&1; printf '\nagentsmith-rc:%s' "$?")
	case "$acct_out" in
	*agentsmith-rc:*)
		acct_rc=${acct_out##*agentsmith-rc:}
		acct_out=${acct_out%agentsmith-rc:*}
		;;
	*) acct_rc=1 ;;
	esac
	case "$acct_rc" in
	'' | *[!0-9]*) acct_rc=1 ;;
	esac
	acct_out=${acct_out%"
"}
	if [ -n "$acct_out" ]; then
		printf '%s\n' "$acct_out" | while IFS= read -r acct_line || [ -n "$acct_line" ]; do
			printf '%s\n' "$acct_line"
		done
	fi
	return "$acct_rc"
}

check_enrollment() { # bin
	probe=$1
	set -- join --check "$server_url"
	if [ "$allow_http" = 1 ]; then
		set -- "$@" --allow-http
	fi
	if [ "$(id -u)" = 0 ] && [ -n "${svc_user:-}" ] && [ "$svc_user" != root ]; then
		# The agent's files belong to its account, and the agent refuses them
		# to root: ask as that account, through the same no-terminal step.
		# Root checked the protected copy first; the account cannot change
		# it (root's directory) and root removes it afterwards.
		choose_install_dir
		make_root_dir
		protected_copy "$probe"
		probe_rc=0
		probe_out=$(as_account "$svc_user" /bin/sh -c "$root_script" sh run "$install_dir" "$stage" "$want" "$@" </dev/null) || probe_rc=$?
		rm -f "${install_dir:?}/${stage:?}"
		root_copy=""
		enrollment=${probe_out##*"
"}
		probe_rest=${probe_out%"$enrollment"}
		if [ -n "$probe_rest" ]; then
			printf '%s' "$probe_rest" >&2
		fi
		[ "$probe_rc" = 0 ] ||
			die "could not tell whether this machine is enrolled with $server_url (see the error above); nothing was changed"
	elif [ "$(id -u)" = 0 ]; then
		choose_install_dir
		make_root_dir
		protected_copy "$probe"
		enrollment=$(AGENTSMITH_HOME=$agent_home /bin/sh -c "$root_script" sh run "$install_dir" "$stage" "$want" "$@" </dev/null) ||
			die "could not tell whether this machine is enrolled with $server_url (see the error above); nothing was changed"
		root_copy=""
	else
		enrollment=$(AGENTSMITH_HOME=$agent_home "$probe" "$@" </dev/null) ||
			die "could not tell whether this machine is enrolled with $server_url (see the error above); nothing was changed"
	fi
	case "$enrollment" in
	none | other | enrolled | revoked | unverified) ;;
	*) die "unexpected enrollment check result; nothing was changed" ;;
	esac
}

join_machine() { # bin; sets $runner_failed
	bin=$1
	runner_failed=0
	set -- join "$server_url" -
	if [ "$allow_http" = 1 ]; then
		set -- "$@" --allow-http
	fi
	if [ -n "$join_name" ]; then
		set -- "$@" --name "$join_name"
	fi
	if [ "$re_enroll" = 1 ]; then
		set -- "$@" --re-enroll
	fi
	agent_json=$agent_home/agent.json
	before=$(file_stamp "$agent_json")
	say "enrolling with $server_url"
	# The token goes to agentsmith on stdin ("-"): never in argv, never in an
	# environment, never printed. printf is a shell builtin, so the token does
	# not appear in the process list either.
	set +e
	if [ "$(id -u)" = 0 ] && [ "$svc_user" != root ]; then
		# Enroll as the agent's account, so its agent home is its own.
		printf '%s\n' "$join_token" | as_account "$svc_user" "$bin" "$@"
	else
		printf '%s\n' "$join_token" | AGENTSMITH_HOME=$agent_home "$bin" "$@"
	fi
	join_rc=$?
	set -e
	join_token=""
	if [ "$join_rc" = 0 ]; then
		return 0
	fi
	after=$(file_stamp "$agent_json")
	if [ -n "$after" ] && [ "$after" != "$before" ]; then
		# `agentsmith join` saves the enrollment before it sets up a runner from
		# the token's runner spec, so this failure was the runner only.
		runner_failed=1
		warn "this machine is enrolled, but creating its runner failed (see the error above)"
		warn "installing the agent service anyway; add the runner later with: $bin runner add --repo OWNER/REPO --labels <size> --token - (replace <size> with size-s or size-m)"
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
		user=${svc_user:-$user}
		say "installing the agent service (system service running as $user)"
		AGENTSMITH_HOME=$agent_home /bin/sh -c "$root_script" sh exec "$install_dir" agentsmith "$want" service install agent --user "$user" </dev/null ||
			die "service install failed; the enrollment is saved in $agent_home; retry with: AGENTSMITH_HOME=$agent_home $bin service install agent --user $user"
		return 0
	fi
	# A system service runs the binary as root, so only try one when root owns
	# the binary and its directory, and root runs it only after checking the
	# directory ancestry and the binary's SHA-256. `sudo -l` is no answer
	# (sudoers can list a command it will not run without a password), so run
	# the command itself with sudo -n. If sudo declines, fall back to a user
	# service; if the service install itself fails, stop with its error.
	if root_owned "$install_dir" && root_owned "$bin" && have sudo; then
		set -- env AGENTSMITH_HOME="$agent_home" /bin/sh -c "$root_script" sh exec "$install_dir" agentsmith "$want" service install agent --user "$user"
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
			die "service install failed; the enrollment is saved in $agent_home; retry with: sudo env AGENTSMITH_HOME=$agent_home $bin service install agent --user $user"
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

# Writes the root-owned allowlist of repos (or owners) whose runner orders
# this machine accepts (SPEC.md §3.5), then prints it. Root runs only the
# protected copy, after checking its SHA-256. The machine is already
# enrolled, so a failure here warns with the command to run instead.
allow_provisioning() {
	if ! root_owned "$install_dir" || ! root_owned "$bin"; then
		warn "runner orders were not allowed: that needs a root-owned agentsmith; run: sudo $bin agent provision allow ENTRY --labels <size> (replace <size> with the roles to allow, keeping any existing roles)"
		return 0
	fi
	if [ "$(id -u)" != 0 ]; then
		sudo_note "allowing runner orders for $provision_allow"
	fi
	old_ifs=$IFS
	IFS=,
	# shellcheck disable=SC2086 # split on commas on purpose; entries are checked
	set -- $provision_allow
	IFS=$old_ifs
	for entry in "$@"; do
		as_root /bin/sh -c "$root_script" sh exec "$install_dir" agentsmith "$want" agent provision allow "$entry" </dev/null >/dev/null ||
			{ warn "could not allow runner orders for $entry; run: sudo $bin agent provision allow $entry --labels <size> (replace <size> with the roles to allow, keeping any existing roles)"; return 0; }
		case "$entry" in
		*/*) ;;
		*) say "note: allowing $entry trusts every repo admin in $entry; allow single repos ($entry/REPO) to trust fewer people" ;;
		esac
	done
	"$bin" agent provision list </dev/null || true
}

# Upgrades the agent of this enrolled machine with `agentsmith upgrade`. As
# root (or through sudo) only the protected copy runs, after root checked it;
# otherwise the verified download runs as this user. It never installs a
# service.
upgrade_agent() {
	choose_install_dir
	set -- upgrade --server "$server_url" --sha256 "$want"
	if [ "$allow_http" = 1 ]; then
		set -- "$@" --allow-http
	fi
	if [ "$allow_downgrade" = 1 ]; then
		set -- "$@" --allow-downgrade
	fi
	say "upgrading the agent from $server_url"
	rc=0
	if [ "$use_sudo" = 1 ] || [ "$(id -u)" = 0 ]; then
		[ -d "$install_dir" ] ||
			die "$install_dir does not exist; set AGENTSMITH_INSTALL_DIR to the directory of the installed agentsmith"
		if [ "$use_sudo" = 1 ]; then
			sudo_note "upgrading the binary in $install_dir"
		fi
		protected_copy "$downloaded"
		as_root /bin/sh -c "$root_script" sh run "$install_dir" "$stage" "$want" "$@" --binary "$install_dir/agentsmith" </dev/null || rc=$?
		root_copy=""
	else
		# Name the installed file: without a service unit, upgrade cannot know it.
		"$downloaded" "$@" --binary "$install_dir/agentsmith" </dev/null || rc=$?
	fi
	if [ "$rc" != 0 ]; then
		printf 'agentsmith: error: the upgrade did not complete (exit %s); see the message above\n' "$rc" >&2
		exit "$rc"
	fi
	say "done; the dashboard shows the new agent version within 15 seconds"
}

# --- The dashboard (--server) ----------------------------------------------------
#
# --server sets up the dashboard on this machine, as root or through sudo:
# the binary, the account the dashboard runs as, `server init` (first run
# only, so the admin password never changes on a re-run), the release files
# it serves to joining machines in <data-dir>/dist, and its system service.
# The account is 'agentsmith-server' (created when missing, with no login,
# no password and no sudo; home AGENTSMITH_SERVER_ACCOUNT_HOME, default
# /var/lib/agentsmith-server), never the agent's 'agentsmith': CI jobs run as
# that one. --user NAME picks another existing account. The data directory
# is the account's ~/.agentsmith/server. Root never writes into the
# account's directories: the account writes them, fed by root on stdin.
server_account=agentsmith-server
server_home_default=/var/lib/agentsmith-server
dist_files="agentsmith-darwin-amd64 agentsmith-darwin-arm64 agentsmith-linux-amd64 agentsmith-linux-arm64 checksums.txt install.sh"
windows_dist_files="agentsmith-windows-amd64.exe agentsmith-windows-arm64.exe install.ps1"

# dist_entry_ok PATH: owned by root or $invoker, not writable by group or
# others (sticky gives no exemption), and no ACL entry that lets another
# account write it: the agent's path trust rule (SPEC.md §4).
dist_entry_ok() {
	# shellcheck disable=SC2012 # one known path, metadata only
	l=$(LC_ALL=C ls -ldn -- "$1" 2>/dev/null) && [ -n "$l" ] || return 1
	printf '%s\n' "$l" | awk -v me="$invoker" 'NR == 1 { m = $1
		exit !(($3 == 0 || $3 == me) && substr(m, 6, 1) != "w" && substr(m, 9, 1) != "w") }' || return 1
	if [ "$os" = darwin ]; then
		# macOS: always read the ACL (`ls -l` may show @ for extended
		# attributes instead of +). Only allow entries for another account
		# that grant a write right count.
		owner=$(printf '%s\n' "$l" | awk 'NR == 1 { print $3 }')
		owner_name=$(id -un "$owner" 2>/dev/null) || owner_name=""
		# shellcheck disable=SC2012 # one known path, ACL lines only
		LC_ALL=C ls -lde -- "$1" 2>/dev/null | awk -v o="user:$owner_name" 'NR > 1 {
			if ($0 !~ / allow /) next
			who = $2; if (who == o || who == "user:root") next
			n = split($NF, r, ",")
			for (i = 1; i <= n; i++) if (r[i] ~ /^(write|append|add_file|add_subdirectory|delete_child|delete|writeattr|writeextattr|writesecurity|chown)$/) bad = 1
		} END { exit bad }' || return 1
	else
		# Elsewhere any ACL is refused.
		case "$l" in
		??????????+*) return 1 ;;
		esac
	fi
	return 0
}

# check_from_dist: --from-dist DIR is trusted like the agent's own paths:
# DIR, every directory above it and every release file in it belong to root
# or the invoking user (SUDO_UID under sudo) and nobody else can write them,
# since root installs from it and the dashboard hands it to every machine.
check_from_dist() {
	invoker=$(id -u)
	if [ "$invoker" = 0 ] && [ -n "${SUDO_UID:-}" ]; then
		invoker=$SUDO_UID
	fi
	case "$invoker" in
	'' | *[!0-9]*) invoker=0 ;;
	esac
	why="must be owned by root or you and not writable by group or others, so nobody else can change what root installs; nothing was changed"
	dist_entry_ok / || die "--from-dist: / $why"
	fix="; run: chmod -R go-w $from_dist"
	p="" rest=${from_dist#/}
	while [ -n "$rest" ]; do
		c=${rest%%/*}
		case "$rest" in */*) rest=${rest#*/} ;; *) rest="" ;; esac
		[ -n "$c" ] || continue
		p=$p/$c
		case "$p" in
		"$from_dist") f="$fix" ;;
		*) f="; run: chmod go-w $p" ;;
		esac
		dist_entry_ok "$p" || die "--from-dist: $p $why$f"
	done
	for f in $dist_files; do
		[ -f "$from_dist/$f" ] && [ ! -L "$from_dist/$f" ] || die "--from-dist: no $f in $from_dist (run make dist)"
		dist_entry_ok "$from_dist/$f" || die "--from-dist: $from_dist/$f $why$fix"
	done
}

# fetch NAME FILE: NAME from the local dist/ (--from-dist) or $base_url.
fetch() {
	if [ -n "$from_dist" ]; then
		[ -f "$from_dist/$1" ] && [ ! -L "$from_dist/$1" ] && cp -- "$from_dist/$1" "$2"
	else
		download "$base_url/$1" "$2"
	fi
}

# fetch_verified NAME: fetches NAME into $tmp_dir and checks it against its
# single entry in the checksums.txt already there.
fetch_verified() {
	fetch "$1" "$tmp_dir/$1" || die "could not get $1 from ${from_dist:-$base_url}"
	sum=$(expected_sha256 "$tmp_dir/checksums.txt" "$1") ||
		die "checksums.txt has no single entry for $1; refusing to install"
	sum=$(printf '%s' "$sum" | tr 'A-F' 'a-f')
	case "$sum" in
	*[!0-9a-f]*) die "checksums.txt entry for $1 is malformed; refusing to install" ;;
	esac
	[ ${#sum} -eq 64 ] || die "checksums.txt entry for $1 is malformed; refusing to install"
	[ "$(sha256_of "$tmp_dir/$1" | tr 'A-F' 'a-f')" = "$sum" ] || die "SHA-256 mismatch for $1; refusing to install"
}

# installed_server: the account and data directory of the installed system
# dashboard service (systemd User= and --data-dir, launchd UserName and
# the argument after --data-dir), into $inst_user and $inst_dir; both
# empty when there is none. AGENTSMITH_INSTALLER_TEST_ROOT (installer tests
# only) prefixes the unit paths.
installed_server() {
	inst_user="" inst_dir=""
	unit=${AGENTSMITH_INSTALLER_TEST_ROOT:-}/etc/systemd/system/agentsmith-server.service
	plist=${AGENTSMITH_INSTALLER_TEST_ROOT:-}/Library/LaunchDaemons/dev.agentsmith.server.plist
	if [ -f "$unit" ]; then
		from=$unit
		inst_user=$(sed -n 's/^User=//p' "$unit" 2>/dev/null | head -n 1)
		inst_dir=$(sed -n 's/^ExecStart=.*"--data-dir" "\([^"]*\)".*/\1/p' "$unit" 2>/dev/null | head -n 1)
	elif [ -f "$plist" ]; then
		from=$plist
		# Each value on the line after its key or flag, as the service writes it.
		# shellcheck disable=SC2016 # awk program
		val='f { sub(/^[ \t]*<string>/, ""); sub(/<\/string>[ \t]*$/, ""); print; exit }'
		inst_user=$(awk "$val"' /^[ \t]*<key>UserName<\/key>[ \t]*$/ { f = 1 }' "$plist" 2>/dev/null)
		inst_dir=$(awk "$val"' /^[ \t]*<string>--data-dir<\/string>[ \t]*$/ { f = 1 }' "$plist" 2>/dev/null)
	else
		return 0
	fi
	case "$inst_user" in
	'' | *[!A-Za-z0-9._-]* | -*) die "cannot read the account from the installed dashboard service $from; nothing was changed" ;;
	esac
	case "$inst_dir" in
	/*) ;;
	*) die "cannot read the data directory from the installed dashboard service $from; nothing was changed" ;;
	esac
	case "$inst_dir" in
	*[\"\\%\$\&\<\>]*) die "cannot read the data directory from the installed dashboard service $from; nothing was changed" ;;
	esac
}

# resolve_server_account: sets $svc_user, $svc_home, $agent_home and
# $data_dir; creates 'agentsmith-server' when it is missing. An installed
# dashboard service keeps its account and data directory: a re-run never
# points it at others.
resolve_server_account() {
	installed_server
	if [ -n "$inst_user" ]; then
		if [ -n "$svc_user" ] && [ "$svc_user" != "$inst_user" ]; then
			die "the dashboard service already runs as '$inst_user' with $inst_dir; --user $svc_user would move it to another account and data directory. Nothing was changed. Leave out --user to update it in place"
		fi
		svc_user=$inst_user
		account_exists "$svc_user" || die "the installed dashboard service names the account '$svc_user', which does not exist; nothing was changed"
	elif [ -n "$svc_user" ]; then
		account_exists "$svc_user" || die_usage "--user $svc_user: no such account"
	else
		svc_user=$server_account
		if ! account_exists "$svc_user"; then
			h=${AGENTSMITH_SERVER_ACCOUNT_HOME:-$server_home_default}
			check_account_home "$h" AGENTSMITH_SERVER_ACCOUNT_HOME "$server_home_default"
			create_account "$svc_user" "$h" "Agent Smith dashboard"
		else
			h=$(account_home "$svc_user")
			if [ -z "$h" ] || ! created_by_installer "$svc_user" "$h"; then
				die "an '$svc_user' account already exists that this installer did not create; rerun with --user NAME to run the dashboard as an existing account"
			fi
		fi
	fi
	[ "$(id -u "$svc_user")" != 0 ] ||
		die "the dashboard does not run as root; leave out --user to use '$server_account', or name an ordinary account"
	if [ "$(installed_agent_account)" = "$svc_user" ]; then
		die "the account '$svc_user' runs this machine's agent, and CI jobs run as it; the dashboard needs an account of its own"
	fi
	svc_home=$(account_home "$svc_user")
	[ -n "$svc_home" ] || die "cannot find the home directory of '$svc_user'"
	agent_home=$svc_home/.agentsmith
	data_dir=${inst_dir:-$agent_home/server}

	# A swap interrupted between its two renames leaves no dist/ and the
	# previous set in .dist.old.*: put it back before anything else.
	# shellcheck disable=SC2016 # expanded by the account's shell
	restored=$(server_as /bin/sh -c '
		d=$1/dist
		if [ -e "$d" ] || [ -L "$d" ]; then exit 0; fi
		for o in "$1"/.dist.old.*; do
			if [ -d "$o" ] && [ ! -L "$o" ]; then
				mv "$o" "$d" || exit 1
				echo "$o"
				exit 0
			fi
		done' sh "$data_dir" </dev/null) ||
		die "$data_dir has no dist/ and the previous set in $data_dir/.dist.old.* could not be put back; nothing was changed"
	if [ -n "$restored" ]; then
		say "put back the release files from an interrupted refresh ($restored)"
	fi

	# server init only for a new dashboard: a database without server.json
	# is an existing dashboard that lost its config, and init would start a
	# new one over it.
	first_run=0
	if ! as_root test -f "$data_dir/server.json"; then
		if as_root test -e "$data_dir/agentsmith.db" || as_root test -L "$data_dir/agentsmith.db"; then
			die "$data_dir has a dashboard database but no server.json; restore server.json from a backup (or move agentsmith.db aside to start a new dashboard), then run this again. Nothing was changed"
		fi
		first_run=1
	fi
}

# server_as CMD...: CMD as the dashboard's account with a fresh environment
# (as_account as root, sudo -u through sudo). stdin is the caller's.
server_as() {
	if [ "$(id -u)" = 0 ]; then
		as_account "$svc_user" "$@"
	else
		run_sudo -u "$svc_user" -- env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
			HOME="$svc_home" USER="$svc_user" LOGNAME="$svc_user" LANG=C "$@"
	fi
}

# tailscale_ipv4: this machine's Tailscale IPv4, asked here (root or the
# sudo user) and passed to server init, rather than by `server init
# --tailscale` as the dashboard's hidden account, which the macOS app's CLI
# may not answer. The same places server init looks.
# AGENTSMITH_INSTALLER_TEST_ROOT (installer tests only) prefixes the fixed
# paths, so a test machine's own Tailscale is never found.
tailscale_bins() {
	t=${AGENTSMITH_INSTALLER_TEST_ROOT:-}
	for ts in "$(command -v tailscale 2>/dev/null || true)" "$t/opt/homebrew/bin/tailscale" "$t/usr/local/bin/tailscale" \
		"$t/Applications/Tailscale.app/Contents/MacOS/Tailscale"; do
		[ -n "$ts" ] && [ -x "$ts" ] && printf '%s\n' "$ts"
	done
	return 0
}

tailscale_ipv4() {
	ip=$(tailscale_bins | while IFS= read -r ts; do
		ip=$("$ts" ip -4 2>/dev/null </dev/null | awk '/^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/ { print; exit }') || ip=""
		if [ -n "$ip" ]; then
			printf '%s\n' "$ip"
			break
		fi
	done)
	[ -n "$ip" ] && printf '%s\n' "$ip"
}

setup_doc=https://github.com/agent-grid/agentsmith/blob/main/docs/setup.md#another-address-or-https

# no_tailscale WHAT-WAS-DONE: the one-line answer when a new dashboard has
# no Tailscale address, telling "not installed" from "not connected".
no_tailscale() {
	other="Or give the dashboard another address: ... | sh -s -- --server --listen ADDR --public-url URL ($setup_doc)."
	if [ -z "$(tailscale_bins)" ]; then
		die_fix "Tailscale is not installed. $1." \
			"The dashboard listens on your private Tailscale network. Install Tailscale" \
			"(https://tailscale.com/download), sign in, then run this again." "$other"
	fi
	die_fix "Tailscale is installed but not connected. $1." \
		"Connect it (run: sudo tailscale up, or sign in to the Tailscale app), then run this again." "$other"
}

# check_sudo: --server as an ordinary user needs sudo rights, not only a
# sudo command. `sudo -v` asks for the password here, once, before anything
# is downloaded; the later steps reuse it. Without a terminal it is
# `sudo -n true`, which cannot tell "no rights" from "needs a password".
check_sudo() {
	if [ "$non_interactive" = 1 ]; then
		say "$os/$arch, using sudo -n for the system steps"
		sudo -n true </dev/null 2>/dev/null ||
			die "This needs an administrator account, and sudo cannot ask for a password here (no terminal, or --non-interactive): run it as root, or in a terminal as a user who can use sudo. Nothing was downloaded"
		return 0
	fi
	say "$os/$arch, using sudo for the system steps (sudo may ask for your password now, once)"
	sudo -v ||
		die "sudo didn't accept the password, or this account can't use sudo. Run it again, as root, or as a user who can use sudo. Nothing was downloaded"
}

# check_tailscale: before anything is downloaded, a new dashboard without
# --listen or --public-url needs this machine's Tailscale address. An
# installed dashboard keeps its address; a dashboard account left by an
# earlier run (or --user) is decided later, once its data directory is known.
check_tailscale() {
	ts_ip=""
	if [ -n "$init_listen" ] || [ -n "$init_public_url" ]; then
		return 0
	fi
	installed_server
	if [ -n "$inst_user" ]; then
		say "existing dashboard found (runs as '$inst_user'); it keeps its address and admin password"
		return 0
	fi
	if ts_ip=$(tailscale_ipv4); then
		say "Tailscale is connected; the dashboard will listen on $ts_ip:7878"
		return 0
	fi
	if [ -n "$svc_user" ] || account_exists "$server_account"; then
		return 0
	fi
	no_tailscale "Nothing was downloaded"
}

# setup_server BIN: init (first run only), stage dist/, install the service.
setup_server() {
	bin=$1
	if [ "$first_run" = 0 ]; then
		step "Keeping your dashboard"
		say "the dashboard is already set up in $data_dir; skipping server init, so the admin password stays the same"
	else
		step "Creating the dashboard"
		set -- "$bin" server init --data-dir "$data_dir"
		if [ -n "$init_listen" ]; then
			set -- "$@" --listen "$init_listen"
		fi
		if [ -n "$init_public_url" ]; then
			set -- "$@" --public-url "$init_public_url"
		fi
		if [ "$init_insecure_http" = 1 ]; then
			set -- "$@" --insecure-http
		fi
		if [ -z "$init_listen" ] && [ -z "$init_public_url" ]; then
			# What --tailscale does: this machine's Tailscale address, port
			# 7878, plain HTTP inside the tailnet.
			if [ -z "${ts_ip:-}" ]; then
				ts_ip=$(tailscale_ipv4) || no_tailscale "The dashboard was not created yet"
			fi
			set -- "$@" --listen "$ts_ip:7878" --insecure-http
		fi
		say "data directory: $data_dir"
		# init's own summary suggests `server run`, which the service does;
		# the password is taken from it for the summary at the end. An
		# init whose output has another shape is shown as it is.
		init_out=$(server_as "$@" </dev/null) || {
			[ -z "${init_out:-}" ] || printf '%s\n' "$init_out"
			die "server init failed (see the error above); nothing else was changed. Fix it and run this again"
		}
		recover_hint="sudo -u $svc_user $bin server passwd --data-dir $data_dir"
		admin_pw=$(printf '%s\n' "$init_out" | sed -n 's/^  Password:  \([A-Za-z0-9]\{8,\}\)$/\1/p' | head -n 1)
		if [ -z "$admin_pw" ]; then
			printf '%s\n' "$init_out"
		else
			# Shown now, the moment it exists, so nothing later can lose it.
			say "created. The admin password (shown only on this screen, save it now):"
			printf '\n          %s\n\n' "$admin_pw"
		fi
		init_out=""
	fi

	# The release files new machines install from (SPEC.md §9): every one
	# was checked against checksums.txt above. The whole set goes into a
	# sibling directory first, then two renames swap it in, so dist/ is the
	# old set or the new one, never a mix of binaries and checksums.
	step "Staging the release files new machines install from"
	say "into $data_dir/dist"
	next=$data_dir/.dist.new.$$
	# shellcheck disable=SC2016 # expanded by the account's shell
	server_as /bin/sh -c 'rm -rf "$1" && mkdir -m 0700 "$1"' sh "$next" </dev/null || die "cannot create $next"
	for f in $dist_files; do
		case "$f" in
		checksums.txt) m=0644 ;;
		*) m=0755 ;;
		esac
		# shellcheck disable=SC2016 # expanded by the account's shell
		if ! server_as /bin/sh -c 'umask 077 && cat >"$1" && chmod "$2" "$1"' sh "$next/$f" "$m" <"$tmp_dir/$f"; then
			server_as rm -rf "$next" </dev/null || true
			die "cannot write $next/$f; $data_dir/dist is unchanged"
		fi
	done
	# shellcheck disable=SC2016 # expanded by the account's shell
	if ! server_as /bin/sh -c '
		d=$1/dist next=$2 prev=$1/.dist.old.$3
		rm -rf "$prev"
		if [ -e "$d" ] || [ -L "$d" ]; then mv "$d" "$prev" || exit 1; fi
		if ! mv "$next" "$d"; then
			if [ -e "$prev" ]; then mv "$prev" "$d"; fi
			exit 1
		fi
		rm -rf "$prev"' sh "$data_dir" "$next" "$$" </dev/null; then
		server_as rm -rf "$next" </dev/null || true
		die "cannot swap in the new $data_dir/dist; the previous set is kept"
	fi

	# Root runs only the installed binary, after re-checking its SHA-256.
	step "Starting the dashboard service"
	say "a system service running as $svc_user, started now and at every boot"
	svc_out=$(as_root /bin/sh -c "$root_script" sh exec "$install_dir" agentsmith "$want" service install server --user "$svc_user" --data-dir "$data_dir" </dev/null) || {
		[ -z "${svc_out:-}" ] || printf '%s\n' "$svc_out"
		die "service install failed; retry with: sudo $bin service install server --user $svc_user --data-dir $data_dir"
	}
	printf '%s\n' "$svc_out" | while IFS= read -r l; do
		[ -z "$l" ] || say "$l"
	done

	# shellcheck disable=SC2016 # sed program
	url=$(server_as sed -n 's/.*"public_url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$data_dir/server.json" </dev/null | head -n 1) || url=""
	pw=$admin_pw
	admin_pw=""
	recover_hint=""
	echo
	echo "Done. The AgentSmith dashboard is running."
	echo
	echo "  Dashboard:  ${url:-the URL server init printed above}"
	if [ -n "$pw" ]; then
		echo "  Password:   $pw"
		echo "              The admin password, shown only on this screen: save it now."
	elif [ "$first_run" = 1 ]; then
		echo "  Password:   the admin password printed above (shown only once)"
	else
		echo "  Password:   unchanged (your existing admin password)"
	fi
	pw=""
	echo
	echo "Next: open the dashboard, sign in, and click Connect GitHub."
	echo
	echo "Lost the password? Set a new one with:"
	echo "  sudo -u $svc_user $bin server passwd --data-dir $data_dir"
}

agent_service_exists() {
	for f in /Library/LaunchDaemons/dev.agentsmith.agent.plist "${HOME:-/nonexistent}/Library/LaunchAgents/dev.agentsmith.agent.plist" \
		/etc/systemd/system/agentsmith-agent.service "${HOME:-/nonexistent}/.config/systemd/user/agentsmith-agent.service"; do
		[ -e "$f" ] && return 0
	done
	return 1
}

main() {
	# The join token passes through shell variables: no tracing, no
	# auto-export. Read it first, then drop it from the environment before any
	# other command runs.
	set +x +a
	unset join_token
	join_token=${AGENTSMITH_JOIN_TOKEN:-}
	unset AGENTSMITH_JOIN_TOKEN
	# Join-link presets (line 2): the URL and the code are baked in and win.
	preset=0
	preset_url=${as_preset_join:-}
	preset_http=${as_preset_allow_http:-}
	preset_token=${as_preset_token:-}
	unset as_preset_join as_preset_allow_http as_preset_token
	if [ -n "$preset_url" ] || [ -n "$preset_token" ]; then
		case "$preset_token" in
		asc_????????????????) ;;
		*) die_usage "this join link is damaged; copy a new command from the dashboard" ;;
		esac
		[ -n "$preset_url" ] || die_usage "this join link is damaged; copy a new command from the dashboard"
		[ -z "$join_token" ] || die_usage "this join link carries its own code: unset AGENTSMITH_JOIN_TOKEN"
		preset=1
		join_token=$preset_token
		preset_token=""
	fi

	mode=install
	server_url=""
	join_name=""
	allow_http=0
	allow_downgrade=0
	re_enroll=0
	join_token_file=""
	svc_user=""
	provision_allow=""
	init_listen=""
	init_public_url=""
	init_insecure_http=0
	from_dist=""
	if [ "${AGENTSMITH_NONINTERACTIVE:-}" = 1 ]; then
		non_interactive=1
	fi
	while [ $# -gt 0 ]; do
		if [ "$preset" = 1 ]; then
			case "$1" in
			--join | --join=* | --upgrade | --upgrade=* | --join-token-file | --join-token-file=* | --allow-http | --server)
				join_token=""
				die_usage "$1 cannot be used with a join link: it sets the dashboard and the code"
				;;
			esac
		fi
		case "$1" in
		--server)
			[ "$mode" = install ] || die_usage "use only one of --join, --upgrade and --server"
			mode=server
			shift
			;;
		--listen | --public-url)
			[ $# -ge 2 ] || die_usage "$1 needs a value"
			case "$1" in
			--listen) init_listen=$2 ;;
			*) init_public_url=$2 ;;
			esac
			shift 2
			;;
		--listen=*)
			init_listen=${1#--listen=}
			shift
			;;
		--public-url=*)
			init_public_url=${1#--public-url=}
			shift
			;;
		--insecure-http)
			init_insecure_http=1
			shift
			;;
		--from-dist)
			[ $# -ge 2 ] || die_usage "--from-dist needs a directory"
			from_dist=$2
			shift 2
			;;
		--from-dist=*)
			from_dist=${1#--from-dist=}
			shift
			;;
		--join | --upgrade)
			[ $# -ge 2 ] || die_usage "$1 needs a URL"
			[ "$mode" = install ] || die_usage "use only one of --join, --upgrade and --server"
			mode=${1#--}
			server_url=$2
			shift 2
			;;
		--join=* | --upgrade=*)
			[ "$mode" = install ] || die_usage "use only one of --join, --upgrade and --server"
			mode=${1%%=*}
			mode=${mode#--}
			server_url=${1#*=}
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
		--user)
			[ $# -ge 2 ] || die_usage "--user needs an account name"
			svc_user=$2
			shift 2
			;;
		--user=*)
			svc_user=${1#--user=}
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
		--provision-allow)
			[ $# -ge 2 ] || die_usage "--provision-allow needs owner/repo (or owner), comma-separated"
			provision_allow=$2
			shift 2
			;;
		--provision-allow=*)
			provision_allow=${1#--provision-allow=}
			shift
			;;
		--allow-downgrade)
			allow_downgrade=1
			shift
			;;
		--re-enroll)
			re_enroll=1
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
	if [ "$preset" = 1 ]; then
		mode="join"
		server_url=$preset_url
		if [ "$preset_http" = 1 ]; then
			allow_http=1
		fi
	fi

	trap cleanup EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM HUP

	agent_home=${AGENTSMITH_HOME:-${HOME:?HOME is not set}/.agentsmith}
	if [ "$mode" != server ] && { [ -n "$init_listen" ] || [ -n "$init_public_url" ] || [ "$init_insecure_http" = 1 ] || [ -n "$from_dist" ]; }; then
		die_usage "--listen, --public-url, --insecure-http and --from-dist only apply with --server"
	fi
	if [ -n "$from_dist" ]; then
		# A clone's `make dist`: the same files a release has, checked the
		# same way, with nothing downloaded.
		from_dist=$(CDPATH='' cd -P -- "$from_dist" 2>/dev/null && pwd -P) ||
			die_usage "--from-dist: no such directory"
	fi
	if [ -n "$provision_allow" ]; then
		[ "$mode" = join ] || die_usage "--provision-allow only applies with --join"
		case "$provision_allow" in
		-* | *[!A-Za-z0-9._/,-]* | *,,* | ,* | *,) die_usage "--provision-allow takes owner/repo or owner entries, comma-separated" ;;
		esac
	fi
	case "$mode" in
	install)
		if [ "$allow_http" = 1 ] || [ -n "$join_name" ] || [ -n "$join_token_file" ] || [ "$allow_downgrade" = 1 ] || [ "$re_enroll" = 1 ] || [ -n "$svc_user" ]; then
			die_usage "--allow-http, --name, --join-token-file, --allow-downgrade, --re-enroll and --user only apply with --join, --upgrade or --server"
		fi
		;;
	server)
		if [ "$allow_http" = 1 ] || [ -n "$join_name" ] || [ -n "$join_token_file" ] || [ "$allow_downgrade" = 1 ] || [ "$re_enroll" = 1 ]; then
			die_usage "--allow-http, --name, --join-token-file, --allow-downgrade and --re-enroll do not apply with --server"
		fi
		case "$svc_user" in
		*[!A-Za-z0-9._-]* | -*) die_usage "--user needs an account name (letters, digits, . _ -)" ;;
		esac
		# No join token is read or used.
		join_token=""
		if [ "$(id -u)" != 0 ] && ! have sudo; then
			die "This needs an administrator account: run it as root, or as a user who can use sudo. Nothing was downloaded"
		fi
		;;
	*)
		case "$server_url" in
		http://?* | https://?*) ;;
		*) die_usage "--$mode needs an http:// or https:// URL" ;;
		esac
		if [ "$mode" = upgrade ] && { [ -n "$join_name" ] || [ "$re_enroll" = 1 ] || [ -n "$join_token_file" ] || [ -n "$svc_user" ]; }; then
			die_usage "--name, --join-token-file, --re-enroll and --user only apply with --join"
		fi
		if [ -n "$svc_user" ] && [ "$(id -u)" != 0 ]; then
			die_usage "--user only applies when the installer runs as root; as $(id -un), the agent runs as $(id -un)"
		fi
		case "$svc_user" in
		*[!A-Za-z0-9._-]* | -*) die_usage "--user needs an account name (letters, digits, . _ -)" ;;
		esac
		if [ "$mode" = join ] && [ "$allow_downgrade" = 1 ]; then
			die_usage "--allow-downgrade only applies with --upgrade"
		fi
		# Only the sources are compared here; the file is read after the
		# enrollment check, and only when a token is needed.
		if [ -n "$join_token_file" ] && [ -n "$join_token" ]; then
			die_usage "give the join token once: AGENTSMITH_JOIN_TOKEN or --join-token-file, not both"
		fi
		case "$server_url" in
		http://*)
			if [ "$allow_http" != 1 ] && ! loopback_url "$server_url"; then
				die "$server_url is plain HTTP; pass --allow-http only for a dashboard on an encrypted overlay network. Nothing was downloaded"
			fi
			;;
		esac
		;;
	esac

	# Without a terminal nobody can answer a sudo password prompt.
	if ! have_tty; then
		non_interactive=1
	fi

	pinned=0
	if [ -n "${AGENTSMITH_BASE_URL:-}" ]; then
		base_url=${AGENTSMITH_BASE_URL%/}
		pinned=1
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
	if [ "$mode" != install ] && [ "$allow_http" != 1 ]; then
		case "$base_url" in
		http://*)
			loopback_url "$base_url" ||
				die "$base_url is plain HTTP; pass --allow-http only for a dashboard on an encrypted overlay network. Nothing was downloaded"
			;;
		esac
	fi

	if [ "$mode" = server ]; then
		pretty=1
		echo "AgentSmith: setting up the dashboard on this machine"
		step "Checking this machine"
	fi
	detect_platform
	if [ -z "$from_dist" ]; then
		check_downloader
	else
		check_from_dist
	fi
	have sha256sum || have shasum ||
		die "need sha256sum or shasum to verify the download. Install coreutils (for example: sudo apt-get install coreutils), then run this again. Nothing was downloaded"
	have awk || die "need awk. Install it (for example: sudo apt-get install gawk), then run this again. Nothing was downloaded"
	if [ "$mode" = server ]; then
		if [ "$(id -u)" = 0 ]; then
			say "$os/$arch, running as root"
		else
			check_sudo
		fi
		check_tailscale
		step "Downloading and verifying the release"
	fi

	asset=agentsmith-$os-$arch
	tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/agentsmith.XXXXXX") || die "cannot create a temporary directory"

	if [ -n "$from_dist" ]; then
		say "using $asset from $from_dist"
		fetch "$asset" "$tmp_dir/$asset" || die "no $asset in $from_dist (run make dist)"
		fetch checksums.txt "$tmp_dir/checksums.txt" || die "no checksums.txt in $from_dist (run make dist)"
	else
		say "downloading $asset from $base_url"
		download "$base_url/$asset" "$tmp_dir/$asset" || die "download failed: $base_url/$asset"
		download "$base_url/checksums.txt" "$tmp_dir/checksums.txt" || die "download failed: $base_url/checksums.txt"
	fi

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
	downloaded=$tmp_dir/$asset
	chmod 0700 "$downloaded"

	# Before a token is asked for, a binary is installed or a service touched,
	# the verified download (never an older agentsmith on PATH) says whether
	# this machine is already enrolled with the dashboard.
	# As root, --join enrolls and runs the agent as a dedicated account, so
	# managed runners can run (they refuse root). Resolved before the
	# enrollment check, which reads that account's agent home.
	if [ "$mode" = join ] && [ "$(id -u)" = 0 ]; then
		resolve_service_account
	elif [ "$mode" = upgrade ] && [ "$(id -u)" = 0 ]; then
		upgrade_account
	fi
	if [ "$mode" = join ] || [ "$mode" = upgrade ]; then
		check_enrollment "$downloaded"
		case "$mode:$enrollment" in
		upgrade:enrolled) ;;
		upgrade:*)
			die "this machine is not enrolled with $server_url ($enrollment), so --upgrade changed nothing; use --join to enroll it"
			;;
		join:none | join:revoked) ;;
		join:enrolled)
			if [ "$re_enroll" != 1 ]; then
				join_token=""
				say "this machine is already enrolled with $server_url; upgrading its agent instead"
				say "the join token was not used and will expire; no runner was created from it (agentsmith runner add does that)"
				if [ -n "$provision_allow" ]; then
					say "--provision-allow was not applied; to accept runner orders, run: sudo agentsmith agent provision allow $(printf '%s' "$provision_allow" | cut -d, -f1) --labels <size> (replace <size> with the roles to allow, keeping any existing roles)"
				fi
				mode=upgrade
			fi
			;;
		join:unverified)
			[ "$re_enroll" = 1 ] ||
				die "this machine keeps its identity, but its credential could not be checked against $server_url (the server predates the check); nothing was changed. Run again with --re-enroll to enroll under a new identity"
			;;
		join:other)
			[ "$re_enroll" = 1 ] ||
				die "this machine is enrolled with another server; nothing was changed. Run again with --re-enroll to enroll with $server_url under a new identity"
			;;
		esac
	fi

	if [ "$mode" = upgrade ]; then
		join_token=""
		join_token_file=""
		upgrade_agent
		return 0
	fi

	if [ "$mode" = join ]; then
		# The machine is not enrolled with this server: only now is a token
		# read, from the file, the environment or the terminal.
		if [ -n "$join_token_file" ]; then
			read_join_token_file "$join_token_file"
		fi
		if [ -z "$join_token" ]; then
			if [ "$non_interactive" = 1 ] || ! have_tty; then
				die_usage "--join needs a join token: set AGENTSMITH_JOIN_TOKEN or pass --join-token-file FILE (create one with: agentsmith server token create). Nothing was installed"
			fi
			prompt_join_token
			[ -n "$join_token" ] || die_usage "no join token entered"
		fi
	fi

	if [ "$mode" = server ]; then
		# The rest of the release, for the machines that join, checked the
		# same way, all before anything on this machine changes. Older
		# releases can omit the Windows files. Validate any listed asset.
		for f in $windows_dist_files; do
			if awk -v name="$f" '$2 == name || $2 == "*" name { found = 1 } END { exit !found }' "$tmp_dir/checksums.txt"; then
				if [ -n "$from_dist" ]; then
					dist_entry_ok "$from_dist/$f" || die "--from-dist: unsafe Windows distribution file $f"
				fi
				dist_files="$dist_files $f"
			fi
		done
		for f in $dist_files; do
			case "$f" in
			"$asset" | checksums.txt) ;;
			*) fetch_verified "$f" ;;
			esac
		done
		say "checked every release file against checksums.txt"
		step "Preparing the dashboard's account"
		resolve_server_account
		say "the dashboard runs as '$svc_user'; its data is in $data_dir"
		step "Installing agentsmith"
	fi

	choose_install_dir
	if [ "$mode" = server ] && [ "$(id -u)" != 0 ]; then
		# A system service runs it: only into a root-owned directory, never
		# the ~/.local/bin fallback.
		use_sudo=1
		explicit_dir=1
	fi
	install_binary "$downloaded"
	install_dir=$(CDPATH='' cd -P -- "$install_dir" && pwd -P)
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

	if [ "$mode" = server ]; then
		setup_server "$bin"
	elif [ "$mode" = join ]; then
		join_machine "$bin"
		install_service "$bin"
		if [ -n "$provision_allow" ]; then
			allow_provisioning
		fi
		if [ "$runner_failed" = 1 ]; then
			die "enrolled and the agent service is installed, but the runner was not created (see the warning above)"
		fi
		say "done; this machine should appear on the dashboard within 15 seconds"
		if [ "$(id -u)" = 0 ] && [ "$svc_user" != root ]; then
			if [ "$svc_created" = 1 ]; then
				say "Installed: agent runs as '$svc_user' (no sudo); runners will run as this account."
			else
				say "Installed: agent runs as '$svc_user'; runners will run as this account."
			fi
		fi
	elif agent_service_exists; then
		say "note: an agent service is installed; the running agent keeps its old binary until it restarts (run: $bin upgrade)"
	fi
}

main "$@"
