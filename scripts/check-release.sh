#!/bin/sh
# Checks a GoReleaser output directory (`goreleaser release --snapshot`) is
# a release `install.sh --server` can use, then installs from it the way the
# one-line install does, through a local HTTP server.
#
#   sh scripts/check-release.sh dist
#
# The release is assembled as GitHub would publish it, from GoReleaser's
# artifacts.json: each "Binary" artifact under its asset name (the raw
# binaries are not copied into dist/ under that name), checksums.txt and
# the release installers. The checksum file must have exactly one
# matching entry per raw binary and installer.

set -eu

out=${1:?usage: sh scripts/check-release.sh DIST_DIR}
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
[ -f "$out/artifacts.json" ] || { echo "check-release: no $out/artifacts.json; run goreleaser release --snapshot first" >&2; exit 1; }

site=$(mktemp -d "${TMPDIR:-/tmp}/agentsmith-release.XXXXXX")
pid=""
# The script's own status, not that of the server killed here (dash
# reports the 143 of `wait` on a killed job as the exit status).
# shellcheck disable=SC2154 # rc is set inside the trap
trap 'rc=$?; [ -z "$pid" ] || { kill "$pid" 2>/dev/null; wait "$pid" 2>/dev/null || true; }; rm -rf "$site"; exit "$rc"' EXIT
dir=$site/www
mkdir "$dir" "$site/bin"
python3 -I -c '
import json, os, shutil, sys
out, dest = sys.argv[1], sys.argv[2]
for a in json.load(open(os.path.join(out, "artifacts.json"))):
    if a["type"] == "Binary" and a["name"].startswith("agentsmith-"):
        shutil.copy(a["path"], os.path.join(dest, a["name"]))
' "$out" "$dir"
cp "$out/checksums.txt" "$dir/checksums.txt"
cp "$root/scripts/install.sh" "$root/scripts/install.ps1" "$dir/"

sha() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{ print $1 }'
	else
		shasum -a 256 "$1" | awk '{ print $1 }'
	fi
}

# entry NAME: its checksums.txt hash; fails unless there is exactly one.
entry() {
	awk -v f="$1" '$2 == f || $2 == ("*" f) { print $1; n++ } END { if (n != 1) exit 1 }' "$dir/checksums.txt"
}

fail=0
[ -f "$dir/checksums.txt" ] || { echo "check-release: no $dir/checksums.txt" >&2; exit 1; }
for f in agentsmith-darwin-amd64 agentsmith-darwin-arm64 agentsmith-linux-amd64 agentsmith-linux-arm64 \
	agentsmith-windows-amd64.exe agentsmith-windows-arm64.exe install.sh install.ps1; do
	if [ ! -f "$dir/$f" ]; then
		echo "check-release: missing $f" >&2
		fail=1
	elif ! want=$(entry "$f"); then
		echo "check-release: checksums.txt has no single entry for $f" >&2
		fail=1
	elif [ "$want" != "$(sha "$dir/$f")" ]; then
		echo "check-release: $f does not match its checksums.txt entry" >&2
		fail=1
	fi
done
[ "$fail" = 0 ] || exit 1

# Serve the release as GitHub does and install from it with its own
# install.sh. The server picks its own port (0) and prints it, so no other
# process can take the port before it is bound; -u writes that line at once.
python3 -I -u -m http.server 0 --bind 127.0.0.1 --directory "$site/www" >"$site/http.log" 2>&1 &
pid=$!
i=0
until port=$(sed -n 's/^Serving HTTP on .* port \([0-9][0-9]*\) .*/\1/p' "$site/http.log" 2>/dev/null) && [ -n "$port" ] &&
	curl -fsS -o /dev/null "http://127.0.0.1:$port/checksums.txt" 2>/dev/null; do
	i=$((i + 1))
	[ "$i" -lt 50 ] || { echo "check-release: HTTP server did not start" >&2; exit 1; }
	sleep 0.1
done
AGENTSMITH_BASE_URL=http://127.0.0.1:$port AGENTSMITH_INSTALL_DIR=$site/bin AGENTSMITH_NONINTERACTIVE=1 \
	sh "$site/www/install.sh" </dev/null
"$site/bin/agentsmith" version
# Stop the server here, so nothing is left for the trap to kill.
kill "$pid" 2>/dev/null || true
wait "$pid" 2>/dev/null || true
pid=""
echo "check-release: ok"
