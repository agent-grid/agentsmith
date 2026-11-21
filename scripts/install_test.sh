#!/bin/sh
# shellcheck disable=SC2016,SC2034 # checks are single-quoted strings run by eval; they read rc, me, out, dir
# Tests scripts/install.sh against a throwaway HTTP server on 127.0.0.1.
#
#   make dist && sh scripts/install_test.sh [DIST_DIR]
#
# Needs python3 (for the HTTP server) and curl or wget (for install.sh). Runs
# every case under /bin/sh and, when installed, dash. It never installs a
# service and never calls the real sudo: --join cases use a fake agentsmith
# binary and a fake sudo that are put first on PATH.
#
# INSTALL_TEST_SYSTEM=1 also installs into /usr/local/bin and, as a regular
# user with passwordless sudo, through the real sudo. Use it only in a
# disposable container.

set -eu

root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
installer=$root/scripts/install.sh
dist=${1:-$root/dist}
[ -f "$dist/checksums.txt" ] || {
	echo "no $dist/checksums.txt; run make dist first" >&2
	exit 1
}
dist=$(CDPATH='' cd -- "$dist" && pwd)

work=$(mktemp -d "${TMPDIR:-/tmp}/agentsmith-install-test.XXXXXX")
server_pid=""
cleanup() {
	if [ -n "$server_pid" ]; then
		kill "$server_pid" 2>/dev/null || true
	fi
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

pass=0
fail=0
ok() {
	pass=$((pass + 1))
	printf 'ok    %s\n' "$1"
}
not_ok() { # label [output-file]
	fail=$((fail + 1))
	printf 'FAIL  %s\n' "$1"
	if [ -n "${2:-}" ] && [ -f "$2" ]; then
		sed 's/^/      | /' "$2"
	fi
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$@"
	else
		shasum -a 256 "$@"
	fi
}

# Platform as install.sh sees it, to name the expected asset.
case "$(uname -s)" in
Darwin) os=darwin ;;
*) os=linux ;;
esac
case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
*) arch=arm64 ;;
esac
if [ "$os" = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then
	arch=arm64
fi
asset=agentsmith-$os-$arch
me=$(id -un)
token=asj_TESTTOKENNOTREAL0000000000000000
# The fake agentsmith gets only a checksum of the token, so any environment
# variable that holds the token itself is a leak.
token_sum=$(printf '%s\n' "$token" | cksum)
url=https://dashboard.example.com

# --- sites served over HTTP -------------------------------------------------
www=$work/www
mkdir -p "$www"
cp -R "$dist" "$www/good"

cp -R "$dist" "$www/tampered"
awk -v f="$asset" '$2 == f { $1 = "0000000000000000000000000000000000000000000000000000000000000000" } { print $1 "  " $2 }' \
	"$dist/checksums.txt" >"$www/tampered/checksums.txt"

cp -R "$dist" "$www/missing"
awk -v f="$asset" '$2 != f' "$dist/checksums.txt" >"$www/missing/checksums.txt"

# A fake agentsmith served under every platform name. It records what it was
# asked to do, whether it read the right token on stdin, whether the token
# leaked into its environment, and whether AGENTSMITH_HOME reached it. Under
# the real sudo FAKE_LOG is dropped, so it then logs to $AGENTSMITH_HOME.
mkdir -p "$www/fake"
cat >"$work/fake-agentsmith" <<'EOF'
#!/bin/sh
log=${FAKE_LOG:-${AGENTSMITH_HOME:?}/fake.log}
mkdir -p "${log%/*}"
via=""
if [ "${FAKE_VIA_SUDO:-}" = 1 ] || [ -n "${SUDO_USER:-}" ]; then via="sudo "; fi
home=home-missing
if [ -n "${AGENTSMITH_HOME:-}" ] && [ "$AGENTSMITH_HOME" = "${FAKE_EXPECT_HOME:-$AGENTSMITH_HOME}" ]; then
	home=home-ok
fi
case "${1:-}" in
version)
	echo "agentsmith fake"
	;;
