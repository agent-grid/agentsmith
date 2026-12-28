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
proxy_pid=""
cleanup() {
	if [ -n "$server_pid" ]; then
		kill "$server_pid" 2>/dev/null || true
	fi
	if [ -n "$proxy_pid" ]; then
		kill "$proxy_pid" 2>/dev/null || true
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
case "$0" in
*/.agentsmith-install-*) from=protected-copy ;;
*) from=download ;;
esac
case "${1:-}" in
version)
	echo "agentsmith fake"
	;;
join)
	shift
	if [ "${1:-}" = --check ]; then
		shift
		echo "check $* from=$from" >>"$log.check"
		echo "${FAKE_CHECK:-none}"
		exit "${FAKE_CHECK_RC:-0}"
	fi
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
	# Whether join holds a terminal: a controlling one (can it open
	# /dev/tty?) or any of its descriptors.
	if (: </dev/tty) 2>/dev/null; then c=ctty-yes; else c=ctty-none; fi
	if [ -t 0 ] || [ -t 1 ] || [ -t 2 ]; then f=fd-tty; else f=fd-none; fi
	echo "$c $f" >>"$log.ctty"
	if [ -n "${ROOT_ONLY_SECRET:-}" ]; then e=env-root; else e=env-clean; fi
	if (: <&7) 2>/dev/null; then o=fd7-open; else o=fd7-closed; fi
	echo "$e $o" >>"$log.env"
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
	echo "Enrollment saved." >&2
	;;
upgrade)
	if [ -n "${AGENTSMITH_JOIN_TOKEN:-}" ] || env | grep -q asj_; then t=token-leaked; else t=no-token; fi
	echo "${via}$* $t from=$from" >>"$log"
	exit "${FAKE_UPGRADE_RC:-0}"
	;;
server)
	# `server init --data-dir D ...` writes a server.json with a public_url
	# and prints a password, like the real one; nothing else is done.
	echo "${via}$* $home" >>"$log"
	if [ "${2:-}" = init ]; then
		d="" prev=""
		for a; do
			if [ "$prev" = --data-dir ]; then d=$a; fi
			prev=$a
		done
		mkdir -p "${d:?}"
		printf '{\n  "public_url": "http://dashboard.example.com:7878"\n}\n' >"$d/server.json"
		echo "AgentSmith server initialised in $d"
		echo
		echo "  Password:  FAKEPASSWORDNOTREAL"
		echo
		echo "Start the server with: agentsmith server run --data-dir $d"
	fi
	;;
service)
	if [ -n "${AGENTSMITH_JOIN_TOKEN:-}" ]; then t=token-leaked; else t=no-token; fi
	echo "${via}$* $home $t" >>"$log"
	if [ "${FAKE_SERVICE_FAIL:-0}" = 1 ]; then
		echo "error: launchctl bootstrap failed" >&2
		exit 1
	fi
	# FAKE_SERVICE_TERM=1: the run is interrupted here (TERM to the whole
	# process group, as a terminal's kill or Ctrl-C would reach it).
	if [ "${FAKE_SERVICE_TERM:-0}" = 1 ]; then
		kill -TERM 0
		sleep 5
	fi
	;;
agent)
	# `agent provision allow ENTRY` (as root) and `agent provision list`.
	echo "${via}$* from=$from" >>"$log"
	if [ "${2:-}" = provision ] && [ "${3:-}" = list ]; then
		echo "This machine will accept runner orders for: acme/web, acme-labs"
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
fake_sum=$(sha256 "$www/fake/$asset" | awk '{ print $1 }')

# The whole release as --server stages it: the four fake binaries, install.sh
# and a checksums.txt listing all five (as a GitHub release's does).
mkdir -p "$www/release"
cp "$www/fake"/agentsmith-* "$www/release/"
cp "$installer" "$www/release/install.sh"
(cd "$www/release" && sha256 agentsmith-* install.sh >checksums.txt)
# The same release whose checksums.txt does not list install.sh.
cp -R "$www/release" "$www/release-noinst"
awk '$2 != "install.sh"' "$www/release/checksums.txt" >"$www/release-noinst/checksums.txt"

# A script that must never run: the first-hop cases serve it behind a
# redirect, and the redirect's own body does the same.
mkdir -p "$www/evil"
printf '#!/bin/sh\ntouch "$FIRST_HOP_MARKER"\n' >"$www/evil/install.sh"

# --- fake commands put first on PATH ------------------------------------------
fakebin=$work/fakebin
mkdir -p "$fakebin"
cat >"$fakebin/sudo" <<'EOF'
#!/bin/sh
# FAKE_SUDO=nopasswd: passwordless sudo, minus the privileges.
# FAKE_SUDO=listonly: `sudo -l` allows any command, and an interactive sudo
# runs it (the password was typed), but `sudo -n` needs a password (sudoers
# with mixed rules). FAKE_SUDO=none: not in sudoers, even with the
# password. Anything else: every call needs a password. `sudo -v` succeeds
# when a command would run.
nonint=0
if [ "${1:-}" = -n ]; then
	nonint=1
	shift
fi
if [ "${FAKE_SUDO:-deny}" = none ]; then
	echo "fakeuser is not in the sudoers file." >&2
	exit 1
fi
if [ "${1:-}" = -v ]; then
	case "${FAKE_SUDO:-deny}:$nonint" in
	nopasswd:* | listonly:0) exit 0 ;;
	esac
	echo "sudo: a password is required" >&2
	exit 1
fi
# `sudo -l -U NAME` (root asking about NAME): FAKE_SUDO_USER may use sudo, for
# all commands or what FAKE_SUDO_RULES lists; FAKE_SUDO_LIST=error makes the
# lookup itself fail.
if [ "${1:-}" = -l ] && [ "${2:-}" = -U ] && [ "${FAKE_SUDO_LIST:-}" = error ]; then
	echo "sudo: unable to read the sudoers file" >&2
	exit 1
fi
if [ "${1:-}" = -l ] && [ "${2:-}" = -U ]; then
	if [ "${FAKE_SUDO_USER:-}" = "$3" ]; then
		echo "Matching Defaults entries for $3 on test:"
		echo "    env_reset, mail_badpass"
		echo
		echo "User $3 may run the following commands on test:"
		printf '%s\n' "${FAKE_SUDO_RULES:-    (ALL) ALL}"
	else
		echo "User $3 is not allowed to run sudo on test."
	fi
	exit 0
fi
if [ "${1:-}" = -l ] && [ "${FAKE_SUDO:-deny}" != deny ]; then exit 0; fi
if [ "${FAKE_SUDO:-deny}" = listonly ] && [ "$nonint" = 0 ]; then
	FAKE_VIA_SUDO=1 exec "$@"
fi
if [ "${FAKE_SUDO:-deny}" != nopasswd ]; then
	echo "sudo: a password is required" >&2
	exit 1
fi
# sudo -u NAME -- CMD: as that account, through the fake runuser (fakeroot).
if [ "${1:-}" = -u ]; then
	echo "sudo -u $2" >>"${FAKE_LOG:?}.acct"
	a=$2
	shift 2
	[ "${1:-}" = -- ] && shift
	exec runuser -u "$a" -- "$@"
fi
FAKE_VIA_SUDO=1 exec "$@"
EOF
chmod 0755 "$fakebin/sudo"

# A tailscale that reports a documentation address (TEST-NET-1).
printf '#!/bin/sh\n[ "$*" = "ip -4" ] && echo 192.0.2.10\n' >"$fakebin/tailscale"
chmod 0755 "$fakebin/tailscale"

# An install that drops -o and -g (the test is not root). With
# FAKE_INSTALL_SWAP=1 the protected copy gets other bytes than the verified
# file, as if the file had been swapped between the check and the copy.
cat >"$fakebin/install" <<'EOF'
#!/bin/sh
c=$#
while [ "$c" -gt 0 ]; do
	a=$1
	shift
	c=$((c - 1))
	case "$a" in
	-o | -g)
		shift
		c=$((c - 1))
		;;
	*) set -- "$@" "$a" ;;
	esac
done
dest=""
for a; do dest=$a; done
/usr/bin/install "$@" || exit
case "$dest" in
*/.agentsmith-install-*)
	if [ "${FAKE_INSTALL_SWAP:-0}" = 1 ]; then printf 'swapped\n' >>"$dest"; fi
	;;
esac
EOF
chmod 0755 "$fakebin/install"

# An ls that reports every path as owned by root (uid 0) and closed to group
# and others, to reach the root-only branches without being root. Paths in
# FAKE_LS_KEEP (colon-separated) keep their real mode bits; paths in
# FAKE_LS_ACL are shown with an ACL ("+" after the mode); paths in
# FAKE_LS_OTHER are owned by uid 4242, another account; paths in
# FAKE_LS_XATTR show "@" (extended attributes), and paths in
# FAKE_LS_ACL_WRITE list an ACL entry granting another account write
# under `ls -e` (macOS).
mkdir -p "$work/rootls"
cat >"$work/rootls/ls" <<'EOF'
#!/bin/sh
last=""
for a; do last=$a; done
case "${1:-}" in -*i*) mi=2 ;; *) mi=1 ;; esac
case "${1:-}" in -*n*) owner=0 ;; *) owner=root ;; esac
case "${1:-}" in -*e*) eflag=1 ;; *) eflag=0 ;; esac
/bin/ls "$@" | awk -v mi="$mi" -v owner="$owner" -v keep=":${FAKE_LS_KEEP:-}:" -v acl=":${FAKE_LS_ACL:-}:" -v other=":${FAKE_LS_OTHER:-}:" -v xattr=":${FAKE_LS_XATTR:-}:" -v aclw=":${FAKE_LS_ACL_WRITE:-}:" -v eflag="$eflag" -v path="$last" 'NR > 1 { print; next } {
	if (index(keep, ":" path ":") == 0) {
		m = $mi
		$mi = substr(m, 1, 5) "-" substr(m, 7, 2) "-" substr(m, 10)
	}
	if (index(acl, ":" path ":") != 0) {
		$mi = substr($mi, 1, 10) "+"
	}
	$(mi + 2) = owner
	$(mi + 3) = owner
	if (index(other, ":" path ":") != 0) {
		$(mi + 2) = 4242
	}
	if (index(xattr, ":" path ":") != 0) {
		$mi = substr($mi, 1, 10) "@"
	}
	print
	if (eflag && index(aclw, ":" path ":") != 0) {
		print " 0: user:mallory allow write,append"
	}
}'
EOF
chmod 0755 "$work/rootls/ls"

