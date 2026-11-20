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
# INSTALL_TEST_SYSTEM=1 also installs into the default system location. Use it
# only in a disposable container.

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

# --- sites served over HTTP -------------------------------------------------
www=$work/www
mkdir -p "$www"
cp -R "$dist" "$www/good"

cp -R "$dist" "$www/tampered"
awk -v f="$asset" '$2 == f { $1 = "0000000000000000000000000000000000000000000000000000000000000000" } { print $1 "  " $2 }' \
	"$dist/checksums.txt" >"$www/tampered/checksums.txt"

cp -R "$dist" "$www/missing"
awk -v f="$asset" '$2 != f' "$dist/checksums.txt" >"$www/missing/checksums.txt"

# A fake agentsmith served under every platform name: records its arguments
# and whether it saw the right token (never the token itself).
mkdir -p "$www/fake"
cat >"$work/fake-agentsmith" <<'EOF'
#!/bin/sh
log=${FAKE_LOG:?}
via=""
if [ "${FAKE_VIA_SUDO:-}" = 1 ]; then via="sudo "; fi
case "${1:-}" in
version)
	echo "agentsmith fake"
	;;
join)
	shift
	t=token-wrong
	if [ "${2:-}" = - ]; then
		IFS= read -r got || true
		if [ "$got" = "${FAKE_EXPECT_TOKEN:-}" ]; then t=token-ok; fi
	fi
	if [ -n "${AGENTSMITH_JOIN_TOKEN:-}" ]; then t="$t env-leaked"; fi
	echo "${via}join $t $*" >>"$log"
	if [ "${FAKE_JOIN_FAIL:-0}" = 1 ]; then
		echo "error: enroll: join token expired" >&2
		exit 1
	fi
	;;
service)
	if [ -n "${AGENTSMITH_JOIN_TOKEN:-}" ]; then t=token-leaked; else t=no-token; fi
	echo "${via}$* $t" >>"$log"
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
# FAKE_SUDO=nopasswd: behaves like passwordless sudo, minus the privileges.
# Anything else: every call fails like sudo without a terminal.
if [ "${FAKE_SUDO:-deny}" != nopasswd ]; then
	echo "sudo: a terminal is required to read the password" >&2
	exit 1
fi
if [ "${1:-}" = -n ]; then shift; fi
FAKE_VIA_SUDO=1 exec "$@"
EOF
chmod 0755 "$fakebin/sudo"

mkdir -p "$work/uname-os" "$work/uname-arch"
printf '#!/bin/sh\ncase "$1" in -s) echo FreeBSD ;; *) echo amd64 ;; esac\n' >"$work/uname-os/uname"
printf '#!/bin/sh\ncase "$1" in -s) echo Linux ;; *) echo riscv64 ;; esac\n' >"$work/uname-arch/uname"
chmod 0755 "$work/uname-os/uname" "$work/uname-arch/uname"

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
# Runs install.sh under $sh with fake sudo first on PATH. Sets $rc, $out
# (combined output) and $log (what the fake agentsmith recorded).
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
			set -- "$@" "$sh" "$installer"
			seen=1
		else
			set -- "$@" "$a"
		fi
	done
	if [ "$seen" = 0 ]; then
		set -- "$@" "$sh" "$installer"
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
	n=$((n + 1))
	mkdir "$work/bin.$n"
	echo "$work/bin.$n"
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
	cmp -s "$log" "$log.want"
}