join)
	shift
	t=token-wrong
	got=""
	if [ "${2:-}" = - ]; then
		IFS= read -r got || true
		if [ "$(printf '%s\n' "$got" | cksum)" = "${FAKE_TOKEN_SUM:-}" ]; then t=token-ok; fi
	fi
	if [ -n "${AGENTSMITH_JOIN_TOKEN:-}" ] || { [ -n "$got" ] && env | grep -F -q -- "$got"; }; then
		t="$t env-leaked"
	fi
	echo "${via}join $t $home $*" >>"$log"
	case "${FAKE_JOIN_FAIL:-}" in
	token)
		echo "error: enroll: join token expired" >&2
		exit 1
		;;
	auth)
		echo "error: the server refused the join token" >&2
		exit 5
		;;
	runner)
		mkdir -p "$AGENTSMITH_HOME"
		echo '{"machine_id":"m-1"}' >"$AGENTSMITH_HOME/agent.json"
		echo "error: enrolled, but runner provisioning failed: registration token expired" >&2
		exit 1
		;;
	esac
	mkdir -p "$AGENTSMITH_HOME"
	echo '{"machine_id":"m-1"}' >"$AGENTSMITH_HOME/agent.json"
	;;
service)
	if [ -n "${AGENTSMITH_JOIN_TOKEN:-}" ]; then t=token-leaked; else t=no-token; fi
	echo "${via}$* $home $t" >>"$log"
	if [ "${FAKE_SERVICE_FAIL:-0}" = 1 ]; then
		echo "error: launchctl bootstrap failed" >&2
		exit 1
	fi
	;;
*)
	echo "fake agentsmith: unexpected $*" >>"$log"
	exit 2
	;;
esac
EOF
for t in darwin-amd64 darwin-arm64 linux-amd64 linux-arm64; do
	cp "$work/fake-agentsmith" "$www/fake/agentsmith-$t"
done
(cd "$www/fake" && sha256 agentsmith-* >checksums.txt)

# --- fake commands put first on PATH ------------------------------------------
fakebin=$work/fakebin
mkdir -p "$fakebin"
cat >"$fakebin/sudo" <<'EOF'
#!/bin/sh
# FAKE_SUDO=nopasswd: passwordless sudo, minus the privileges.
# FAKE_SUDO=listonly: `sudo -l` allows any command, but running one needs a
# password (sudoers with mixed rules). Anything else: every call needs a
# password.
if [ "${1:-}" = -n ]; then shift; fi
if [ "${1:-}" = -l ] && [ "${FAKE_SUDO:-deny}" != deny ]; then exit 0; fi
if [ "${FAKE_SUDO:-deny}" != nopasswd ]; then
	echo "sudo: a password is required" >&2
	exit 1
fi
FAKE_VIA_SUDO=1 exec "$@"
EOF
chmod 0755 "$fakebin/sudo"

# An ls that reports every path as root-owned and not group or world
# writable, to reach the system-service branch without being root.
mkdir -p "$work/rootls"
printf '#!/bin/sh\nfor a; do last=$a; done\necho "drwxr-xr-x  2 root  wheel  64 Jan  1 00:00 $last"\n' >"$work/rootls/ls"
chmod 0755 "$work/rootls/ls"

# An ls that shifts the inode it reports for /dev/fd/N by one, to stand in
# for a token file swapped between the checks and the open.
mkdir -p "$work/swapls"
real_ls=$(command -v ls)
{
	echo '#!/bin/sh'
	echo 'for a; do last=$a; done'
	echo 'case "$last" in'
	printf '/dev/fd/*) "%s" "$@" | awk '"'"'{ $1 = $1 + 1; print }'"'"' ;;\n' "$real_ls"
	printf '*) exec "%s" "$@" ;;\n' "$real_ls"
	echo 'esac'
} >"$work/swapls/ls"
chmod 0755 "$work/swapls/ls"

mkdir -p "$work/uname-os" "$work/uname-arch"
printf '#!/bin/sh\ncase "$1" in -s) echo FreeBSD ;; *) echo amd64 ;; esac\n' >"$work/uname-os/uname"
printf '#!/bin/sh\ncase "$1" in -s) echo Linux ;; *) echo riscv64 ;; esac\n' >"$work/uname-arch/uname"
chmod 0755 "$work/uname-os/uname" "$work/uname-arch/uname"

# A curl that records its arguments and fails, to check the HTTPS-only flags.
mkdir -p "$work/fakecurl"
printf '#!/bin/sh\necho "$*" >>"$FAKE_DL_LOG"\nexit 22\n' >"$work/fakecurl/curl"
chmod 0755 "$work/fakecurl/curl"