# An id that says this shell is root (uid 0), to run the installer's direct
# root branch (no sudo) without being root.
mkdir -p "$work/fakeroot"
# A fake root: `id -u` is 0 (FAKE_UID: a sudo user's ID instead). Accounts come from a small database
# (FAKE_ACCT_DB, default $FAKE_LOG.acctdb; lines name:uid:groups:home, the
# first group primary) that the fake useradd appends to. useradd, runuser
# and chown record what they were asked in $FAKE_LOG.acct; chown changes
# nothing (the test is not root).
cat >"$work/fakeroot/id" <<'EOF'
#!/bin/sh
db=${FAKE_ACCT_DB:-${FAKE_LOG:-/nonexistent}.acctdb}
look() { awk -F: -v n="$1" '$1 == n { print; exit }' "$db" 2>/dev/null; }
if [ "$#" = 1 ] && [ "$1" = -u ]; then echo "${FAKE_UID:-0}"; exit 0; fi
if [ "$#" = 2 ]; then
	case "$1" in
	-u | -G | -Gn | -gn)
		l=$(look "$2")
		[ -n "$l" ] || { echo "id: $2: no such user" >&2; exit 1; }
		case "$1" in
		-u | -G) printf '%s\n' "$l" | cut -d: -f2 ;;
		-Gn) printf '%s\n' "$l" | cut -d: -f3 | tr , ' ' ;;
		-gn) printf '%s\n' "$l" | cut -d: -f3 | cut -d, -f1 ;;
		esac
		exit 0
		;;
	esac
fi
exec /usr/bin/id "$@"
EOF
cat >"$work/fakeroot/getent" <<'EOF'
#!/bin/sh
db=${FAKE_ACCT_DB:-${FAKE_LOG:-/nonexistent}.acctdb}
[ "$1" = passwd ] || exit 2
awk -F: -v n="$2" '$1 == n { print $1 ":x:" $2 ":" $2 "::" $4 ":/bin/false"; found = 1; exit } END { exit !found }' "$db" 2>/dev/null
EOF
cat >"$work/fakeroot/useradd" <<'EOF'
#!/bin/sh
db=${FAKE_ACCT_DB:-${FAKE_LOG:-/nonexistent}.acctdb}
echo "useradd $*" >>"${FAKE_LOG:?}.acct"
home="" name=""
while [ $# -gt 0 ]; do
	case "$1" in
	--home-dir) home=$2; shift 2 ;;
	--shell | --comment) shift 2 ;;
	-*) shift ;;
	*) name=$1; shift ;;
	esac
done
echo "$name:990:$name:$home" >>"$db"
EOF
cat >"$work/fakeroot/runuser" <<'EOF'
#!/bin/sh
[ "$1" = -u ] || exit 2
echo "runuser $2" >>"${FAKE_LOG:?}.acct"
shift 2
[ "$1" = -- ] && shift
# The installer runs the step under env -i: keep that, and add back only the
# test's FAKE_* knobs, never root's environment.
# The test's PATH replaces the installer's minimal one, so the fake ls (root
# ownership) and the other fakes still apply.
if [ "$1" = env ] && [ "$2" = -i ]; then
	shift 2
	test_path=$PATH
	n=$#
	while [ "$n" -gt 0 ]; do
		a=$1
		shift
		n=$((n - 1))
		case "$a" in
		PATH=*) set -- "$@" "PATH=$test_path" ;;
		*) set -- "$@" "$a" ;;
		esac
	done
	exec env -i FAKE_LOG="$FAKE_LOG" FAKE_TOKEN_SUM="${FAKE_TOKEN_SUM:-}" FAKE_EXPECT_HOME="${FAKE_EXPECT_HOME:-}" \
		FAKE_JOIN_FAIL="${FAKE_JOIN_FAIL:-}" FAKE_CHECK="${FAKE_CHECK:-}" FAKE_LS_KEEP="${FAKE_LS_KEEP:-}" FAKE_LS_ACL="${FAKE_LS_ACL:-}" \
		FAKE_CHMOD_FAIL="${FAKE_CHMOD_FAIL:-}" "$@"
fi
exec "$@"
EOF
cat >"$work/fakeroot/chown" <<'EOF'
#!/bin/sh
# Records whether the installer's marker was already in place when the home
# was handed to the account.
for last; do :; done
if [ -f "$last/.agentsmith-installer-account" ]; then m=marker-before; else m=marker-missing; fi
echo "chown $* $m" >>"${FAKE_LOG:?}.acct"
EOF
# A chmod that fails when its arguments contain FAKE_CHMOD_FAIL, to break a
# step midway.
cat >"$work/fakeroot/chmod" <<'EOF'
#!/bin/sh
if [ -n "${FAKE_CHMOD_FAIL:-}" ]; then
	case "$*" in *"$FAKE_CHMOD_FAIL"*) echo "chmod: injected failure" >&2; exit 1 ;; esac
fi
exec /bin/chmod "$@"
EOF
chmod 0755 "$work/fakeroot/chmod"
chmod 0755 "$work/fakeroot/id" "$work/fakeroot/getent" "$work/fakeroot/useradd" "$work/fakeroot/runuser" "$work/fakeroot/chown"

# An older agentsmith on PATH that knows neither join --check nor upgrade.
mkdir -p "$work/oldbin"
printf '#!/bin/sh\necho "OLD $*" >>"$FAKE_LOG"\nexit 2\n' >"$work/oldbin/agentsmith"
chmod 0755 "$work/oldbin/agentsmith"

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
# Prints the ports a server wrote to FILE once it was bound. The servers bind
# port 0 themselves and keep it: a port picked here and bound again later could
# be taken by another process in between.
ports_from() { # file
	i=0
	until [ -s "$1" ]; do
		i=$((i + 1))
		[ "$i" -lt 100 ] || return 1
		sleep 0.1
	done
	cat "$1"
}
# Serves $www; /redir/<path> answers 302 to http://localhost:<port>/<path>,
# another origin, with a body that must never run either. /noloc/<path>
# answers 302 without a Location header and the real file as its body, so
# only the status shows that the download failed. It also holds a second port,
# the local end of an open connection, so connecting to it is refused at once
# (macOS drops, not refuses, connections to a bound socket that never listens).
cat >"$work/server.py" <<'EOF'
import functools, http.server, os, socket, sys
ports, root = sys.argv[1], sys.argv[2]
class Handler(http.server.SimpleHTTPRequestHandler):
    def do_GET(self):
        if self.path.startswith("/redir/"):
            body = b'touch "$FIRST_HOP_MARKER"\n'
            self.send_response(302)
            self.send_header("Location", "http://localhost:%d/%s" % (port, self.path[len("/redir/"):]))
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        if self.path.startswith("/noloc/"):
            try:
                with open(root + "/" + self.path[len("/noloc/"):], "rb") as f:
                    body = f.read()
            except OSError:
                body = b""
            self.send_response(302)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        super().do_GET()
server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(Handler, directory=root))
port = server.server_address[1]
held = socket.socket()
held.bind(("127.0.0.1", 0))
held.listen(1)
closed = socket.create_connection(held.getsockname())
with open(ports + ".tmp", "w") as f:
    f.write("%d %d\n" % (port, closed.getsockname()[1]))
