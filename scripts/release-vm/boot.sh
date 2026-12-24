# shellcheck shell=bash
# Runs once, as root, on a new release VM. release_vm.py sends it as custom
# data: it puts the interpreter line and the values below in front, and
# SECRET and the call of `main` after it. This file only defines functions.
#
#   MODE            run, or probe (SECRET is then a harmless marker). The third
#                   kind of VM runs upgrade.sh instead of `main`
#   POWER_OFF_AT    when the VM powers itself off, in seconds since the epoch
#   RUNNER_VERSION, RUNNER_SHA256
#   SENT_AS         how this script begins once it is base64, as Azure keeps it
#   SECRET          the single-use registration
#
# SECRET is never exported, printed or written by this script, and is no
# command's argument. Anything that goes wrong powers the VM off.

say() {
	echo "release-vm: $*"
	echo "release-vm: $*" >/dev/console 2>/dev/null || :
}

die() {
	say "failed: $*"
	exit 1
}

# forget_copies ROOT: remove the copies that cloud-init and the Azure agent keep.
forget_copies() {
	rm -rf -- "$1"/var/lib/waagent/ovf-env.xml "$1"/var/lib/waagent/CustomData \
		"$1"/var/lib/cloud/instances/*/user-data.txt* \
		"$1"/var/lib/cloud/instances/*/cloud-config.txt \
		"$1"/var/lib/cloud/instances/*/obj.pkl \
		"$1"/var/lib/cloud/instances/*/scripts \
		"$1"/run/cloud-init/instance-data-sensitive.json \
		"$1"/run/cloud-init/combined-cloud-config.json
}

secret_forms() { printf '%s\n' "$SECRET" "$SENT_AS"; }

# no_copies DIR...: fail, naming the files, if one still holds the secret.
no_copies() {
	local found
	# grep has to find it where it is, or finding nothing means nothing.
	secret_forms | grep -cF -f <(secret_forms) >/dev/null || die "the search for copies does not work"
	found=$(grep -rlsF -D skip -f <(secret_forms) -- "$@") || :
	[ -z "$found" ] || die "a copy of the registration is left in: $found"
}

# The provisioning CD holds the custom data too.
drop_cd() {
	local cd
	for cd in /sys/block/sr*; do
		[ -e "$cd" ] || continue
		umount "/dev/${cd##*/}" 2>/dev/null || :
		echo 1 >"$cd/device/delete"
	done
	udevadm settle || :
	for cd in /dev/sr*; do
		[ ! -e "$cd" ] || die "the provisioning CD is still there"
	done
}

as_runner() {
	(
		cd /home/runner
		exec setpriv --reuid runner --regid runner --clear-groups --no-new-privs --inh-caps=-all \
			env -i HOME=/home/runner USER=runner LANG=C.UTF-8 PATH=/usr/local/bin:/usr/bin:/bin "$@"
	)
}

# The job's account: no sudo, no other group, and no way to the two addresses
# Azure serves a VM's own data from.
make_runner_account() {
	local address
	useradd --create-home --shell /bin/bash runner
	chmod 0700 /home/runner
	for address in 169.254.169.254 168.63.129.16; do
		iptables -w 30 -I OUTPUT 1 -d "$address" -m owner --uid-owner runner -j REJECT
	done
	[ "$(id -Gn runner)" = runner ] || die "the runner's account is in another group"
}

check_runner_account() {
	local metadata='http://169.254.169.254/metadata/instance?api-version=2021-02-01' answer
	answer=$(curl -fsS -m 10 --noproxy '*' -H Metadata:true "$metadata") || die "root can't read the metadata, so the next checks mean nothing"
	[[ "$answer" == *'"compute"'* ]] || die "root's answer from the metadata address is not the VM's data"
	if grep -cF -f <(secret_forms) <<<"$answer" >/dev/null; then die "the metadata address serves the registration"; fi
	say "the metadata address does not serve the registration"
	! as_runner curl -s -m 5 --noproxy '*' -H Metadata:true -o /dev/null "$metadata" || die "the runner's account reaches the metadata address"
	! as_runner curl -s -m 5 --noproxy '*' -o /dev/null 'http://168.63.129.16/?comp=versions' || die "the runner's account reaches Azure's platform address"
	! as_runner sudo -n true 2>/dev/null || die "the runner's account has sudo"
	! as_runner ls /root >/dev/null 2>&1 || die "the runner's account reads root's files"
	say "the runner's account reaches neither the metadata nor the platform address"
	as_runner curl -fsS -m 30 -o /dev/null https://github.com/ || die "the runner's account can't reach GitHub"
}