# PATHs without curl, with a wget that records its arguments and fails. Their
# --help output differs like GNU wget's and BusyBox wget's.
for kind in gnu busybox; do
	d=$work/nocurl-$kind
	mkdir -p "$d"
	for c in uname sysctl awk mktemp grep sha256sum shasum rm id cat tr; do
		p=$(command -v "$c" 2>/dev/null) && ln -s "$p" "$d/$c"
	done
	if [ "$kind" = gnu ]; then
		help='       --no-proxy                  explicitly turn off proxy'
	else
		help='Usage: wget [-cqS] [-O FILE] [-Y on/off] [-T SEC] URL...'
	fi
	{
		echo '#!/bin/sh'
		echo 'if [ "$1" = --help ]; then'
		printf "\techo '%s' >&2\n" "$help"
		echo '	exit 1'
		echo 'fi'
		echo 'echo "$*" >>"$FAKE_DL_LOG"'
		echo 'exit 1'
	} >"$d/wget"
	chmod 0755 "$d/wget"
done

# --- HTTP server ----------------------------------------------------------------
port=$(python3 -I -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
python3 -I -m http.server "$port" --bind 127.0.0.1 --directory "$www" >"$work/http.log" 2>&1 &
server_pid=$!
base=http://127.0.0.1:$port
python3 -I -c '
import sys, time, urllib.request
for _ in range(100):
    try:
        urllib.request.urlopen(sys.argv[1], timeout=1).read()
        sys.exit(0)
    except Exception:
        time.sleep(0.1)
sys.exit(1)' "$base/good/checksums.txt" || {
	echo "HTTP server did not start" >&2
	exit 1
}

# --- helpers --------------------------------------------------------------------
n=0
# inst [VAR=value ...] -- [install.sh args ...]
# Runs install.sh under $sh with fake sudo first on PATH and without a
# controlling terminal. Sets $rc, $out (combined output) and $log (what the
# fake agentsmith recorded). $sh_flags (e.g. -x) go to the shell.
sh_flags=""
inst() {
	n=$((n + 1))
	out=$work/out.$n
	log=$work/log.$n
	: >"$log"
	c=$#
	seen=0
	while [ "$c" -gt 0 ]; do
		a=$1
		shift
		c=$((c - 1))
		if [ "$seen" = 0 ] && [ "$a" = -- ]; then
			# shellcheck disable=SC2086 # sh_flags is a list of flags
			set -- "$@" "$sh" $sh_flags "$installer"
			seen=1
		else
			set -- "$@" "$a"
		fi
	done
	if [ "$seen" = 0 ]; then
		# shellcheck disable=SC2086
		set -- "$@" "$sh" $sh_flags "$installer"
	fi
	rc=0
	no_tty env PATH="$fakebin:$PATH" FAKE_LOG="$log" "$@" >"$out" 2>&1 </dev/null || rc=$?
}

# Runs a command in a new session, so it has no controlling terminal and
# install.sh cannot prompt even when this test runs in one.
no_tty() {
	python3 -I -c 'import os, sys; os.setsid(); os.execvp(sys.argv[1], sys.argv[1:])' "$@"
}

fresh_dir() {
	mktemp -d "$work/d.XXXXXX"
}

has() { # file fixed-string
	grep -F -q -- "$2" "$1"
}

check() { # label command...
	label="[$sh_name] $1"
	shift
	if "$@"; then ok "$label"; else not_ok "$label" "$out"; fi
}

installed_matches() { # dir file-in-site
	[ -x "$1/agentsmith" ] && cmp -s "$1/agentsmith" "$2"
}

nothing_installed() { # dir
	[ ! -e "$1/agentsmith" ]
}

log_is() { # expected-line ...
	printf '%s\n' "$@" >"$log.want"
	if cmp -s "$log" "$log.want"; then return 0; fi
	{
		echo "--- fake agentsmith log:"
		cat "$log"
		echo "--- expected:"
		cat "$log.want"
	} >>"$out"
	return 1
}

no_token_in_output() {
	! has "$out" "$token"
}

