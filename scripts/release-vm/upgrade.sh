# shellcheck shell=bash
# The upgrade test, on a VM of its own: `release_vm.py run --upgrade`. Follows
# boot.sh in the script that the VM gets, and uses its functions. It installs
# FROM with the public install script, as a dashboard and an agent on one
# machine, then upgrades both to the files of a trial, and checks each step.
#
#   FROM        the version to start from
#   SUMS_SHA256 the SHA-256 of the trial's checksums.txt, from the trial's log
#
# It holds no secret. GitHub gives the trial's files only to those who are
# signed in, so release_vm.py puts a download link that works for minutes into
# the VM's user data, again and again until the VM is done.

# quietly WHAT COMMAND...: the output is shown only when it fails, and without
# the password of the test dashboard.
quietly() {
	local what=$1 line
	shift
	if ! "$@" >/root/step.log 2>&1 </dev/null; then
		grep -vi password /root/step.log | tail -n 15 | while IFS= read -r line; do say "| $line"; done
		die "$what"
	fi
	say "ok: $what"
}

# until_true SECONDS COMMAND...
until_true() {
	local end=$((SECONDS + $1))
	shift
	until "$@"; do
		[ "$SECONDS" -lt "$end" ] || return 1
		sleep 2
	done
}

url=http://127.0.0.1:7878
data=/var/lib/agentsmith-server/.agentsmith/server

healthy() { [ "$(curl -fsS --noproxy '*' -m 5 "$url/healthz" 2>/dev/null)" = ok ]; }

# The database, read by itself: "ok" from its own check, then each machine's
# id and the version that its agent reported last.
database() {
	python3 -I - "$data/agentsmith.db" <<'END'
import sqlite3, sys
db = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True, timeout=10)
print(db.execute("PRAGMA integrity_check").fetchone()[0])
for row in db.execute("SELECT id, agent_version FROM machines"):
    print(*row)
END
}

# reported VERSION: one machine, whose agent has sent a heartbeat as VERSION.
reported() {
	local now
	now=$(database 2>/dev/null) || return 1
	[[ "$now" == ok$'\n'*" $1" ]] && [ "$(wc -l <<<"$now")" = 2 ]
}

# running SERVICE SHA256: the service runs a file with exactly these bytes.
running() {
	local pid
	systemctl is-active --quiet "$1" || return 1
	pid=$(systemctl show -p MainPID --value "$1")
	[ "$(sha256sum "/proc/$pid/exe" | cut -d' ' -f1)" = "$2" ]
}

join_here() {
	local token
	token=$(runuser -u agentsmith-server -- /usr/local/bin/agentsmith server token create --json --data-dir "$data" |
		python3 -I -c 'import json, sys; print(json.load(sys.stdin)["token"])')
	AGENTSMITH_JOIN_TOKEN=$token sh /root/from.sh --join "$url"
}

upgrade_agent() { curl -fsS --noproxy '*' "$url/install.sh" -o /root/served.sh && sh /root/served.sh --upgrade "$url"; }

fetch_trial() {
	local link
	link=$(curl -fsS -m 10 --noproxy '*' -H Metadata:true \
		'http://169.254.169.254/metadata/instance/compute/userData?api-version=2021-01-01&format=text' 2>/dev/null | base64 -d 2>/dev/null) || return 1
	[[ "$link" =~ ^https://[^[:space:]\"\\]+$ ]] || return 1
	# From standard input: neither the arguments nor an error show the link.
	printf 'url = "%s"\n' "$link" | curl -fs -m 300 --proto '=https' -o /root/trial.zip -K - || return 1
	rm -rf /root/trial
	python3 -I -m zipfile -e /root/trial.zip /root/trial
}

check_trial() {
	echo "$SUMS_SHA256  checksums.txt" | sha256sum -c - && sha256sum -c checksums.txt
}

upgrade_main() {
	set +x
	set -euo pipefail
	umask 022
	chmod 0700 /root
	limit_life
	local new old_sum new_sum machine
	export AGENTSMITH_NONINTERACTIVE=1 HOME=/root

	quietly "fetched the public installer of $FROM" curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 -o /root/from.sh \
		"https://github.com/agent-grid/agentsmith/releases/download/$FROM/install.sh"
	AGENTSMITH_VERSION=$FROM quietly "installed the dashboard $FROM" sh /root/from.sh --server --listen 127.0.0.1:7878 --public-url "$url" --insecure-http
	quietly "the dashboard answers" until_true 60 healthy
	AGENTSMITH_VERSION=$FROM quietly "installed the agent $FROM" join_here
	[ "$(/usr/local/bin/agentsmith version)" = "agentsmith $FROM" ] || die "the installed version is not $FROM"
	quietly "the agent $FROM reports to the dashboard" until_true 90 reported "$FROM"
	old_sum=$(sha256sum /usr/local/bin/agentsmith | cut -d' ' -f1)
	quietly "both run $FROM" eval "running agentsmith-server $old_sum && running agentsmith-agent $old_sum"
	machine=$(database | sed -n '2s/ .*//p')

	quietly "fetched the trial's files" until_true 600 fetch_trial
	cd /root/trial
	quietly "the trial's files match its log" check_trial
	chmod 0755 agentsmith-linux-amd64
	new=$(./agentsmith-linux-amd64 version)
	new=${new#agentsmith }
	new_sum=$(sha256sum agentsmith-linux-amd64 | cut -d' ' -f1)
	[ "$new" != "$FROM" ] || die "the trial has the version $FROM too"
	say "upgrading $FROM to $new"

	quietly "upgraded the dashboard" sh ./install.sh --server --from-dist /root/trial
	quietly "the dashboard answers again" until_true 60 healthy
	quietly "upgraded the agent" upgrade_agent
	[ "$(/usr/local/bin/agentsmith version)" = "agentsmith $new" ] || die "the installed version is not $new"
	quietly "the agent $new reports to the dashboard" until_true 90 reported "$new"
	sleep 30 # a service that keeps failing would show by now
	quietly "both run the trial's file" eval "running agentsmith-server $new_sum && running agentsmith-agent $new_sum"
	[ "$(database | sed -n '2s/ .*//p')" = "$machine" ] || die "the dashboard lost the machine it had"
	quietly "the database is whole and kept its machine" reported "$new"
	healthy || die "the dashboard does not answer"
	say "upgrade ok"
	sync
	sleep 20 # for the console log
}