install_packages() {
	local try
	export DEBIAN_FRONTEND=noninteractive
	systemctl stop unattended-upgrades apt-daily.timer apt-daily-upgrade.timer 2>/dev/null || :
	for try in 1 2 3; do
		if apt-get -o DPkg::Lock::Timeout=120 -qq update &&
			apt-get -o DPkg::Lock::Timeout=120 -qq install --no-install-recommends \
				ca-certificates curl gcc git libc6-dev python3 >/dev/null; then
			return
		fi
		sleep $((try * 5))
	done
	die "the packages did not install"
}

install_runner() {
	local dir=/home/runner/actions-runner file=/root/runner.tar.gz
	curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 -o "$file" \
		"https://github.com/actions/runner/releases/download/v$RUNNER_VERSION/actions-runner-linux-x64-$RUNNER_VERSION.tar.gz"
	echo "$RUNNER_SHA256  $file" | sha256sum -c - >/dev/null || die "the runner's checksum is wrong"
	mkdir "$dir"
	tar -xzf "$file" -C "$dir" --no-same-owner
	rm "$file"
	"$dir/bin/installdependencies.sh" >/dev/null
	chown -R runner:runner "$dir"
	# The runner writes the registration into files in here, with the job's
	# umask, so the folder is what keeps them private. After tar, which gives it
	# the archive's mode. Never make those files: the runner fails on empty ones.
	chmod 0700 "$dir"
}

# The runner takes the registration from its environment, removes it there,
# and exits after one job. setpriv, unlike env or runuser, needs no argument
# for it. The files a job makes need the usual umask: it ends up in packages.
start_runner() {
	umask 022
	cd /home/runner/actions-runner
	export HOME=/home/runner USER=runner LOGNAME=runner LANG=C.UTF-8 PATH=/usr/local/bin:/usr/bin:/bin
	export ACTIONS_RUNNER_INPUT_JITCONFIG="$SECRET"
	exec setpriv --reuid runner --regid runner --clear-groups --no-new-privs --inh-caps=-all ./run.sh
}

# limit_life: the VM ends at its time, and as soon as this script does. Nobody
# signs in, and Azure can run nothing on it.
limit_life() {
	trap 'systemctl poweroff' EXIT
	local unit left=$((POWER_OFF_AT - $(date +%s)))
	[ "$left" -gt 0 ] || die "it is past the end time"
	systemd-run --quiet --on-active="$left" --timer-property=AccuracySec=1s systemctl poweroff --force
	say "started, powers off in $left s"

	for unit in walinuxagent.service ssh.socket ssh.service; do
		systemctl mask --now --quiet "$unit" 2>/dev/null || :
		! systemctl is-active --quiet "$unit" || die "$unit still runs"
	done
}

main() {
	set +x
	set -euo pipefail
	umask 077
	limit_life
	drop_cd
	forget_copies ""
	no_copies /dev/shm /etc /home /opt /root /run /srv /tmp /usr/local /var
	say "no copy of the registration is left"

	make_runner_account
	install_packages
	check_runner_account
	say "the runner's account is closed in"
	install_runner
	# Once more: something could have written one while the packages installed.
	no_copies /dev/shm /etc /home /opt /root /run /srv /tmp /usr/local /var

	if [ "$MODE" = probe ]; then
		as_runner /home/runner/actions-runner/bin/Runner.Listener --version >/dev/null || die "the runner does not start"
		SECRET=
		say "probe ok"
		sync
		sleep 20 # for the console log
		return
	fi
	say "starting the runner"
	start_runner &
	SECRET=
	wait "$!" || say "the runner exited with $?"
}