# Runs install.sh on a pseudo-terminal from script(1), feeding it the output
# of the command in $1 as keyboard input. Wrapper script and environment as for
# inst(). Sets $rc and $out.
on_tty() { # input-command wrapper-body [VAR=value ...]
	input=$1
	body=$2
	shift 2
	n=$((n + 1))
	out=$work/out.$n
	ttyrun=$work/tty-run.$n.sh
	printf '#!/bin/sh\n%s\n' "$body" >"$ttyrun"
	set -- env PATH="$fakebin:$PATH" TTY_SH="$sh" TTY_INSTALLER="$installer" "$@"
	rc=0
	if [ "$(uname -s)" = Darwin ]; then
		sh -c "$input" | "$@" script -q /dev/null sh "$ttyrun" >"$out" 2>&1 || rc=$?
	else
		sh -c "$input" | "$@" script -q -e -c "sh '$ttyrun'" /dev/null >"$out" 2>&1 || rc=$?
	fi
}

# --- cases ----------------------------------------------------------------------
shells=/bin/sh
if command -v dash >/dev/null 2>&1; then
	d=$(command -v dash)
	if [ "$d" != /bin/sh ] && ! cmp -s "$d" /bin/sh; then
		shells="$shells $d"
	fi
fi

for sh in $shells; do
	sh_name=$(basename "$sh")

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir"
	check "installs $asset and it runs" eval '[ "$rc" = 0 ] && installed_matches "$dir" "$dist/$asset" && "$dir/agentsmith" version >/dev/null && has "$out" "checksum ok"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/good/" AGENTSMITH_INSTALL_DIR="$dir/new/sub"
	check "trailing slash in base URL, creates install dir" eval '[ "$rc" = 0 ] && installed_matches "$dir/new/sub" "$dist/$asset"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/tampered" AGENTSMITH_INSTALL_DIR="$dir"
	check "refuses a checksum mismatch" eval '[ "$rc" != 0 ] && has "$out" "SHA-256 mismatch" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/missing" AGENTSMITH_INSTALL_DIR="$dir"
	check "refuses a missing checksum entry" eval '[ "$rc" != 0 ] && has "$out" "no single entry" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/nope" AGENTSMITH_INSTALL_DIR="$dir"
	check "fails on a download error" eval '[ "$rc" != 0 ] && has "$out" "download failed" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="ftp://example.com/dl" AGENTSMITH_INSTALL_DIR="$dir"
	check "rejects a non-http base URL" eval '[ "$rc" != 0 ] && has "$out" "must start with http"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/fakecurl:$fakebin:$PATH" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="https://downloads.example.com/agentsmith" AGENTSMITH_INSTALL_DIR="$dir"
	check "curl: an https base URL never redirects to http" eval '[ "$rc" != 0 ] && has "$dl" "--proto =https --proto-redir =https" &&
		! has "$dl" "--noproxy" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/fakecurl:$fakebin:$PATH" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="http://dashboard.example.com:7878/dl" AGENTSMITH_INSTALL_DIR="$dir"
	check "curl: a plain http base URL bypasses any proxy" eval '[ "$rc" != 0 ] && has "$dl" "--noproxy * " &&
		! has "$dl" "--proto" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/nocurl-gnu" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="https://downloads.example.com/agentsmith" AGENTSMITH_INSTALL_DIR="$dir"
	check "wget only: an https base URL is refused before any download" eval '[ "$rc" != 0 ] &&
		has "$out" "need curl to download over HTTPS" && [ ! -s "$dl" ] && nothing_installed "$dir"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/nocurl-gnu" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="http://dashboard.example.com:7878/dl" AGENTSMITH_INSTALL_DIR="$dir"
	check "GNU wget only: a plain http base URL downloads with --no-proxy" eval '[ "$rc" != 0 ] &&
		has "$dl" "--no-proxy" && ! has "$dl" "-Y off" && has "$dl" "http://dashboard.example.com:7878/dl/$asset" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/nocurl-busybox" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="http://dashboard.example.com:7878/dl" AGENTSMITH_INSTALL_DIR="$dir"
	check "BusyBox wget only: a plain http base URL downloads with -Y off" eval '[ "$rc" != 0 ] &&
		has "$dl" "-Y off" && ! has "$dl" "--no-proxy" && has "$dl" "http://dashboard.example.com:7878/dl/$asset" && nothing_installed "$dir"'

	# With whatever downloader this host has, a real install from the plain
	# http test server must not go through a configured (here: dead) proxy.
	dir=$(fresh_dir)
	inst http_proxy=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 ALL_PROXY=http://127.0.0.1:9 all_proxy=http://127.0.0.1:9 \
		no_proxy= NO_PROXY= AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir"
	check "a plain http install ignores a configured proxy (real downloader)" eval '[ "$rc" = 0 ] && installed_matches "$dir" "$dist/$asset"'

	dir=$(fresh_dir)
	inst PATH="$work/uname-os:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir"
	check "rejects an unsupported OS" eval '[ "$rc" != 0 ] && has "$out" "unsupported operating system: FreeBSD"'

	dir=$(fresh_dir)
	inst PATH="$work/uname-arch:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir"
	check "rejects an unsupported CPU" eval '[ "$rc" != 0 ] && has "$out" "unsupported CPU architecture: riscv64"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir" -- --bogus
	check "rejects an unknown argument with exit 2" eval '[ "$rc" = 2 ] && has "$out" "unexpected argument" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" "$token"
	check "a misplaced positional token is refused without repeating it" eval '[ "$rc" = 2 ] && no_token_in_output && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir" -- --join-token-file /dev/null
	check "rejects --join-token-file without --join with exit 2" eval '[ "$rc" = 2 ] && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir" -- --name build-1
	check "rejects --name without --join" eval '[ "$rc" != 0 ] && nothing_installed "$dir"'

	inst -- --help
	check "--help" eval '[ "$rc" = 0 ] && has "$out" "--join URL"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" -- --join ""
	check "rejects an empty --join URL" eval '[ "$rc" != 0 ] && has "$out" "--join needs an http" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" -- --join=
	check "rejects an empty --join= URL" eval '[ "$rc" != 0 ] && has "$out" "--join needs an http" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" -- --join dashboard.example.com
	check "--join rejects a URL without a scheme" eval '[ "$rc" != 0 ] && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url"
	check "--join without a token or a terminal fails before downloading" eval '[ "$rc" != 0 ] &&
		[ "$rc" = 2 ] && has "$out" "set AGENTSMITH_JOIN_TOKEN or pass --join-token-file" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" --join-token-file "$dir/nope"
	check "--join-token-file that does not exist fails with exit 2 before downloading, path not repeated" eval '[ "$rc" = 2 ] &&
		has "$out" "must name a regular file" && ! has "$out" "$dir/nope" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	tf=$(fresh_dir)/token
	printf '%s\n' "$token" >"$tf"
	chmod 600 "$tf"
	chmod 600 "$tf"
	ln -s "$tf" "$tf.link"
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" --join-token-file "$tf.link"
	check "--join-token-file refuses a symlink with exit 2" eval '[ "$rc" = 2 ] && has "$out" "not a symlink" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	tf=$(fresh_dir)/token
	printf '%s\n' "$token" >"$tf"
	chmod 644 "$tf"
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" --join-token-file "$tf"
	check "--join-token-file refuses a group/world-readable file with exit 2 before downloading" eval '[ "$rc" = 2 ] &&
		has "$out" "accessible to group or others" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	tf=$(fresh_dir)/token
	printf '%s\n' "$token" >"$tf"
	chmod 640 "$tf"
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" --join-token-file "$tf"
	check "--join-token-file refuses a group-readable file" eval '[ "$rc" = 2 ] && nothing_installed "$dir"'

	dir=$(fresh_dir)
	td=$(fresh_dir)
	printf '%s\n' "$token" >"$td/token"
	chmod 600 "$td/token"
	chmod 777 "$td"
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" --join-token-file "$td/token"
	chmod 700 "$td"
	check "--join-token-file in a directory others can write is refused" eval '[ "$rc" = 2 ] &&
		has "$out" "not be writable by group or others" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	td=$(fresh_dir)
	mkfifo "$td/token"
	chmod 600 "$td/token"
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" --join-token-file "$td/token"
	check "--join-token-file refuses a FIFO without blocking" eval '[ "$rc" = 2 ] && has "$out" "regular file" && nothing_installed "$dir"'

	# An ls that reports another inode for the open descriptor: the file was
	# swapped between the checks and the open.
	dir=$(fresh_dir)
	tf=$(fresh_dir)/token
	printf '%s\n' "$token" >"$tf"
	chmod 600 "$tf"
	inst PATH="$work/swapls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" --join-token-file "$tf"
	check "--join-token-file: a different file behind the open descriptor is refused" eval '[ "$rc" = 2 ] &&
		has "$out" "changed while it was read" && no_token_in_output && nothing_installed "$dir"'

	dir=$(fresh_dir)
	tf=$(fresh_dir)/token
	printf '%s\n' "$token" >"$tf"
	chmod 600 "$tf"
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" -- --join "$url" --join-token-file "$tf"
	check "AGENTSMITH_JOIN_TOKEN and --join-token-file together fail with exit 2" eval '[ "$rc" = 2 ] && has "$out" "not both" && nothing_installed "$dir"'

	if [ "$(id -u)" != 0 ]; then
		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" -- --join http://dashboard.example.com:7878 --allow-http --name build-1
		check "--join, no passwordless sudo: join then user service" eval '[ "$rc" = 0 ] && no_token_in_output && ! has "$out" "cannot open" &&
			log_is "join token-ok home-ok http://dashboard.example.com:7878 - --allow-http --name build-1" "service install agent home-ok no-token"'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=nopasswd -- --join="$url"
		check "--join, passwordless sudo but a user-owned binary: user service, never run as root" eval '[ "$rc" = 0 ] &&
			no_token_in_output && log_is "join token-ok home-ok $url -" "service install agent home-ok no-token"'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_EXPECT_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=nopasswd -- --join "$url"
		check "root-owned binary, sudo -n runs the command: system service for this user" eval '[ "$rc" = 0 ] &&
			no_token_in_output && log_is "join token-ok home-ok $url -" "sudo service install agent --user $me home-ok no-token"'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_EXPECT_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=listonly -- --join "$url"
		check "root-owned binary, sudo -l allows but sudo -n needs a password: falls back to a user service" eval '[ "$rc" = 0 ] &&
			has "$out" "installing a user service instead" && log_is "join token-ok home-ok $url -" "service install agent home-ok no-token"'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_EXPECT_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=nopasswd FAKE_SERVICE_FAIL=1 -- --join "$url"
		check "root-owned binary, the service install fails under sudo: stops with its error, no fallback" eval '[ "$rc" != 0 ] &&
			has "$out" "launchctl bootstrap failed" && has "$out" "service install failed" &&
			log_is "join token-ok home-ok $url -" "sudo service install agent --user $me home-ok no-token"'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_JOIN_FAIL=runner -- --join "$url"
		check "runner provisioning fails after enrolling: service installed, exits non-zero" eval '[ "$rc" != 0 ] &&
			has "$out" "enrolled, but creating its runner failed" && has "$out" "runner was not created" && no_token_in_output &&
			log_is "join token-ok home-ok $url -" "service install agent home-ok no-token"'
	else
		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" -- --join http://dashboard.example.com:7878 --allow-http --name build-1
		check "--join as root: warns about managed runners, enrolls, system service" eval '[ "$rc" = 0 ] && no_token_in_output &&
			has "$out" "managed runners refuse to run as root" &&
			log_is "join token-ok home-ok http://dashboard.example.com:7878 - --allow-http --name build-1" "service install agent --user $me home-ok no-token"'
	fi

	dir=$(fresh_dir)
	ah=$(fresh_dir)/agent-home
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
		AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_JOIN_FAIL=token -- --join "$url"
	check "a failed join exits non-zero and installs no service" eval '[ "$rc" != 0 ] && has "$out" "join failed" &&
		has "$out" "join token expired" && no_token_in_output && log_is "join token-ok home-ok $url -"'

	dir=$(fresh_dir)
	ah=$(fresh_dir)/agent-home
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
		AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_JOIN_FAIL=auth -- --join "$url"
	check "a join refused by the server passes exit 5 through and installs no service" eval '[ "$rc" = 5 ] &&
		has "$out" "join failed" && no_token_in_output && log_is "join token-ok home-ok $url -"'

	dir=$(fresh_dir)
	ah=$(fresh_dir)/agent-home
	tf=$(fresh_dir)/token
	printf '%s\n' "$token" >"$tf"
	chmod 600 "$tf"
	chmod 600 "$tf"
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
		FAKE_TOKEN_SUM="$token_sum" -- --join "$url" --join-token-file "$tf" --non-interactive
	if [ "$(id -u)" = 0 ]; then
		svc="service install agent --user $me home-ok no-token"
	else
		svc="service install agent home-ok no-token"
	fi
	check "--join-token-file: the token from the file goes to join on stdin" eval '[ "$rc" = 0 ] && no_token_in_output &&
		log_is "join token-ok home-ok $url -" "$svc"'

	dir=$(fresh_dir)
	ah=$(fresh_dir)/agent-home
	mkdir -p "$ah"
	echo '{"machine_id":"m-0"}' >"$ah/agent.json"
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
		AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_JOIN_FAIL=token -- --join "$url"
	check "a failed join with an older enrollment on disk installs no service" eval '[ "$rc" != 0 ] && has "$out" "join failed" &&
		log_is "join token-ok home-ok $url -"'

	# The token must not reach a child through an inherited, exported variable
	# of the same name, auto-export (sh -a) or shell tracing (sh -x).
	for flags in "" -a -x; do
		sh_flags=$flags
		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			join_token=stale AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" -- --join "$url"
		check "token stays out of child environments and output (sh ${flags:-without flags}, inherited join_token)" eval '[ "$rc" = 0 ] &&
			no_token_in_output && has "$log" "join token-ok home-ok" && ! has "$log" "leak"'
	done
	sh_flags=""

	# No AGENTSMITH_JOIN_TOKEN but a terminal: install.sh prompts without echo.
	# script(1) gives it a pseudo-terminal; the token is typed after a delay so
	# that it arrives after the prompt.
	script_path=$(command -v script 2>/dev/null || true)
	case "$(readlink -f "$script_path" 2>/dev/null || echo "$script_path")" in
	*busybox*) script_path="" ;;
	esac
	if [ -n "$script_path" ]; then
		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		log=$work/log.tty.$n
		: >"$log"
		on_tty "sleep 2; printf '%s\\n' '$token'" '"$TTY_SH" "$TTY_INSTALLER" --join https://dashboard.example.com' \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			FAKE_LOG="$log" FAKE_TOKEN_SUM="$token_sum"
		if [ "$(id -u)" = 0 ]; then
			svc="service install agent --user $me home-ok no-token"
		else
			svc="service install agent home-ok no-token"
		fi
		check "--join without a token on a terminal: prompts without echo, token on stdin" eval '[ "$rc" = 0 ] &&
			has "$out" "Join token (input hidden)" && no_token_in_output &&
			log_is "join token-ok home-ok https://dashboard.example.com -" "$svc"'

		dir=$(fresh_dir)
		on_tty "sleep 1" '"$TTY_SH" "$TTY_INSTALLER" --join https://dashboard.example.com --non-interactive' \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir"
		check "--non-interactive on a terminal: no prompt, fails with exit 2" eval '! has "$out" "Join token (input hidden)" &&
			has "$out" "--join needs a join token" && nothing_installed "$dir"'

		dir=$(fresh_dir)
		on_tty "sleep 1" '"$TTY_SH" "$TTY_INSTALLER" --join https://dashboard.example.com' \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_NONINTERACTIVE=1
		check "AGENTSMITH_NONINTERACTIVE=1 on a terminal: no prompt" eval '! has "$out" "Join token (input hidden)" &&
			has "$out" "--join needs a join token" && nothing_installed "$dir"'

		# Ctrl-C at the prompt: the installer exits and the terminal echoes again.
		dir=$(fresh_dir)
		on_tty "sleep 2; printf '\\003'; sleep 2" "trap ':' INT