no_token_in_output() {
	! has "$out" "$token"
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
	inst PATH="$work/uname-os:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir"
	check "rejects an unsupported OS" eval '[ "$rc" != 0 ] && has "$out" "unsupported operating system: FreeBSD"'

	dir=$(fresh_dir)
	inst PATH="$work/uname-arch:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir"
	check "rejects an unsupported CPU" eval '[ "$rc" != 0 ] && has "$out" "unsupported CPU architecture: riscv64"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir" -- --bogus
	check "rejects an unknown argument" eval '[ "$rc" != 0 ] && has "$out" "unknown argument: --bogus" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir" -- --name build-1
	check "rejects --name without --join" eval '[ "$rc" != 0 ] && nothing_installed "$dir"'

	inst -- --help
	check "--help" eval '[ "$rc" = 0 ] && has "$out" "--join URL"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join http://dashboard.example.com:7878
	check "--join without a token or a terminal fails before downloading" eval '[ "$rc" != 0 ] &&
		has "$out" "set AGENTSMITH_JOIN_TOKEN, or run from a terminal" && nothing_installed "$dir"'

	# No AGENTSMITH_JOIN_TOKEN but a terminal: install.sh prompts without echo.
	# script(1) gives it a pseudo-terminal; the token is typed after a delay so
	# it arrives after echo is off.
	if [ "$(id -u)" != 0 ] && command -v script >/dev/null 2>&1; then
		dir=$(fresh_dir)
		n=$((n + 1))
		out=$work/out.$n
		log=$work/log.$n
		: >"$log"
		ttyrun=$work/tty-run.$n.sh
		# shellcheck disable=SC2016 # expanded when the wrapper runs
		printf '#!/bin/sh\nexec "$TTY_SH" "$TTY_INSTALLER" --join https://dashboard.example.com\n' >"$ttyrun"
		set -- env PATH="$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
			FAKE_LOG="$log" FAKE_EXPECT_TOKEN="$token" TTY_SH="$sh" TTY_INSTALLER="$installer"
		rc=0
		if [ "$(uname -s)" = Darwin ]; then
			{ sleep 2; printf '%s\n' "$token"; } | "$@" script -q /dev/null sh "$ttyrun" >"$out" 2>&1 || rc=$?
		else
			{ sleep 2; printf '%s\n' "$token"; } | "$@" script -q -e -c "sh '$ttyrun'" /dev/null >"$out" 2>&1 || rc=$?
		fi
		check "--join without a token on a terminal: prompts without echo, token on stdin" eval '[ "$rc" = 0 ] &&
			has "$out" "Join token (input hidden)" && no_token_in_output &&
			log_is "join token-ok https://dashboard.example.com -" "service install agent no-token"'
	fi

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" -- --join dashboard.example.com
	check "--join rejects a URL without a scheme" eval '[ "$rc" != 0 ] && nothing_installed "$dir"'

	if [ "$(id -u)" != 0 ]; then
		dir=$(fresh_dir)
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_EXPECT_TOKEN="$token" \
			-- --join http://dashboard.example.com:7878 --allow-http --name build-1
		check "--join, no passwordless sudo: join then user service" eval '[ "$rc" = 0 ] && no_token_in_output &&
			log_is "join token-ok http://dashboard.example.com:7878 - --allow-http --name build-1" "service install agent no-token"'

		dir=$(fresh_dir)
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_EXPECT_TOKEN="$token" FAKE_SUDO=nopasswd \
			-- --join=https://dashboard.example.com
		check "--join, passwordless sudo: join then system service for this user" eval '[ "$rc" = 0 ] && no_token_in_output &&
			log_is "join token-ok https://dashboard.example.com -" "sudo service install agent --user $me no-token"'
	else
		dir=$(fresh_dir)
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_EXPECT_TOKEN="$token" \
			-- --join http://dashboard.example.com:7878 --allow-http --name build-1
		check "--join as root: join then system service" eval '[ "$rc" = 0 ] && no_token_in_output &&
			log_is "join token-ok http://dashboard.example.com:7878 - --allow-http --name build-1" "service install agent --user $me no-token"'
	fi

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_EXPECT_TOKEN="$token" FAKE_JOIN_FAIL=1 \
		-- --join https://dashboard.example.com
	check "a failed join exits non-zero and installs no service" eval '[ "$rc" != 0 ] && has "$out" "join failed" && has "$out" "join token expired" &&
		no_token_in_output && log_is "join token-ok https://dashboard.example.com -"'

	# The dashboard serves install.sh with one line inserted after the shebang.
	served=$work/served-install.sh
	{
		head -n 1 "$installer"
		printf "AGENTSMITH_BASE_URL='%s'\n" "$base/good"
		tail -n +2 "$installer"
	} >"$served"
	dir=$(fresh_dir)
	n=$((n + 1))
	out=$work/out.$n
	rc=0
	env PATH="$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/nope" AGENTSMITH_INSTALL_DIR="$dir" "$sh" "$served" >"$out" 2>&1 </dev/null || rc=$?
	check "served copy: inserted base URL wins over the environment" eval '[ "$rc" = 0 ] && installed_matches "$dir" "$dist/$asset"'

	dir=$(fresh_dir)
	n=$((n + 1))
	out=$work/out.$n
	rc=0
	env PATH="$fakebin:$PATH" AGENTSMITH_INSTALL_DIR="$dir" "$sh" -s <"$served" >"$out" 2>&1 || rc=$?
	check "served copy piped into sh -s" eval '[ "$rc" = 0 ] && installed_matches "$dir" "$dist/$asset"'

	# Default location without root, writable /usr/local or sudo: ~/.local/bin.
	if [ "$(id -u)" != 0 ] && [ ! -w /usr/local/bin ] && [ ! -w /usr/local ]; then
		home=$(fresh_dir)
		inst HOME="$home" AGENTSMITH_BASE_URL="$base/good"
		check "falls back to ~/.local/bin when sudo fails, with a PATH hint" eval '[ "$rc" = 0 ] &&
			installed_matches "$home/.local/bin" "$dist/$asset" && has "$out" "is not on your PATH"'
	fi

	if [ "${INSTALL_TEST_SYSTEM:-0}" = 1 ] && [ "$(id -u)" = 0 ]; then
		rm -f /usr/local/bin/agentsmith
		inst AGENTSMITH_BASE_URL="$base/good"
		check "as root: installs to /usr/local/bin" eval '[ "$rc" = 0 ] && installed_matches /usr/local/bin "$dist/$asset"'
		rm -f /usr/local/bin/agentsmith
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
