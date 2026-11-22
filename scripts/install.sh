#!/bin/sh
# @@BASE_URL@@
# agentsmith-installer-level: 3
#
# Agent Smith installer. Downloads the agentsmith binary for this machine,
# verifies its SHA-256 against checksums.txt and installs it. With --join it
# also enrolls the machine with a dashboard and installs the agent service;
# with --upgrade it upgrades the agent of an enrolled machine.
#
# The dashboard shows these commands. The script is fetched in full from that
# one origin (a redirect is an error, never a body) and runs only when the
# fetch succeeded with a final HTTP 200 (curl appends the status):
#
#   as_sh=$(curl -fsS --proto '=https' -L --max-redirs 0 -w '%{http_code}' '<server-url>/install.sh') &&
#     case $as_sh in *200) printf '%s\n' "${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=asj_... sh -s -- --join '<server-url>';;
#     *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac
#   (plain http dashboard: --noproxy '*' instead of --proto '=https', and --allow-http after the URL)
#   (upgrade: the same, with `sh -s -- --upgrade '<server-url>'` and no token)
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
# `curl -fsS [--noproxy '*'] <public_url>/join/<code> | sh`. The presets win:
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
Install the agentsmith binary, and optionally enroll or upgrade this machine.

  sh install.sh [--join URL [--join-token-file FILE] [--allow-http] [--name NAME]
                [--re-enroll]] [--non-interactive]
  sh install.sh --upgrade URL [--allow-http] [--allow-downgrade] [--non-interactive]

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
  --name NAME        display name for this machine on the dashboard
  --non-interactive  never prompt: no token prompt, sudo -n only

Exit status: 0 done, 1 failed, 2 bad arguments, or the exit code of
`agentsmith join` (3, 4, 5) when enrolling failed, or of `agentsmith upgrade`
(3, 4) when upgrading failed.

Environment: AGENTSMITH_BASE_URL, AGENTSMITH_VERSION, AGENTSMITH_INSTALL_DIR,
AGENTSMITH_HOME, AGENTSMITH_JOIN_TOKEN, AGENTSMITH_NONINTERACTIVE. See the
comments at the top of this script.
EOF
}

tmp_dir=""
root_copy=""
tty_state=""
wget_proxy_off=""
non_interactive=0
cleanup() {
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
# overlay network), and for a base URL the dashboard preset only when it can
# refuse every redirect (GNU wget; BusyBox wget always follows them).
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
		if [ "$pinned" = 1 ]; then
			die "need curl or GNU wget: BusyBox wget cannot refuse a redirect away from $base_url"
		fi
	fi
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
			https://*) status=$(curl -fsS --retry 2 --proto '=https' -L --max-redirs 0 -w '%{http_code}' -o "$2" "$1") || return 1 ;;
			*) status=$(curl -fsS --retry 2 --noproxy '*' -L --max-redirs 0 -w '%{http_code}' -o "$2" "$1") || return 1 ;;
			esac
			if [ "$status" != 200 ]; then
				rm -f "${2:?}"
				return 1
			fi
			return 0
		fi
		case "$1" in
		https://*) curl -fsSL --retry 2 --proto '=https' --proto-redir '=https' -o "$2" "$1" ;;
		*) curl -fsSL --retry 2 --noproxy '*' -o "$2" "$1" ;;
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
	rm -f "${f:?}"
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
	if [ "$non_interactive" = 1 ]; then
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

file_sum() { # file; prints nothing when it does not exist
	if [ -f "$1" ]; then
		cksum <"$1" 2>/dev/null || true
	fi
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
check_enrollment() { # bin
	probe=$1
	set -- join --check "$server_url"
	if [ "$allow_http" = 1 ]; then
		set -- "$@" --allow-http
	fi
	if [ "$(id -u)" = 0 ]; then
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
	before=$(file_sum "$agent_json")
	say "enrolling with $server_url"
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
	if [ "${AGENTSMITH_NONINTERACTIVE:-}" = 1 ]; then
		non_interactive=1
	fi
	while [ $# -gt 0 ]; do
		if [ "$preset" = 1 ]; then
			case "$1" in
			--join | --join=* | --upgrade | --upgrade=* | --join-token-file | --join-token-file=* | --allow-http)
				join_token=""
				die_usage "$1 cannot be used with a join link: it sets the dashboard and the code"
				;;
			esac
		fi
		case "$1" in
		--join | --upgrade)
			[ $# -ge 2 ] || die_usage "$1 needs a URL"
			[ "$mode" = install ] || die_usage "use only one of --join and --upgrade"
			mode=${1#--}
			server_url=$2
			shift 2
			;;
		--join=* | --upgrade=*)
			[ "$mode" = install ] || die_usage "use only one of --join and --upgrade"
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
	case "$mode" in
	install)
		if [ "$allow_http" = 1 ] || [ -n "$join_name" ] || [ -n "$join_token_file" ] || [ "$allow_downgrade" = 1 ] || [ "$re_enroll" = 1 ]; then
			die_usage "--allow-http, --name, --join-token-file, --allow-downgrade and --re-enroll only apply with --join or --upgrade"
		fi
		;;
	*)
		case "$server_url" in
		http://?* | https://?*) ;;
		*) die_usage "--$mode needs an http:// or https:// URL" ;;
		esac
		if [ "$mode" = upgrade ] && { [ -n "$join_name" ] || [ "$re_enroll" = 1 ] || [ -n "$join_token_file" ]; }; then
			die_usage "--name, --join-token-file and --re-enroll only apply with --join"
		fi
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
	downloaded=$tmp_dir/$asset
	chmod 0700 "$downloaded"

	# Before a token is asked for, a binary is installed or a service touched,
	# the verified download (never an older agentsmith on PATH) says whether
	# this machine is already enrolled with the dashboard.
	if [ "$mode" != install ]; then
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
		if [ "$(id -u)" = 0 ]; then
			warn "running as root: this machine will enroll, but managed runners refuse to run as root, so no runner can be created here; run the installer as a regular account to get managed runners"
		fi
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

	choose_install_dir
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

	if [ "$mode" = join ]; then
		join_machine "$bin"
		install_service "$bin"
		if [ "$runner_failed" = 1 ]; then
			die "enrolled and the agent service is installed, but the runner was not created (see the warning above)"
		fi
		say "done; this machine should appear on the dashboard within 15 seconds"
	elif agent_service_exists; then
		say "note: an agent service is installed; the running agent keeps its old binary until it restarts (run: $bin upgrade)"
	fi
}

main "$@"