\"\$TTY_SH\" \"\$TTY_INSTALLER\" --join https://dashboard.example.com
echo \"installer exit \$?\"
echo STTY:
stty -a" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir"
		check "Ctrl-C at the token prompt restores terminal echo" eval '! has "$out" "installer exit 0" &&
			sed -n "/^STTY:/,\$p" "$out" | grep -E -q "(^|[[:space:]])echo([[:space:]]|\$)" && nothing_installed "$dir"'
	else
		echo "skip  [$sh_name] terminal prompt cases: util-linux or BSD script(1) not installed"
	fi

	# The dashboard serves install.sh with its marker line replaced (every line
	# that contains the marker, as the server does) or a line inserted after
	# the shebang.
	marker='@@BASE_URL@@'
	out=$work/marker.out
	grep -c -F -- "$marker" "$installer" >"$out" || true
	check "the base URL marker is on exactly one line" eval '[ "$(cat "$out")" = 1 ] && [ "$(sed -n 2p "$installer")" = "# $marker" ]'
	for how in replace insert; do
		served=$work/served-$how.sh
		if [ "$how" = replace ]; then
			awk -v m="$marker" -v line="AGENTSMITH_BASE_URL='$base/good'" '{ if (index($0, m)) print line; else print }' "$installer" >"$served"
		else
			{
				head -n 1 "$installer"
				printf "AGENTSMITH_BASE_URL='%s'\\n" "$base/good"
				tail -n +2 "$installer"
			} >"$served"
		fi
		dir=$(fresh_dir)
		n=$((n + 1))
		out=$work/out.$n
		rc=0
		no_tty env PATH="$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/nope" AGENTSMITH_INSTALL_DIR="$dir" "$sh" "$served" >"$out" 2>&1 </dev/null || rc=$?
		check "served copy ($how): the served base URL wins over the environment" eval '[ "$rc" = 0 ] && installed_matches "$dir" "$dist/$asset"'

		dir=$(fresh_dir)
		n=$((n + 1))
		out=$work/out.$n
		rc=0
		no_tty env PATH="$fakebin:$PATH" AGENTSMITH_INSTALL_DIR="$dir" "$sh" -s <"$served" >"$out" 2>&1 || rc=$?
		check "served copy ($how) piped into sh -s" eval '[ "$rc" = 0 ] && installed_matches "$dir" "$dist/$asset"'
	done

	# Default location without root, writable /usr/local or sudo: ~/.local/bin.
	if [ "$(id -u)" != 0 ] && [ ! -w /usr/local/bin ] && [ ! -w /usr/local ]; then
		home=$(fresh_dir)
		inst HOME="$home" AGENTSMITH_BASE_URL="$base/good"
		check "falls back to ~/.local/bin when sudo fails, with a PATH hint" eval '[ "$rc" = 0 ] &&
			installed_matches "$home/.local/bin" "$dist/$asset" && has "$out" "is not on your PATH"'
	fi

	# Real system locations, only in a disposable container, and never over an
	# existing installation.
	if [ "${INSTALL_TEST_SYSTEM:-0}" = 1 ]; then
		if [ -e /usr/local/bin/agentsmith ]; then
			echo "skip  [$sh_name] system install cases: /usr/local/bin/agentsmith already exists"
		elif [ "$(id -u)" = 0 ]; then
			inst AGENTSMITH_BASE_URL="$base/good"
			check "as root: installs to /usr/local/bin" eval '[ "$rc" = 0 ] && installed_matches /usr/local/bin "$dist/$asset"'
			rm -f /usr/local/bin/agentsmith
		elif sudo -n true 2>/dev/null; then
			# Real sudo: the binary lands in root-owned /usr/local/bin, so the
			# agent gets a system service with AGENTSMITH_HOME passed through.
			ah=$(fresh_dir)/agent-home
			n=$((n + 1))
			out=$work/out.$n
			rc=0
			no_tty env AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" \
				FAKE_TOKEN_SUM="$token_sum" "$sh" "$installer" --join "$url" >"$out" 2>&1 </dev/null || rc=$?
			log=$ah/fake.log
			check "real sudo, root-owned binary: system service for this user, AGENTSMITH_HOME kept" eval '[ "$rc" = 0 ] &&
				no_token_in_output && log_is "join token-ok home-ok $url -" "sudo service install agent --user $me home-ok no-token"'
			sudo -n rm -f /usr/local/bin/agentsmith
		fi
	fi
done

if command -v shellcheck >/dev/null 2>&1; then
	out=$work/shellcheck.out
	sh_name=shellcheck
	check "install.sh and install_test.sh are shellcheck clean" eval 'shellcheck -s sh "$installer" "$root/scripts/install_test.sh" >"$out" 2>&1'
else
	echo "skip  shellcheck not installed"
fi

printf '\n%d passed, %d failed (shells: %s)\n' "$pass" "$fail" "$shells"
[ "$fail" = 0 ]