os.rename(ports + ".tmp", ports)
server.serve_forever()
EOF
python3 -I "$work/server.py" "$work/server.ports" "$www" >"$work/http.log" 2>&1 &
server_pid=$!
ports=$(ports_from "$work/server.ports") || {
	echo "HTTP server did not start" >&2
	exit 1
}
port=${ports% *}
closed=${ports#* }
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
	no_tty env PATH="$fakebin:$PATH" FAKE_LOG="$log" AGENTSMITH_INSTALLER_TEST_SBIN="$work/fakeroot" "$@" >"$out" 2>&1 </dev/null || rc=$?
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
# Input commands for on_tty. The keyboard must not race the installer:
# prompt_wait waits (up to 30 s) for the token prompt in the captured output
# ($TTY_OUT), which is printed after echo is off, and sends nothing if it
# never comes. done_wait then keeps the terminal's input open until the
# wrapper has finished (its TTY-DONE line, up to 60 s): BSD script(1) can
# drop typed input that is still unread when its stdin closes.
prompt_wait='i=0; until grep -q "Join token (input hidden)" "$TTY_OUT" 2>/dev/null; do i=$((i + 1)); [ "$i" -le 300 ] || exit 0; sleep 0.1; done'
done_wait='i=0; until grep -q "^TTY-DONE" "$TTY_OUT" 2>/dev/null; do i=$((i + 1)); [ "$i" -le 600 ] || exit 0; sleep 0.1; done'

on_tty() { # input-command wrapper-body [VAR=value ...]
	input=$1
	body=$2
	shift 2
	n=$((n + 1))
	out=$work/out.$n
	ttyrun=$work/tty-run.$n.sh
	printf '#!/bin/sh\n%s\nst=$?\necho TTY-DONE\nexit "$st"\n' "$body" >"$ttyrun"
	set -- env PATH="$fakebin:$PATH" AGENTSMITH_INSTALLER_TEST_SBIN="$work/fakeroot" TTY_SH="$sh" TTY_INSTALLER="$installer" "$@"
	rc=0
	if [ "$(uname -s)" = Darwin ]; then
		TTY_OUT=$out sh -c "$input" | "$@" script -q /dev/null sh "$ttyrun" >"$out" 2>&1 || rc=$?
	else
		TTY_OUT=$out sh -c "$input" | "$@" script -q -e -c "sh '$ttyrun'" /dev/null >"$out" 2>&1 || rc=$?
	fi
}

# A recording proxy: logs every request to a proxy it gets and answers 502. The
# join link cases point http_proxy, HTTP_PROXY and ALL_PROXY at it; nothing may
# reach it (SPEC.md §4, rule T1). A request to a proxy names a whole URL, or is
# a CONNECT. Another job on this machine may ask this port for a plain path,
# meant for a server that had the port before: that does not count.
cat >"$work/proxy.py" <<'EOF'
import http.server, os, sys
ports, logf = sys.argv[1], sys.argv[2]
class Handler(http.server.BaseHTTPRequestHandler):
    def record(self):
        if self.command == "CONNECT" or "://" in self.path:
            with open(logf, "a") as f:
                f.write(self.command + " " + self.path + "\n")
        self.send_response(502)
        self.send_header("Content-Length", "0")
        self.end_headers()
    do_GET = do_HEAD = do_POST = do_CONNECT = record
    def log_message(self, *a):
        pass
server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(ports + ".tmp", "w") as f:
    f.write("%d\n" % server.server_address[1])
os.rename(ports + ".tmp", ports)
server.serve_forever()
EOF
: >"$work/proxy.log"
python3 -I "$work/proxy.py" "$work/proxy.ports" "$work/proxy.log" >/dev/null 2>&1 &
proxy_pid=$!
pport=$(ports_from "$work/proxy.ports") || {
	echo "recording proxy did not start" >&2
	exit 1
}
proxy=http://127.0.0.1:$pport

# Join link (GET /join/<code>): the server serves install.sh with line 2
# replaced by these presets. preset_script FILE URL ALLOW_HTTP builds that.
code=asc_testcodetestcode
code_sum=$(printf '%s\n' "$code" | cksum)
preset_script() { # file dashboard-url allow-http(0|1)
	l2="set +x; AGENTSMITH_BASE_URL='$base/fake'; as_preset_join='$2'"
	if [ "$3" = 1 ]; then l2="$l2; as_preset_allow_http=1"; fi
	l2="$l2; as_preset_token='$code'"
	awk -v l="$l2" 'NR == 2 { print l; next } { print }' "$installer" >"$1"
}
mkdir -p "$www/preset"
preset_script "$www/preset/join.sh" http://dashboard.example.com:7878 1
preset_script "$work/preset-https.sh" "$url" 0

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


	# --- reaching the dashboard ---------------------------------------------
	out=$work/curl-timeouts.out
	grep -n 'curl -' "$installer" | grep -v '^[0-9]*:[[:space:]]*#' | grep -v -- '--connect-timeout 10' >"$out" || true
	check "every curl in install.sh has --connect-timeout 10" eval '[ ! -s "$out" ]'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="http://127.0.0.1:$closed/dl" AGENTSMITH_INSTALL_DIR="$dir"
	check "an unreachable dashboard stops at once with one line naming it" eval '[ "$rc" != 0 ] && nothing_installed "$dir" &&
		has "$out" "Can'"'"'t reach the dashboard at http://127.0.0.1:$closed. Is this machine on the same network (Tailscale)?"'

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
	check "curl: a preset https base URL follows no redirect at all" eval '[ "$rc" != 0 ] && has "$dl" "--proto =https -L --max-redirs 0" &&
		! has "$dl" "--noproxy" && ! has "$dl" "-fsSL" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/fakecurl:$fakebin:$PATH" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL= AGENTSMITH_INSTALL_DIR="$dir"
	check "curl: the GitHub release keeps HTTPS-only redirects" eval '[ "$rc" != 0 ] && has "$dl" "--proto =https --proto-redir =https" &&
		has "$dl" "https://github.com/agent-grid/agentsmith/releases/latest/download/$asset" && ! has "$dl" "--max-redirs" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/fakecurl:$fakebin:$PATH" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="http://dashboard.example.com:7878/dl" AGENTSMITH_INSTALL_DIR="$dir"
	check "curl: a plain http base URL bypasses any proxy and follows no redirect" eval '[ "$rc" != 0 ] && has "$dl" "--noproxy * -L --max-redirs 0 " &&
		! has "$dl" "--proto" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/nocurl-gnu" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="https://downloads.example.com/agentsmith" AGENTSMITH_INSTALL_DIR="$dir"
	check "wget only: an https base URL is refused before any download" eval '[ "$rc" != 0 ] &&
		has "$out" "need curl to download over HTTPS" && [ ! -s "$dl" ] && nothing_installed "$dir"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/nocurl-gnu" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="http://dashboard.example.com:7878/dl" AGENTSMITH_INSTALL_DIR="$dir"
	check "GNU wget only: a plain http base URL downloads with --no-proxy and no redirect" eval '[ "$rc" != 0 ] &&
		has "$dl" "--no-proxy --max-redirect=0" && ! has "$dl" "-Y off" && has "$dl" "http://dashboard.example.com:7878/dl/$asset" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	dl=$work/dl.$n
	inst PATH="$work/nocurl-busybox" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="http://dashboard.example.com:7878/dl" AGENTSMITH_INSTALL_DIR="$dir"
	check "BusyBox wget only: a preset base URL is refused, since it cannot refuse redirects" eval '[ "$rc" != 0 ] &&
		has "$out" "BusyBox wget cannot refuse a redirect" && [ ! -s "$dl" ] && nothing_installed "$dir"'

	# With whatever downloader this host has, a real install from the plain
	# http test server must not go through a configured (here: dead) proxy.
	dir=$(fresh_dir)
	inst http_proxy="http://127.0.0.1:$closed" HTTP_PROXY="http://127.0.0.1:$closed" ALL_PROXY="http://127.0.0.1:$closed" all_proxy="http://127.0.0.1:$closed" \
		no_proxy= NO_PROXY= AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir"
	check "a plain http install ignores a configured proxy (real downloader)" eval '[ "$rc" = 0 ] && installed_matches "$dir" "$dist/$asset"'

	# Finding 1: every download stays on the origin the dashboard preset.
	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/redir/good" AGENTSMITH_INSTALL_DIR="$dir"
	check "a preset base URL that redirects off its origin installs nothing (real downloader)" eval '[ "$rc" != 0 ] &&
		has "$out" "download failed" && nothing_installed "$dir"'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/noloc/good" AGENTSMITH_INSTALL_DIR="$dir"
	check "a preset base URL answering 302 without Location (real file as body) installs nothing (real downloader)" eval '[ "$rc" != 0 ] &&
		has "$out" "download failed" && nothing_installed "$dir"'

	# GNU wget fails on any 3xx with --max-redirect=0; checked when the host
	# has a real GNU wget.
	real_wget=$(command -v wget 2>/dev/null || true)
	if [ -n "$real_wget" ] && "$real_wget" --help 2>&1 | grep -q -- --no-proxy; then
		d=$work/gnuwget-only
		if [ ! -d "$d" ]; then
			mkdir -p "$d"
			for c in uname sysctl awk mktemp grep sha256sum shasum rm id cat tr chmod ls od dirname install mkdir; do
				p=$(command -v "$c" 2>/dev/null) && ln -s "$p" "$d/$c"
			done
			ln -s "$real_wget" "$d/wget"
		fi
		for path in noloc redir; do
			dir=$(fresh_dir)
			inst PATH="$d" AGENTSMITH_BASE_URL="$base/$path/good" AGENTSMITH_INSTALL_DIR="$dir"
			check "GNU wget: a preset base URL answering a 302 ($path) installs nothing" eval '[ "$rc" != 0 ] && nothing_installed "$dir"'
		done
	else
		echo "skip  [$sh_name] GNU wget 302 cases: GNU wget not installed"
	fi

	# Finding 1, first hop: the command the dashboard shows runs the script
	# only when it was fetched in full from that origin. A redirect (its body
	# and its target) never runs. The positive control proves the harness.
	if command -v curl >/dev/null 2>&1; then
		for target in redir/evil evil; do
			marker=$work/first-hop.$n.$(echo "$target" | tr / -)
			n=$((n + 1))
			out=$work/out.$n
			rc=0
			FIRST_HOP_MARKER=$marker "$sh" -c 'as_sh=$(curl -fsS --noproxy "*" -L --max-redirs 0 "$1/install.sh") &&
				printf "%s\n" "$as_sh" | sh -s -- --upgrade "$2"' sh "$base/$target" "$base" >"$out" 2>&1 || rc=$?
			if [ "$target" = evil ]; then
				check "first hop control: a script fetched from the origin runs" eval '[ "$rc" = 0 ] && [ -e "$marker" ]'
			else
				check "first hop: a redirected install.sh is never run, nor the redirect body" eval '[ "$rc" != 0 ] && [ ! -e "$marker" ]'
			fi
		done
	else
		echo "skip  [$sh_name] first-hop cases: curl not installed"
	fi

	# With --join or --upgrade nothing is fetched over plain HTTP without
	# --allow-http (loopback aside, as for the agent).
	for flag in --join --upgrade; do
		dir=$(fresh_dir)
		dl=$work/dl.$n
		inst PATH="$work/fakecurl:$fakebin:$PATH" FAKE_DL_LOG="$dl" AGENTSMITH_BASE_URL="http://dashboard.example.com:7878/dl" \
			AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" -- "$flag" http://dashboard.example.com:7878
		check "$flag: plain HTTP without --allow-http fetches nothing" eval '[ "$rc" != 0 ] && has "$out" "Nothing was downloaded" &&
			[ ! -s "$dl" ] && nothing_installed "$dir"'
	done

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

	# --provision-allow (SPEC.md §3.5): only with --join, entries checked
	# before anything is downloaded.
	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir" -- --provision-allow acme/web
	check "rejects --provision-allow without --join with exit 2" eval '[ "$rc" = 2 ] && has "$out" "only applies with --join" && nothing_installed "$dir"'
	for bad in 'acme/web;id' '-acme' 'acme,,web' 'acme web' ',acme'; do
		dir=$(fresh_dir)
		inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" --provision-allow "$bad"
		check "rejects --provision-allow '$bad' with exit 2" eval '[ "$rc" = 2 ] && has "$out" "owner/repo or owner entries" && nothing_installed "$dir"'
	done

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
	check "--join without a token or a terminal fails with exit 2 before installing anything" eval '[ "$rc" = 2 ] &&
		has "$out" "set AGENTSMITH_JOIN_TOKEN or pass --join-token-file" && nothing_installed "$dir" && [ ! -s "$log" ]'

	dir=$(fresh_dir)
	inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- --join "$url" --join-token-file "$dir/nope"
	check "--join-token-file that does not exist fails with exit 2 before installing, path not repeated" eval '[ "$rc" = 2 ] &&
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
	check "--join-token-file refuses a group/world-readable file with exit 2 before installing" eval '[ "$rc" = 2 ] &&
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

		# --provision-allow (SPEC.md §3.5), applied: root writes each entry
		# with the root-owned, checked binary, an owner entry gets the trust
		# note, and the installer prints what the machine accepts.
		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_EXPECT_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=nopasswd -- --join "$url" --provision-allow acme/web,acme-labs
		check "--provision-allow with a root-owned binary: root allows each entry and the accepted repos are printed" eval '[ "$rc" = 0 ] &&
			no_token_in_output && grep -q "^sudo agent provision allow acme/web from=" "$log" &&
			grep -q "^sudo agent provision allow acme-labs from=" "$log" &&
			has "$out" "allowing acme-labs trusts every repo admin in acme-labs" &&
			has "$out" "This machine will accept runner orders for: acme/web, acme-labs"'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" -- --join "$url" --provision-allow acme/web
		check "--provision-allow with a user-owned binary: joins, warns with the sudo command, allows nothing" eval '[ "$rc" = 0 ] &&
			has "$out" "runner orders were not allowed" && has "$out" "agent provision allow ENTRY" && ! grep -q "provision allow" "$log"'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_EXPECT_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=listonly -- --join "$url"
		check "root-owned install dir, no terminal and sudo needs a password: stops, nothing installed or run" eval '[ "$rc" != 0 ] &&
			nothing_installed "$dir" && [ ! -s "$log" ] && [ -z "$(ls -A "$dir")" ]'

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

		# --- an enrolled machine (join --check) ---------------------------------
		enrolled_home() { # sets $ah with an agent.json and $ah_sum
			ah=$(fresh_dir)/agent-home
			mkdir -p "$ah"
			echo '{"machine_id":"m-0","server_url":"https://dashboard.example.com"}' >"$ah/agent.json"
			ah_sum=$(cksum <"$ah/agent.json")
		}
		agent_json_unchanged() {
			[ "$(cksum <"$ah/agent.json")" = "$ah_sum" ]
		}

		dir=$(fresh_dir)
		enrolled_home
		inst PATH="$work/oldbin:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_EXPECT_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" FAKE_CHECK=enrolled -- --join "$url"
		check "--join on an enrolled machine: no token used, no enroll, upgrade runs, agent.json unchanged" eval '[ "$rc" = 0 ] &&
			no_token_in_output && has "$out" "join token was not used and will expire" && has "$out" "no runner was created" &&
			log_is "upgrade --server $url --sha256 $fake_sum --binary $dir/agentsmith no-token from=download" && agent_json_unchanged && nothing_installed "$dir" &&
			has "$log.check" "check $url from=download"'

		dir=$(fresh_dir)
		enrolled_home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_CHECK=enrolled -- --join "$url"
		check "--join on an enrolled machine without a token or a terminal: no prompt, upgrades" eval '[ "$rc" = 0 ] &&
			! has "$out" "Join token" && log_is "upgrade --server $url --sha256 $fake_sum --binary $dir/agentsmith no-token from=download" && agent_json_unchanged'

		dir=$(fresh_dir)
		enrolled_home
		inst PATH="$work/oldbin:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_CHECK=enrolled -- --upgrade http://dashboard.example.com:7878 --allow-http --allow-downgrade
		check "--upgrade: the downloaded binary drives, not an older agentsmith on PATH" eval '[ "$rc" = 0 ] &&
			log_is "upgrade --server http://dashboard.example.com:7878 --sha256 $fake_sum --allow-http --allow-downgrade --binary $dir/agentsmith no-token from=download" &&
			has "$log.check" "check http://dashboard.example.com:7878 --allow-http from=download" && agent_json_unchanged'

		dir=$(fresh_dir)
		enrolled_home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_CHECK=enrolled FAKE_UPGRADE_RC=3 -- --upgrade "$url"
		check "--upgrade passes on the upgrade exit code" eval '[ "$rc" = 3 ] && has "$out" "did not complete (exit 3)"'

		for state in none other revoked unverified; do
			dir=$(fresh_dir)
			enrolled_home
			inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_CHECK=$state \
				AGENTSMITH_JOIN_TOKEN="$token" -- --upgrade "$url"
			check "--upgrade on a machine that is $state fails and changes nothing" eval '[ "$rc" != 0 ] &&
				has "$out" "not enrolled with $url ($state)" && [ ! -s "$log" ] && agent_json_unchanged && nothing_installed "$dir"'
		done

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_CHECK=revoked -- --join "$url"
		check "--join on a revoked machine enrolls" eval '[ "$rc" = 0 ] && no_token_in_output &&
			log_is "join token-ok home-ok $url -" "service install agent home-ok no-token"'

		dir=$(fresh_dir)
		enrolled_home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_CHECK=unverified -- --join "$url"
		check "--join on an unverified machine stops and changes nothing" eval '[ "$rc" != 0 ] && has "$out" "keeps its identity" &&
			has "$out" "--re-enroll" && [ ! -s "$log" ] && agent_json_unchanged && nothing_installed "$dir" && no_token_in_output'

		dir=$(fresh_dir)
		enrolled_home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_CHECK=other -- --join "$url"
		check "--join on a machine enrolled elsewhere stops without --re-enroll" eval '[ "$rc" != 0 ] && has "$out" "another server" &&
			[ ! -s "$log" ] && agent_json_unchanged && nothing_installed "$dir"'

		dir=$(fresh_dir)
		enrolled_home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_CHECK=other -- --join "$url" --re-enroll
		check "--join --re-enroll on a machine enrolled elsewhere enrolls again" eval '[ "$rc" = 0 ] &&
			log_is "join token-ok home-ok $url - --re-enroll" "service install agent home-ok no-token"'

		dir=$(fresh_dir)
		enrolled_home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_CHECK_RC=1 -- --upgrade "$url"
		check "a failed enrollment check stops and changes nothing" eval '[ "$rc" != 0 ] && has "$out" "could not tell whether" &&
			[ ! -s "$log" ] && agent_json_unchanged'

		# A token file is read only when the machine needs a token: on an
		# enrolled machine even a FIFO (which would block a read) is never
		# opened.
		dir=$(fresh_dir)
		enrolled_home
		td=$(fresh_dir)
		mkfifo "$td/token"
		chmod 600 "$td/token"
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_CHECK=enrolled \
			-- --join "$url" --join-token-file "$td/token" --non-interactive
		check "--join-token-file is never read on an enrolled machine; it upgrades" eval '[ "$rc" = 0 ] &&
			log_is "upgrade --server $url --sha256 $fake_sum --binary $dir/agentsmith no-token from=download" && agent_json_unchanged'

		# --upgrade with --non-interactive: no prompt, and a join token left in
		# the environment is never used or passed on.
		dir=$(fresh_dir)
		enrolled_home
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_CHECK=enrolled \
			AGENTSMITH_JOIN_TOKEN="$token" -- --upgrade "$url" --non-interactive
		check "--upgrade --non-interactive: no prompt, the join token in the environment is unused, upgrade runs" eval '[ "$rc" = 0 ] &&
			no_token_in_output && ! has "$out" "Join token" &&
			log_is "upgrade --server $url --sha256 $fake_sum --binary $dir/agentsmith no-token from=download" && agent_json_unchanged'

		for bad in "--upgrade $url --join-token-file /dev/null" "--upgrade $url --re-enroll" "--upgrade $url --name build-1" \
			"--join $url --allow-downgrade" "--allow-downgrade" "--re-enroll" "--join $url --upgrade $url"; do
			dir=$(fresh_dir)
			# shellcheck disable=SC2086 # $bad is a list of arguments
			inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" -- $bad
			check "usage error exits 2 before any download: $bad" eval '[ "$rc" = 2 ] && nothing_installed "$dir" && [ ! -s "$log" ] && [ ! -s "$log.check" ]'
		done

		# Non-interactive root steps use sudo -n: a sudo that needs a password
		# stops the upgrade before anything is copied or run.
		dir=$(fresh_dir)
		enrolled_home
		inst PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_SUDO=listonly FAKE_CHECK=enrolled AGENTSMITH_NONINTERACTIVE=1 -- --upgrade "$url"
		check "non-interactive root upgrade runs root steps with sudo -n; a password prompt stops it" eval '[ "$rc" != 0 ] &&
			has "$out" "with sudo -n" && [ ! -s "$log" ] && [ -z "$(ls -A "$dir")" ] && agent_json_unchanged'

		# --- Finding 2: root runs only bytes it has checked ---------------------
		# The fake ls makes $dir and its ancestors look root-owned, so these
		# reach the root branches through the fake sudo.
		dir=$(fresh_dir)
		pdir=$(CDPATH='' cd -P -- "$dir" && pwd -P)
		enrolled_home
		inst PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_SUDO=nopasswd FAKE_CHECK=enrolled -- --upgrade "$url"
		check "root upgrade: only the hashed protected copy in the install directory runs, then it is removed" eval '[ "$rc" = 0 ] &&
			log_is "sudo upgrade --server $url --sha256 $fake_sum --binary $pdir/agentsmith no-token from=protected-copy" &&
			[ -z "$(ls -A "$dir")" ] && agent_json_unchanged'

		dir=$(fresh_dir)
		enrolled_home
		inst PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_SUDO=nopasswd FAKE_CHECK=enrolled FAKE_INSTALL_SWAP=1 -- --upgrade "$url"
		check "root upgrade: a file swapped between verification and the protected copy is caught and never run" eval '[ "$rc" != 0 ] &&
			has "$out" "does not have the verified SHA-256" && [ ! -s "$log" ] && [ -z "$(ls -A "$dir")" ]'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
			FAKE_EXPECT_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=nopasswd FAKE_INSTALL_SWAP=1 -- --join "$url"
		check "root fresh install: a swapped protected copy is caught; nothing installed, no join" eval '[ "$rc" != 0 ] &&
			has "$out" "does not have the verified SHA-256" && [ ! -s "$log" ] && [ -z "$(ls -A "$dir")" ]'

		parent=$(fresh_dir)
		chmod 0775 "$parent"
		pparent=$(CDPATH='' cd -P -- "$parent" && pwd -P)
		dir=$parent/bin
		mkdir "$dir"
		enrolled_home
		inst PATH="$work/rootls:$fakebin:$PATH" FAKE_LS_KEEP="$pparent" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
			AGENTSMITH_HOME="$ah" FAKE_SUDO=nopasswd FAKE_CHECK=enrolled -- --upgrade "$url"
		check "root upgrade: a group-writable ancestor directory is refused before any copy" eval '[ "$rc" != 0 ] &&
			has "$out" "every directory from / down must be owned by root" && [ ! -s "$log" ] && [ -z "$(ls -A "$dir")" ]'

		parent=$(fresh_dir)
		pparent=$(CDPATH='' cd -P -- "$parent" && pwd -P)
		dir=$parent/bin
		mkdir "$dir"
		enrolled_home
		inst PATH="$work/rootls:$fakebin:$PATH" FAKE_LS_ACL="$pparent" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
			AGENTSMITH_HOME="$ah" FAKE_SUDO=nopasswd FAKE_CHECK=enrolled -- --upgrade "$url"
		check "root upgrade: an ancestor directory with an ACL is refused before any copy" eval '[ "$rc" != 0 ] &&
			has "$out" "every directory from / down must be owned by root" && [ ! -s "$log" ] && [ -z "$(ls -A "$dir")" ]'

		# Direct root (id -u says 0, no sudo): the enrollment probe runs only
		# from the protected, rehashed copy in the install directory, never
		# from the temporary directory, and every copy is gone afterwards.
		dir=$(fresh_dir)
		pdir=$(CDPATH='' cd -P -- "$dir" && pwd -P)
		enrolled_home
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
			AGENTSMITH_HOME="$ah" FAKE_SUDO=deny FAKE_CHECK=enrolled -- --upgrade "$url"
		check "direct root upgrade: join --check and upgrade run only from protected copies, both removed" eval '[ "$rc" = 0 ] &&
			has "$log.check" "check $url from=protected-copy" && ! has "$log.check" "from=download" &&
			log_is "upgrade --server $url --sha256 $fake_sum --binary $pdir/agentsmith no-token from=protected-copy" &&
			[ -z "$(ls -A "$dir")" ] && agent_json_unchanged'

		dir=$(fresh_dir)
		enrolled_home
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
			AGENTSMITH_HOME="$ah" FAKE_SUDO=deny FAKE_CHECK=enrolled FAKE_CHECK_RC=1 -- --upgrade "$url"
		check "direct root: a failed probe leaves no protected copy behind and runs nothing else" eval '[ "$rc" != 0 ] &&
			has "$log.check" "from=protected-copy" && ! has "$log.check" "from=download" && [ ! -s "$log" ] && [ -z "$(ls -A "$dir")" ]'

		dir=$(fresh_dir)
		enrolled_home
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
			AGENTSMITH_HOME="$ah" FAKE_SUDO=deny FAKE_CHECK=enrolled FAKE_INSTALL_SWAP=1 -- --upgrade "$url"
		check "direct root: a swapped probe copy is caught before it runs" eval '[ "$rc" != 0 ] &&
			has "$out" "does not have the verified SHA-256" && [ ! -s "$log.check" ] && [ ! -s "$log" ] && [ -z "$(ls -A "$dir")" ]'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
			AGENTSMITH_ACCOUNT_HOME="$(fresh_dir)/svc" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" \
			FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=deny -- --join "$url"
		check "direct root join: probe from the protected copy, then a checked install and the agent account's system service" eval '[ "$rc" = 0 ] &&
			has "$log.check" "from=protected-copy" && ! has "$log.check" "from=download" && installed_matches "$dir" "$www/fake/$asset" &&
			[ "$(ls -A "$dir")" = agentsmith ] && no_token_in_output &&
			log_is "join token-ok home-ok $url -" "service install agent --user agentsmith home-ok no-token"'

		# --- root --join: the agent's own account ---------------------------

		# On root's terminal, the step run as the account has no controlling
		# terminal and no terminal descriptor (no TIOCSTI into root's
		# terminal), and the token still arrives on stdin.
		dir=$(fresh_dir)
		svc=$(fresh_dir)/svc
		log=$work/log.roottty.$n
		: >"$log"
		on_tty "$done_wait" '"$TTY_SH" "$TTY_INSTALLER" --join https://dashboard.example.com' \
			PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" AGENTSMITH_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=deny FAKE_LOG="$log"
		check "root join on a terminal: the account's step has no controlling terminal, the token arrives" eval '[ "$rc" = 0 ] &&
			has "$log.acct" "runuser agentsmith" && [ "$(cat "$log.ctty")" = "ctty-none fd-none" ] &&
			log_is "join token-ok home-ok https://dashboard.example.com -" "service install agent --user agentsmith home-ok no-token" &&
			has "$out" "Enrollment saved." && no_token_in_output'

		installed_line="agentsmith: Installed: agent runs as 'agentsmith' (no sudo); runners will run as this account."

		dir=$(fresh_dir)
		svc=$(fresh_dir)/svc
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" AGENTSMITH_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=deny -- --join "$url"
		check "root join: creates 'agentsmith', enrolls as it (token on stdin) and installs its system service" eval '[ "$rc" = 0 ] &&
			no_token_in_output && has "$log.acct" "useradd --system --user-group --home-dir $svc --no-create-home" &&
			has "$log.acct" "chown -h agentsmith:agentsmith $svc marker-before" && has "$log.acct" "runuser agentsmith" &&
			[ "$(LC_ALL=C /bin/ls -ld "$svc" | cut -c1-10)" = drwxr-x--- ] &&
			log_is "join token-ok home-ok $url -" "service install agent --user agentsmith home-ok no-token" &&
			[ "$(tail -n 1 "$out")" = "$installed_line" ]'

		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.$n.db
		echo "agentsmith:990:agentsmith:$svc" >"$db"
		: >"$svc/.agentsmith-installer-account"
		chmod 0600 "$svc/.agentsmith-installer-account"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=deny -- --join "$url"
		check "root join: an 'agentsmith' account this installer made (its marker) is used again" eval '[ "$rc" = 0 ] &&
			! has "$log.acct" "useradd" && has "$log.acct" "runuser agentsmith" &&
			log_is "join token-ok home-ok $url -" "service install agent --user agentsmith home-ok no-token" && [ "$(tail -n 1 "$out")" = "$installed_line" ]'

		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.$n.db
		echo "agentsmith:990:agentsmith:$svc" >"$db"
		: >"$svc/.agentsmith-installer-account"
		chmod 0600 "$svc/.agentsmith-installer-account"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" FAKE_SUDO_USER=agentsmith \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url"
		check "root join: an existing 'agentsmith' with sudo rights is refused in one line; nothing installed or enrolled" eval '[ "$rc" != 0 ] &&
			has "$out" "the account '"'"'agentsmith'"'"' can run commands with sudo" && nothing_installed "$dir" && [ ! -s "$log" ] && no_token_in_output'

		# The one rule of the local pause (SPEC.md §3.10) is no reason to refuse;
		# anything besides it, or a wider form of it, is.
		pause_rule="    (root) NOPASSWD: sha256:0a1b2c3d4e5f /usr/local/libexec/agentsmith-pause"
		for rules in "$pause_rule \"\"" "$pause_rule \\\"\\\""; do
			dir=$(fresh_dir)
			inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" FAKE_SUDO_USER=agentsmith FAKE_SUDO_RULES="$rules" \
				AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
				AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=deny -- --join "$url"
			check "root join: an 'agentsmith' that may only run the local pause's command is used again: ${rules##* }" eval '[ "$rc" = 0 ] &&
				log_is "join token-ok home-ok $url -" "service install agent --user agentsmith home-ok no-token"'
		done
		for rules in "$pause_rule" "$pause_rule -x" "$pause_rule \"\", /bin/sh" "    (root) NOPASSWD: /usr/local/libexec/agentsmith-pause \"\"" \
			"    (ALL) NOPASSWD: sha256:0a1b /usr/local/libexec/agentsmith-pause \"\"" "$pause_rule \"\"
    (ALL) ALL" "    (ALL) ALL
$pause_rule \"\""; do
			dir=$(fresh_dir)
			inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" FAKE_SUDO_USER=agentsmith FAKE_SUDO_RULES="$rules" \
				AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url"
			check "root join: an 'agentsmith' that may do more than that is refused: $(printf '%s' "$rules" | tr '\n' ';')" eval '[ "$rc" != 0 ] &&
				has "$out" "the account '"'"'agentsmith'"'"' can run commands with sudo" && nothing_installed "$dir" && [ ! -s "$log" ]'
		done

		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.$n.db
		echo "builder:991:builder,sudo:$svc" >"$db"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url" --user builder
		check "root join --user: an account in the sudo group is refused" eval '[ "$rc" != 0 ] &&
			has "$out" "is in the '"'"'sudo'"'"' group" && nothing_installed "$dir" && [ ! -s "$log" ]'

		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.$n.db
		echo "builder:991:builder:$svc" >"$db"
		mkdir -p "$svc/.ssh"
		echo "ssh-ed25519 AAAATESTKEYNOTREAL test" >"$svc/.ssh/authorized_keys"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url" --user builder
		check "root join --user: an account with SSH login keys is refused" eval '[ "$rc" != 0 ] &&
			has "$out" "has SSH login keys" && nothing_installed "$dir" && [ ! -s "$log" ]'

		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.$n.db
		echo "builder:991:builder:$svc" >"$db"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=deny -- --join "$url" --user builder
		check "root join --user builder: enrolls and runs as builder" eval '[ "$rc" = 0 ] && ! has "$log.acct" "useradd" &&
			has "$log.acct" "runuser builder" && log_is "join token-ok home-ok $url -" "service install agent --user builder home-ok no-token" &&
			has "$out" "Installed: agent runs as '"'"'builder'"'"'; runners will run as this account." && ! has "$out" "(no sudo)"'

		# A fresh root install, then a repeat join, then --upgrade: the agent
		# refuses its account's files to root, so the probe asks as the account.
		dir=$(fresh_dir)
		svc=$(fresh_dir)/svc
		db=$work/acct.seq.$n.db
		: >"$db"
		seq_home=$(fresh_dir)
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$seq_home" FAKE_ACCT_DB="$db" AGENTSMITH_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=deny -- --join "$url"
		first_rc=$rc
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$seq_home" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_CHECK=enrolled FAKE_SUDO=deny -- --join "$url"
		check "root: a repeat join after a dedicated-account install asks as the account, then upgrades" eval '[ "$first_rc" = 0 ] &&
			[ "$rc" = 0 ] && has "$out" "already enrolled" && has "$log.acct" "runuser agentsmith" &&
			has "$log.check" "check $url from=protected-copy" && has "$log" "upgrade --server $url" && ! has "$log" "join token-ok"'
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$seq_home" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_CHECK=enrolled FAKE_SUDO=deny -- --upgrade "$url"
		check "root --upgrade after a dedicated-account install: the probe runs as the account, the upgrade completes" eval '[ "$rc" = 0 ] &&
			has "$log.acct" "runuser agentsmith" && has "$log.check" "check $url from=protected-copy" &&
			has "$log" "upgrade --server $url" && [ -z "$(ls -A "$dir" | grep -v "^agentsmith$")" ]'

		# --upgrade as root with AGENTSMITH_HOME set: the override stays, and
		# the probe still runs as the account.
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$seq_home" FAKE_ACCT_DB="$db" AGENTSMITH_HOME="$svc/.agentsmith" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_CHECK=enrolled FAKE_SUDO=deny -- --upgrade "$url"
		check "root --upgrade with AGENTSMITH_HOME: the probe runs as the account, the upgrade completes" eval '[ "$rc" = 0 ] &&
			has "$log.acct" "runuser agentsmith" && has "$log.check" "check $url from=protected-copy" && has "$log" "upgrade --server $url"'

		# A repeat join after a --user install: the installed service names
		# its account, and the probe runs as that one, not 'agentsmith'.
		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.user.$n.db
		echo "builder:991:builder:$svc" >"$db"
		troot=$(fresh_dir)
		mkdir -p "$troot/etc/systemd/system"
		printf '[Service]\nUser=builder\n' >"$troot/etc/systemd/system/agentsmith-agent.service"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" AGENTSMITH_INSTALLER_TEST_ROOT="$troot" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_CHECK=enrolled FAKE_SUDO=deny -- --join "$url"
		check "root: a repeat join after a --user install probes as that account and upgrades" eval '[ "$rc" = 0 ] &&
			has "$out" "already enrolled" && has "$log.acct" "runuser builder" && ! has "$log.acct" "useradd" &&
			! has "$log.acct" "runuser agentsmith" && has "$log" "upgrade --server $url"'

		# M1: an 'agentsmith' account the installer did not make is never taken over.
		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.$n.db
		echo "agentsmith:990:agentsmith:$svc" >"$db"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url"
		check "root join: an existing 'agentsmith' account without the installer's marker is refused" eval '[ "$rc" != 0 ] &&
			has "$out" "an '"'"'agentsmith'"'"' account already exists; rerun with --user NAME to choose a dedicated account" &&
			nothing_installed "$dir" && [ ! -s "$log" ] && ! has "$log.acct" "runuser"'

		# M1: an account that runs a dashboard is refused, even marked, even with --user.
		for how in marked explicit; do
			dir=$(fresh_dir)
			svc=$(fresh_dir)
			db=$work/acct.$n.db
			echo "agentsmith:990:agentsmith:$svc" >"$db"
			mkdir -p "$svc/.agentsmith/server"
			: >"$svc/.agentsmith/server/server.json"
			: >"$svc/.agentsmith-installer-account"
			chmod 0600 "$svc/.agentsmith-installer-account"
			if [ "$how" = explicit ]; then set -- --user agentsmith; else set --; fi
			inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
				AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url" "$@"
			check "root join ($how): the dashboard's own account is refused" eval '[ "$rc" != 0 ] &&
				has "$out" "runs an AgentSmith dashboard" && nothing_installed "$dir" && [ ! -s "$log" ]'
		done
		set --

		# L2: the account's step gets a fresh environment and no descriptor above 2.
		dir=$(fresh_dir)
		svc=$(fresh_dir)/svc
		printf '#!/bin/sh\nexec 7</dev/null\nexec "$REAL_SH" "$REAL_INSTALLER" "$@"\n' >"$work/fd7-wrapper.sh"
		real_installer=$installer
		installer=$work/fd7-wrapper.sh
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" AGENTSMITH_ACCOUNT_HOME="$svc" \
			REAL_SH="$sh" REAL_INSTALLER="$real_installer" ROOT_ONLY_SECRET=cloud-credential-test \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=deny -- --join "$url"
		installer=$real_installer
		check "root join: the account's step gets none of root's environment and no extra descriptors" eval '[ "$rc" = 0 ] &&
			[ "$(cat "$log.env")" = "env-clean fd7-closed" ] && has "$log" "join token-ok home-ok"'

		# L3: root-equivalent groups and a failed sudo lookup refuse the account.
		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.$n.db
		echo "builder:991:builder,docker:$svc" >"$db"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url" --user builder
		check "root join --user: an account in the docker group is refused" eval '[ "$rc" != 0 ] &&
			has "$out" "is in the '"'"'docker'"'"' group" && nothing_installed "$dir" && [ ! -s "$log" ]'

		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.$n.db
		echo "builder:991:builder:$svc" >"$db"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" FAKE_SUDO_LIST=error \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url" --user builder
		check "root join --user: a failed sudo lookup refuses the account (fails closed)" eval '[ "$rc" != 0 ] &&
			has "$out" "could not check the sudo rights of '"'"'builder'"'"'" && nothing_installed "$dir" && [ ! -s "$log" ]'

		# L4: AGENTSMITH_ACCOUNT_HOME must be new, absolute and not a system directory.
		for bad in relative/home /var/lib existing; do
			dir=$(fresh_dir)
			home=$bad
			if [ "$bad" = existing ]; then home=$(fresh_dir); fi
			inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$work/acct.$n.none" \
				AGENTSMITH_ACCOUNT_HOME="$home" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
				AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url"
			check "root join: AGENTSMITH_ACCOUNT_HOME=$bad is refused before any account is made" eval '[ "$rc" != 0 ] &&
				! has "$log.acct" "useradd" && nothing_installed "$dir" && [ ! -s "$log" ]'
		done

		# L4: root never opens agent.json in the account's home: a FIFO there
		# cannot block it.
		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.$n.db
		echo "agentsmith:990:agentsmith:$svc" >"$db"
		: >"$svc/.agentsmith-installer-account"
		chmod 0600 "$svc/.agentsmith-installer-account"
		mkdir -p "$svc/.agentsmith"
		mkfifo "$svc/.agentsmith/agent.json"
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" FAKE_JOIN_FAIL=auth \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" \
			AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=deny -- --join "$url"
		check "root join: a FIFO at the account's agent.json does not block root; the join failure is reported" eval '[ "$rc" = 5 ] &&
			has "$out" "join failed"'

		# L5 (macOS hosts, which have no useradd): an existing group is never reused.
		if ! command -v useradd >/dev/null 2>&1 && ! command -v adduser >/dev/null 2>&1; then
			mkdir -p "$work/fakemac"
			for f in id getent runuser chown; do cp "$work/fakeroot/$f" "$work/fakemac/$f"; done
			printf '#!/bin/sh\necho "dscl $*" >>"${FAKE_LOG:?}.acct"\ncase "$2:$3" in -read:/Groups/agentsmith) exit 0 ;; -read:*) exit 1 ;; -list:*) exit 0 ;; esac\nexit 0\n' >"$work/fakemac/dscl"
			chmod 0755 "$work/fakemac/dscl"
			dir=$(fresh_dir)
			inst PATH="$work/fakemac:$work/rootls:$fakebin:$PATH" AGENTSMITH_INSTALLER_TEST_SBIN="$work/fakemac" HOME="$(fresh_dir)" FAKE_ACCT_DB="$work/acct.$n.none" \
				AGENTSMITH_ACCOUNT_HOME="$(fresh_dir)/svc" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
				AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url"
			check "root join on macOS: an existing 'agentsmith' group is refused, never reused" eval '[ "$rc" != 0 ] &&
				has "$out" "a group '"'"'agentsmith'"'"' already exists" && ! has "$log.acct" "dscl . -create" && nothing_installed "$dir"'
		else
			echo "skip  [$sh_name] macOS dscl group case (this host has useradd)"
		fi

		dir=$(fresh_dir)
		inst PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$work/acct.none" \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=deny -- --join "$url" --user nosuch
		check "root join --user: a missing account is a usage error (exit 2)" eval '[ "$rc" = 2 ] && has "$out" "no such account" && nothing_installed "$dir"'

		dir=$(fresh_dir)
		inst AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" -- --join "$url" --user builder
		check "--user without root is a usage error (exit 2)" eval '[ "$rc" = 2 ] && nothing_installed "$dir"'


		dir=$(fresh_dir)
		pdir=$(CDPATH='' cd -P -- "$dir" && pwd -P)
		echo old >"$dir/agentsmith.prev"
		chmod 0664 "$dir/agentsmith.prev"
		ah=$(fresh_dir)/agent-home
		inst PATH="$work/rootls:$fakebin:$PATH" FAKE_LS_KEEP="$pdir/agentsmith.prev" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" \
			AGENTSMITH_HOME="$ah" AGENTSMITH_JOIN_TOKEN="$token" FAKE_SUDO=nopasswd -- --join "$url"
		check "root install: a group-writable agentsmith.prev is not trusted; nothing installed" eval '[ "$rc" != 0 ] &&
			has "$out" "another account could have changed it" && nothing_installed "$dir" && [ ! -s "$log" ] &&
			[ "$(ls -A "$dir")" = agentsmith.prev ]'

		dir=$(fresh_dir)
		echo old >"$dir/agentsmith"
		chmod 0775 "$dir/agentsmith"
		inst AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir"
		check "user install: a group-writable existing binary is refused and left alone" eval '[ "$rc" != 0 ] &&
			has "$out" "writable by group or others" && [ "$(cat "$dir/agentsmith")" = old ]'

		# --- --server: the dashboard on this machine ----------------------------

		# dist_staged DATA-DIR: the six release files, byte for byte.
		dist_staged() {
			for f in agentsmith-darwin-amd64 agentsmith-darwin-arm64 agentsmith-linux-amd64 agentsmith-linux-arm64 checksums.txt install.sh; do
				cmp -s "$1/dist/$f" "$www/release/$f" || { echo "dist/$f differs or is missing" >>"$out"; return 1; }
			done
			[ -x "$1/dist/install.sh" ] && [ -x "$1/dist/agentsmith-linux-amd64" ]
		}

		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" FAKE_SUDO=deny -- --server
		pdir=$(CDPATH='' cd -P -- "$dir" && pwd -P)
		srv_log=$log
		check "root --server: creates 'agentsmith-server', inits as it, stages dist/, installs the system service, prints the URL" eval '[ "$rc" = 0 ] &&
			installed_matches "$dir" "$www/release/$asset" &&
			has "$log.acct" "useradd --system --user-group --home-dir $svc --no-create-home" && has "$log.acct" "Agent Smith dashboard agentsmith-server" &&
			has "$log.acct" "chown -h agentsmith-server:agentsmith-server $svc marker-before" && has "$log.acct" "runuser agentsmith-server" &&
			log_is "server init --data-dir $svc/.agentsmith/server --listen 192.0.2.10:7878 --insecure-http home-ok" \
				"service install server --user agentsmith-server --data-dir $svc/.agentsmith/server home-missing no-token" &&
			dist_staged "$svc/.agentsmith/server" && has "$out" "  Password:   FAKEPASSWORDNOTREAL" &&
			[ "$(grep -c FAKEPASSWORDNOTREAL "$out")" = 2 ] && ! has "$out" "server run" &&
			sed -n "/\[5\/7\]/,/\[6\/7\]/p" "$out" | grep -q "^          FAKEPASSWORDNOTREAL\$" &&
			has "$out" "[1/7] Checking this machine" && has "$out" "[7/7] Starting the dashboard service" &&
			has "$out" "  Dashboard:  http://dashboard.example.com:7878" &&
			has "$out" "shown only on this screen: save it now." && ! has "$out" "shown in step 5 above" &&
			has "$out" "Next: open the dashboard, sign in, and click Connect GitHub." &&
			has "$out" "  sudo -u agentsmith-server $pdir/agentsmith server passwd --data-dir $svc/.agentsmith/server"'

		# Run again: same account, no second init (the password stays),
		# dist/ refreshed, the service installed again.
		echo stale >"$svc/.agentsmith/server/dist/install.sh"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" FAKE_SUDO=deny -- --server
		check "root --server again: reuses the account, keeps the dashboard and its password, refreshes dist/ and the service" eval '[ "$rc" = 0 ] &&
			! has "$log.acct" "useradd" && has "$out" "skipping server init" &&
			log_is "service install server --user agentsmith-server --data-dir $svc/.agentsmith/server home-missing no-token" &&
			dist_staged "$svc/.agentsmith/server" && has "$out" "Password:   unchanged (your existing admin password)" &&
			has "$out" "[5/7] Keeping your dashboard" && ! has "$out" "FAKEPASSWORDNOTREAL"'

		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.srv.$n.db
		echo "agentsmith-server:991:agentsmith-server:$svc" >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny -- --server
		check "root --server: an 'agentsmith-server' account the installer did not make is never taken over" eval '[ "$rc" != 0 ] &&
			has "$out" "this installer did not create" && nothing_installed "$dir" && [ ! -s "$log" ] && [ ! -e "$svc/.agentsmith" ]'

		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/release-noinst" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny -- --server
		check "root --server: a release whose checksums.txt does not list install.sh changes nothing" eval '[ "$rc" != 0 ] &&
			has "$out" "no single entry for install.sh" && nothing_installed "$dir" && [ ! -s "$log" ] && [ ! -e "$log.acct" ] && [ ! -e "$svc" ]'

		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" FAKE_SUDO=deny -- \
			--server --listen 127.0.0.1:7878 --public-url http://localhost:7878
		check "root --server --listen --public-url: passed to server init instead of the Tailscale address" eval '[ "$rc" = 0 ] &&
			has "$log" "server init --data-dir $svc/.agentsmith/server --listen 127.0.0.1:7878 --public-url http://localhost:7878 home-ok" &&
			! has "$log" "192.0.2.10"'

		# From a clone: make dist's files, nothing downloaded.
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="http://127.0.0.1:$closed" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" FAKE_SUDO=deny -- \
			--server --from-dist "$www/release"
		check "root --server --from-dist: installs from a local dist/ without downloading, then the same setup" eval '[ "$rc" = 0 ] &&
			installed_matches "$dir" "$www/release/$asset" && has "$out" "using $asset from" && ! has "$out" "downloading" &&
			has "$log" "server init --data-dir $svc/.agentsmith/server" && dist_staged "$svc/.agentsmith/server"'

		# --from-dist trusts DIR like the agent's own paths: a dist/ others
		# can write, or one another account owns, is refused before anything.
		for how in world-writable other-owner xattr-acl umask-002; do
			if [ "$how" = xattr-acl ] && [ "$os" != darwin ]; then
				echo "skip  [$sh_name] --from-dist macOS ACL case (not macOS)"
				continue
			fi
			dir=$(fresh_dir)
			svc=$(fresh_dir)/srv
			fd=$(fresh_dir)
			if [ "$how" = umask-002 ]; then
				# A clone and make dist under Ubuntu's default umask.
				fd=$fd/dist
				(umask 002 && mkdir "$fd" && cp "$www/release"/* "$fd/")
			else
				cp "$www/release"/* "$fd/"
			fi
			pfd=$(CDPATH='' cd -P -- "$fd" && pwd -P)
			db=$work/acct.srv.$n.db
			: >"$db"
			if [ "$how" = world-writable ]; then
				chmod 0777 "$fd"
				set -- FAKE_LS_KEEP="$pfd"
			elif [ "$how" = umask-002 ]; then
				set -- FAKE_LS_KEEP="$pfd:$pfd/agentsmith-darwin-amd64"
			elif [ "$how" = other-owner ]; then
				set -- FAKE_LS_OTHER="$pfd/checksums.txt"
			else
				# @ in `ls -l` (an xattr), and a write grant only `ls -le` shows.
				set -- FAKE_LS_XATTR="$pfd/install.sh" FAKE_LS_ACL_WRITE="$pfd/install.sh"
			fi
			inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
				AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny "$@" -- --server --from-dist "$fd"
			check "root --server --from-dist: a $how dist/ is refused, nothing changed" eval '[ "$rc" != 0 ] &&
				has "$out" "must be owned by root or you and not writable by group or others" &&
				{ [ "$how" != umask-002 ] || has "$out" "run: chmod -R go-w $pfd"; } &&
				nothing_installed "$dir" && [ ! -s "$log" ] && [ ! -e "$svc" ]'
		done

		dir=$(fresh_dir)
		inst AGENTSMITH_INSTALL_DIR="$dir" -- --from-dist "$www/release"
		check "--from-dist without --server is a usage error (exit 2)" eval '[ "$rc" = 2 ] && nothing_installed "$dir"'

		# A sudo user: every root step through sudo, the account's steps
		# through sudo -u.
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_UID=1000 FAKE_ACCT_DB="$db" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" FAKE_SUDO=nopasswd -- --server
		check "sudo user --server: creates the account through sudo, inits as it with sudo -u, installs the service with sudo" eval '[ "$rc" = 0 ] &&
			installed_matches "$dir" "$www/release/$asset" && has "$log.acct" "useradd --system" && has "$log.acct" "sudo -u agentsmith-server" &&
			log_is "server init --data-dir $svc/.agentsmith/server --listen 192.0.2.10:7878 --insecure-http home-missing" \
				"sudo service install server --user agentsmith-server --data-dir $svc/.agentsmith/server home-missing no-token" &&
			dist_staged "$svc/.agentsmith/server" && has "$out" "  Dashboard:  http://dashboard.example.com:7878"'

		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_UID=1000 FAKE_ACCT_DB="$work/acct.none" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny -- --server
		check "--server whose sudo needs a password nobody can type: stops in step 1, nothing downloaded, no account, no service" eval '[ "$rc" != 0 ] &&
			has "$out" "This needs an administrator account, and sudo cannot ask for a password here" &&
			has "$out" "Nothing was downloaded" && ! has "$out" "[2/7]" && ! has "$out" "downloading" &&
			[ ! -s "$log" ] && ! has "$log.acct" "useradd" && [ ! -e "$svc" ] && nothing_installed "$dir"'

		# The account tools root runs come from /usr/sbin and /sbin only (here
		# AGENTSMITH_INSTALLER_TEST_SBIN stands in for them), never from PATH:
		# Debian's ordinary PATH has no /usr/sbin, and a useradd planted on
		# PATH must not be what root runs.
		nosbin=$work/fakeroot-nosbin
		if [ ! -d "$nosbin" ]; then
			cp -R "$work/fakeroot" "$nosbin"
			rm -f "$nosbin/useradd"
		fi
		sbin=$(fresh_dir)
		cp "$work/fakeroot/useradd" "$sbin/useradd"
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$nosbin:$work/rootls:$fakebin:$PATH" AGENTSMITH_INSTALLER_TEST_SBIN="$sbin" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" FAKE_SUDO=deny -- --server
		check "root --server with useradd only in sbin (not on PATH): finds it and creates the account" eval '[ "$rc" = 0 ] &&
			has "$log.acct" "useradd --system --user-group --home-dir $svc --no-create-home" && ! has "$out" "no useradd"'

		planted=$work/planted
		mkdir -p "$planted"
		printf '#!/bin/sh\necho "PLANTED useradd $*" >>"${FAKE_LOG:?}.acct"\n' >"$planted/useradd"
		chmod 0755 "$planted/useradd"
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$planted:$nosbin:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" FAKE_SUDO=deny -- --server
		check "root --server with a useradd planted on PATH: root runs the sbin one, never the planted one" eval '[ "$rc" = 0 ] &&
			has "$log.acct" "useradd --system --user-group --home-dir $svc --no-create-home" && ! has "$log.acct" "PLANTED"'

		# Tailscale: a new dashboard without --listen or --public-url needs
		# it, and says so before anything is downloaded or changed.
		nots_path=$(printf '%s' "$PATH" | tr ':' '\n' | while IFS= read -r p; do
			[ -x "$p/tailscale" ] || printf '%s:' "$p"
		done)
		nots_bin=$work/fakebin-nots
		if [ ! -d "$nots_bin" ]; then
			cp -R "$fakebin" "$nots_bin"
			rm -f "$nots_bin/tailscale"
		fi
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$nots_bin:${nots_path%:}" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny -- --server
		check "root --server without Tailscale: one line saying to install it, nothing downloaded or changed" eval '[ "$rc" = 1 ] &&
			has "$out" "error: Tailscale is not installed." && has "$out" "https://tailscale.com/download" &&
			has "$out" "--listen ADDR --public-url URL" && has "$out" "Nothing was downloaded" && ! has "$out" "[2/7]" &&
			[ ! -s "$log" ] && ! has "$log.acct" "useradd" && nothing_installed "$dir"'

		tsdown=$work/tailscale-down
		mkdir -p "$tsdown"
		printf '#!/bin/sh\necho "Tailscale is stopped." >&2\nexit 1\n' >"$tsdown/tailscale"
		chmod 0755 "$tsdown/tailscale"
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$tsdown:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny -- --server
		check "root --server with Tailscale not connected: says to connect it, nothing downloaded or changed" eval '[ "$rc" = 1 ] &&
			has "$out" "error: Tailscale is installed but not connected." && has "$out" "sudo tailscale up" &&
			has "$out" "Nothing was downloaded" && [ ! -s "$log" ] && ! has "$log.acct" "useradd" && nothing_installed "$dir"'

		# A step after server init fails: the new password is still shown,
		# since a re-run skips init.
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" FAKE_SUDO=deny FAKE_SERVICE_FAIL=1 -- --server
		check "root --server whose service install fails after init: the password was shown at init, the error says where and how to reset it" eval '[ "$rc" != 0 ] &&
			has "$out" "service install failed" && [ "$(grep -c FAKEPASSWORDNOTREAL "$out")" = 1 ] &&
			has "$out" "its admin password is shown in step 5 above" &&
			has "$out" "server passwd --data-dir $svc/.agentsmith/server" && ! has "$out" "Done."'

		# Interrupted (TERM) during the service step, after init: the password
		# is already on screen, and the exit says how to reset it.
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_EXPECT_HOME="$svc/.agentsmith" FAKE_SUDO=deny FAKE_SERVICE_TERM=1 -- --server
		check "root --server interrupted (TERM) after init: exits 143, the password was already shown once, the reset command is printed" eval '[ "$rc" = 143 ] &&
			[ "$(grep -c FAKEPASSWORDNOTREAL "$out")" = 1 ] && has "$out" "its admin password is shown in step 5 above" &&
			has "$out" "server passwd --data-dir $svc/.agentsmith/server" && ! has "$out" "Done."'

		dir=$(fresh_dir)
		inst AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" -- --server --join "$url"
		check "--server with --join is a usage error (exit 2)" eval '[ "$rc" = 2 ] && nothing_installed "$dir"'
		inst AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" -- --listen 127.0.0.1:7878
		check "--listen without --server is a usage error (exit 2)" eval '[ "$rc" = 2 ] && nothing_installed "$dir"'
		inst AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" -- --server --name build-1
		check "--server with --name is a usage error (exit 2)" eval '[ "$rc" = 2 ] && nothing_installed "$dir"'

		# Codex review of #131: a re-run never re-points the dashboard, never
		# inits over a database, never leaves a mixed dist/.

		# An installed dashboard service runs as builder: a bare re-run keeps
		# that account and data directory.
		dir=$(fresh_dir)
		bh=$(fresh_dir)
		troot=$(fresh_dir)
		db=$work/acct.srv.$n.db
		printf 'builder:992:builder:%s\nother:993:other:%s\n' "$bh" "$(fresh_dir)" >"$db"
		mkdir -p "$bh/.agentsmith/server" "$troot/etc/systemd/system"
		: >"$bh/.agentsmith/server/server.json"
		printf '[Service]\nUser=builder\nExecStart=:"/usr/local/bin/agentsmith" "server" "run" "--data-dir" "%s/.agentsmith/server"\n' "$bh" \
			>"$troot/etc/systemd/system/agentsmith-server.service"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$troot" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny -- --server
		check "root --server again after --user builder: keeps the service's account and data directory" eval '[ "$rc" = 0 ] &&
			! has "$log.acct" "useradd" && has "$out" "skipping server init" &&
			log_is "service install server --user builder --data-dir $bh/.agentsmith/server home-missing no-token" &&
			dist_staged "$bh/.agentsmith/server"'

		dir=$(fresh_dir)
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$troot" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny -- --server --user other
		check "root --server --user other while the service runs as builder: refused before anything changes" eval '[ "$rc" != 0 ] &&
			has "$out" "already runs as '"'"'builder'"'"'" && nothing_installed "$dir" && [ ! -s "$log" ] && ! has "$log.acct" "useradd"'

		# A database without server.json: never a first-run init over it.
		dir=$(fresh_dir)
		svc=$(fresh_dir)
		db=$work/acct.srv.$n.db
		echo "agentsmith-server:991:agentsmith-server:$svc" >"$db"
		: >"$svc/.agentsmith-installer-account"
		chmod 0600 "$svc/.agentsmith-installer-account"
		mkdir -p "$svc/.agentsmith/server"
		echo data >"$svc/.agentsmith/server/agentsmith.db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny -- --server
		check "root --server: agentsmith.db without server.json is refused, no init, nothing installed" eval '[ "$rc" != 0 ] &&
			has "$out" "has a dashboard database but no server.json" && [ ! -s "$log" ] && nothing_installed "$dir" &&
			[ "$(cat "$svc/.agentsmith/server/agentsmith.db")" = data ] && [ ! -e "$svc/.agentsmith/server/server.json" ]'

		# A refresh that fails midway keeps the previous dist/ whole.
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		troot=$(fresh_dir)
		db=$work/acct.srv.$n.db
		: >"$db"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$troot" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny -- --server
		first_rc=$rc
		sd=$svc/.agentsmith/server
		echo old >"$sd/dist/checksums.txt"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$troot" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny \
			FAKE_CHMOD_FAIL=/install.sh -- --server
		check "root --server: a refresh that fails midway leaves the previous dist/ whole, no service step" eval '[ "$first_rc" = 0 ] && [ "$rc" != 0 ] &&
			has "$out" "dist is unchanged" && [ "$(cat "$sd/dist/checksums.txt")" = old ] &&
			cmp -s "$sd/dist/agentsmith-darwin-amd64" "$www/release/agentsmith-darwin-amd64" &&
			[ -z "$(ls -A "$sd" | grep "^\.dist\.")" ] && ! has "$log" "service install"'

		# The same dashboard after a swap was cut between its renames: no
		# dist/, the previous set in .dist.old.*. It is put back first, and
		# stays whole when the next refresh fails too.
		mv "$sd/dist" "$sd/.dist.old.4242"
		inst AGENTSMITH_INSTALLER_TEST_ROOT="$troot" PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_ACCT_DB="$db" \
			AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=deny \
			FAKE_CHMOD_FAIL=/install.sh -- --server
		check "root --server: an interrupted swap's previous dist/ is put back first" eval '[ "$rc" != 0 ] &&
			has "$out" "put back the release files from an interrupted refresh" && [ "$(cat "$sd/dist/checksums.txt")" = old ] &&
			[ ! -e "$sd/.dist.old.4242" ] && cmp -s "$sd/dist/agentsmith-darwin-amd64" "$www/release/agentsmith-darwin-amd64"'

		home=$(fresh_dir)
		if [ "$os" = darwin ]; then svc=$home/Library/LaunchAgents/dev.agentsmith.agent.plist; else svc=$home/.config/systemd/user/agentsmith-agent.service; fi
		mkdir -p "$(dirname "$svc")"
		: >"$svc"
		dir=$(fresh_dir)
		inst HOME="$home" AGENTSMITH_BASE_URL="$base/good" AGENTSMITH_INSTALL_DIR="$dir"
		check "plain install beside an agent service notes that the running agent keeps the old binary" eval '[ "$rc" = 0 ] &&
			installed_matches "$dir" "$dist/$asset" && has "$out" "keeps its old binary until it restarts"'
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
	# script(1) gives it a pseudo-terminal; the token is typed once the prompt
	# is on screen ($prompt_wait), so it arrives after echo is off.
	script_path=$(command -v script 2>/dev/null || true)
	case "$(readlink -f "$script_path" 2>/dev/null || echo "$script_path")" in
	*busybox*) script_path="" ;;
	esac
	if [ -n "$script_path" ]; then
		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		log=$work/log.tty.$n
		: >"$log"
		on_tty "$prompt_wait; printf '%s\\n' '$token'; $done_wait" '"$TTY_SH" "$TTY_INSTALLER" --join https://dashboard.example.com' \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			FAKE_LOG="$log" FAKE_TOKEN_SUM="$token_sum"
		if [ "$(id -u)" = 0 ]; then
			svc="service install agent --user $me home-ok no-token"
		else
			svc="service install agent home-ok no-token"
		fi
		check "control: a join run by the caller on a terminal sees that terminal" eval 'has "$log.ctty" "ctty-yes"'
		check "--join without a token on a terminal: prompts without echo, token on stdin" eval '[ "$rc" = 0 ] &&
			has "$out" "Join token (input hidden)" && no_token_in_output &&
			log_is "join token-ok home-ok https://dashboard.example.com -" "$svc"'

		dir=$(fresh_dir)
		on_tty "$done_wait" '"$TTY_SH" "$TTY_INSTALLER" --join https://dashboard.example.com --non-interactive' \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir"
		check "--non-interactive on a terminal: no prompt, fails with exit 2" eval '! has "$out" "Join token (input hidden)" &&
			has "$out" "--join needs a join token" && nothing_installed "$dir"'

		dir=$(fresh_dir)
		on_tty "$done_wait" '"$TTY_SH" "$TTY_INSTALLER" --join https://dashboard.example.com' \
			AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_NONINTERACTIVE=1
		check "AGENTSMITH_NONINTERACTIVE=1 on a terminal: no prompt" eval '! has "$out" "Join token (input hidden)" &&
			has "$out" "--join needs a join token" && nothing_installed "$dir"'

		if [ "$(id -u)" != 0 ]; then
			dir=$(fresh_dir)
			ah=$(fresh_dir)/agent-home
			log=$work/log.tty.$n
			: >"$log"
			on_tty "$done_wait" '"$TTY_SH" "$TTY_INSTALLER" --join https://dashboard.example.com' \
				PATH="$work/rootls:$fakebin:$PATH" AGENTSMITH_BASE_URL="$base/fake" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
				FAKE_EXPECT_HOME="$ah" FAKE_LOG="$log" AGENTSMITH_JOIN_TOKEN="$token" FAKE_TOKEN_SUM="$token_sum" FAKE_SUDO=listonly
			check "root-owned dir on a terminal: interactive sudo installs, sudo -n declines the service: user service" eval '[ "$rc" = 0 ] &&
				installed_matches "$dir" "$www/fake/$asset" && has "$out" "installing a user service instead" &&
				log_is "join token-ok home-ok https://dashboard.example.com -" "service install agent home-ok no-token"'
		fi

		# --server on a terminal as an account that can't use sudo: `sudo -v`
		# in step 1 fails, before anything is downloaded.
		dir=$(fresh_dir)
		svc=$(fresh_dir)/srv
		log=$work/log.nosudo.$n
		: >"$log"
		on_tty "$done_wait" '"$TTY_SH" "$TTY_INSTALLER" --server' \
			PATH="$work/fakeroot:$work/rootls:$fakebin:$PATH" HOME="$(fresh_dir)" FAKE_UID=1000 FAKE_ACCT_DB="$work/acct.none" FAKE_LOG="$log" \
			AGENTSMITH_INSTALLER_TEST_ROOT="$(fresh_dir)" AGENTSMITH_SERVER_ACCOUNT_HOME="$svc" AGENTSMITH_BASE_URL="$base/release" AGENTSMITH_INSTALL_DIR="$dir" FAKE_SUDO=none
		check "--server on a terminal without sudo rights: asks sudo once in step 1, stops with one line, nothing downloaded" eval '[ "$rc" != 0 ] &&
			has "$out" "sudo may ask for your password now, once" && has "$out" "is not in the sudoers file" &&
			has "$out" "sudo didn'"'"'t accept the password, or this account can'"'"'t use sudo. Run it again, as root, or as a user who can use sudo. Nothing was downloaded" &&
			! has "$out" "[2/7]" && ! has "$out" "downloading" && [ ! -s "$log" ] && ! has "$log.acct" "useradd" && [ ! -e "$svc" ] && nothing_installed "$dir"'

		# Ctrl-C at the prompt: the installer exits and the terminal echoes again.
		dir=$(fresh_dir)
		on_tty "$prompt_wait; printf '\\003'; $done_wait" "trap ':' INT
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
	check "line 3 is the installer level marker (level 3 adds the join-link presets)" eval '[ "$(sed -n 3p "$installer")" = "# agentsmith-installer-level: 3" ]'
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

	# --- join link: install.sh with the URL and the code preset on line 2 ---
	if [ "$(id -u)" != 0 ]; then
		plain_installer=$installer
		installer=$www/preset/join.sh

		# 11, 12: no arguments needed; the code goes to the baked URL only, on
		# stdin; never in argv, the environment or the output.
		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" FAKE_TOKEN_SUM="$code_sum" --
		check "join link: enrolls with the baked URL, the code on stdin only" eval '[ "$rc" = 0 ] && ! has "$out" "$code" &&
			! has "$log" "$code" && log_is "join token-ok home-ok http://dashboard.example.com:7878 - --allow-http" "service install agent home-ok no-token"'

		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		inst AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" FAKE_TOKEN_SUM="$code_sum" -- --name build-9 --non-interactive
		check "join link: --name and --non-interactive still apply" eval '[ "$rc" = 0 ] &&
			log_is "join token-ok home-ok http://dashboard.example.com:7878 - --allow-http --name build-9" "service install agent home-ok no-token"'

		# Under sh -x the code is never traced: line 2 turns tracing off first.
		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		sh_flags=-x
		inst AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" FAKE_TOKEN_SUM="$code_sum" --
		sh_flags=""
		check "join link under sh -x: the code is never traced" eval '[ "$rc" = 0 ] && ! has "$out" "$code" && has "$log" "join token-ok"'

		# 11: arguments that would send the code elsewhere are refused (exit 2).
		for args in "--join $url" "--join=$url" "--upgrade $url" "--join-token-file /dev/null" "--allow-http"; do
			dir=$(fresh_dir)
			ah=$(fresh_dir)/agent-home
			# shellcheck disable=SC2086 # args is a word list on purpose
			inst AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_TOKEN_SUM="$code_sum" -- $args
			check "join link: refuses $args with exit 2, nothing installed" eval '[ "$rc" = 2 ] && nothing_installed "$dir" &&
				[ ! -s "$log" ] && ! has "$out" "$code"'
		done
		dir=$(fresh_dir)
		inst AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_JOIN_TOKEN="$token" --
		check "join link: refuses AGENTSMITH_JOIN_TOKEN with exit 2" eval '[ "$rc" = 2 ] && nothing_installed "$dir" &&
			[ ! -s "$log" ] && no_token_in_output && ! has "$out" "$code"'

		# 15: on a machine enrolled with that URL it upgrades; the code is not sent.
		installer=$work/preset-https.sh
		dir=$(fresh_dir)
		enrolled_home
		inst AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_CHECK=enrolled --
		check "join link on an enrolled machine: upgrades, no enroll, the code stays unused" eval '[ "$rc" = 0 ] &&
			log_is "upgrade --server $url --sha256 $fake_sum --binary $dir/agentsmith no-token from=download" && agent_json_unchanged &&
			! has "$out" "$code"'
		installer=$plain_installer

		# 13: a script cut short anywhere before its last line runs nothing.
		preset=$www/preset/join.sh
		size=$(wc -c <"$preset")
		stop=$((size - 11))
		cut=1
		cut_ok=1
		while [ "$cut" -lt "$stop" ]; do
			dir=$(fresh_dir)
			ah=$(fresh_dir)/agent-home
			n=$((n + 1))
			out=$work/out.$n
			log=$work/log.$n
			: >"$log"
			head -c "$cut" "$preset" | no_tty env PATH="$fakebin:$PATH" FAKE_LOG="$log" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" \
				FAKE_TOKEN_SUM="$code_sum" "$sh" >"$out" 2>&1 || true
			if ! nothing_installed "$dir" || [ -s "$log" ] || [ -e "$ah" ]; then
				cut_ok=0
				echo "cut at byte $cut of $size ran something" >>"$out"
				break
			fi
			cut=$((cut + size / 13 + 1))
		done
		check "join link: a script truncated at 13 points runs nothing" eval '[ "$cut_ok" = 1 ]'

		# 14: with proxies set, the generated plain-http command and the
		# script's downloads never touch the proxy.
		: >"$work/proxy.log"
		dir=$(fresh_dir)
		ah=$(fresh_dir)/agent-home
		n=$((n + 1))
		out=$work/out.$n
		log=$work/log.$n
		: >"$log"
		rc=0
		no_tty env PATH="$fakebin:$PATH" FAKE_LOG="$log" AGENTSMITH_INSTALL_DIR="$dir" AGENTSMITH_HOME="$ah" FAKE_EXPECT_HOME="$ah" \
			FAKE_TOKEN_SUM="$code_sum" http_proxy="$proxy" HTTP_PROXY="$proxy" ALL_PROXY="$proxy" all_proxy="$proxy" \
			"$sh" -c 'curl -fsS --connect-timeout 10 -x "" "$1" | "$2"' sh "$base/preset/join.sh" "$sh" >"$out" 2>&1 </dev/null || rc=$?
		check "join link: the plain-http command and its downloads bypass a configured proxy" eval '[ "$rc" = 0 ] &&
			[ ! -s "$work/proxy.log" ] && has "$log" "join token-ok"'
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
