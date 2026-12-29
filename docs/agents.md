# Agent runbook: add a machine to an AgentSmith fleet

A runbook for an AI agent or a person: add a CI machine to an AgentSmith fleet, from the repo check to a job running on the new runner.

- As a skill: [`skills/agentsmith-setup/SKILL.md`](../skills/agentsmith-setup/SKILL.md).
- Background: [Self-hosted runners in 5 minutes](self-hosted-runners-in-5-minutes.md), [How AgentSmith works](how-it-works.md).

**Versions.** Needs the non-interactive flags (`--json`, `--token-file`, `--password-file`, `install.sh --non-interactive`), `agentsmith doctor` and exit codes 0–6, on main since [#97](https://github.com/agent-grid/agentsmith/pull/97). A flag rejected as unknown means the dashboard serves an older release: ask the admin to copy current release files into `dist/` ([full setup, step 4](setup.md#full-setup)).

**Fresh shells.** Every code block runs in a new `sh`, `bash` or `zsh`. Replace the placeholders (`dashboard.example.com`, `acme/web`, `ci`, `ci-web`, `build-1`) in each. Of two blocks that do the same thing (HTTPS or plain HTTP, path A or path B), run only the one that fits.

**Routes.**

- **Full setup** (machine plus runner): steps 0 to 8 in order.
- **Enrollment only** (no runner yet, for example no GitHub token): steps [0](#0-collect-the-inputs), [2](#2-set-up-the-runner-account), [4](#4-join-runner) and step 4's **Check**. The admin makes the join token with step 3's "without a runner" block. Add a runner later from step 5.

## 🔒&nbsp;Two places, two trust levels

A runner runs whatever a workflow tells it to, as its OS user, and every CI job can read what that account can read. So the work is split:

| | **Admin side** (trusted) | **Runner account** (runs CI jobs) |
|---|---|---|
| What it is | Your workstation, or an admin account on the CI machine that never runs jobs | A dedicated OS account on the CI machine (`ci-web`) |
| Holds | `gh` with admin rights on the repo, `sudo`, the dashboard login | Only AgentSmith's machine credential and the runners |
| Never holds | | `gh` or PAT logins, SSH keys to other hosts, agent API keys, `sudo` rights, admin group membership |

Commands are marked **[admin]** or **[runner]**. Run **[runner]** commands as the runner account: log in as it, use `ssh -a ci-web@build-1` (no agent forwarding), or prefix `sudo -iu ci-web` from an admin account on the same machine.

## 🚦&nbsp;Rules for the agent

1. **Secrets never go in arguments.** Join tokens, registration tokens and passwords go on stdin (`-`), in a file created under `umask 077`, or in an environment variable read from such a file. Never type, `echo` or print one. Delete secret files once used.
2. **Never sign `gh` in inside the runner account, and leave no agent credentials there.** GitHub admin steps run on the admin side only. If you run inside it, stop at the [handoff](#handoff-agent-inside-the-runner-account) before anything registers or starts a runner.
3. **Public repos: stop and ask the user.** Go ahead only with all three in place: a fork guard on every self-hosted job (its `if:` skips pull requests from forks), approval required for all outside contributors, and maintainers who never approve a fork's run ([public repos](public-repos.md)). The dashboard won't add runners to one.
4. **One runner account per repo or trust level.** Runners in one account can change each other's files.
5. **Never add `--allow-http` on your own.** Plain `http://` is acceptable only over an encrypted overlay such as Tailscale or WireGuard. Ask the user to confirm.
6. **Do not touch runners you did not create.** AgentSmith lists them as `observed`.
7. **Change workflows by pull request.** Never push to the default branch.
8. **Stop and ask** for anything that needs a human: a missing token, MFA, a public repo, an account with sudo, a choice between accounts.

## 🧭&nbsp;0. Collect the inputs

| Input | Placeholder | From |
|---|---|---|
| Dashboard URL | `https://dashboard.example.com:7878` | The admin. No trailing path. |
| Join token | file `~/.agentsmith-join-token` holding `asj_…` | The admin, [step 3](#3-get-a-join-token-admin). Single use, valid for 1 hour. Any `0600` file the account owns; with another name, change every block. |
| Repository | `acme/web` | The user. Must be private, checked in [step 1](#1-check-the-repository-admin). |
| Runner role label | `size-s` | The runner's one role, `ci` by default: lower case, 2–32 characters, no machine or repo name, no release-lane word (release, sign, deploy, publish, ship, prod, upload, promote, notarize). |
| Runner account | `ci-web` | Set up in [step 2](#2-set-up-the-runner-account). |
| Machine name | `build-1` | Your choice, shown on the dashboard (`--name`). Default: `hostname -s`. |

Tokens belong in files, not in chat. If one was pasted into a chat that is kept or shared, ask for a new one and let the pasted one expire unused.

## 🔍&nbsp;1. Check the repository [admin]

```sh
REPO=acme/web
gh repo view "$REPO" --json visibility --jq .visibility    # PRIVATE or INTERNAL; PUBLIC: stop and ask
```

- `PUBLIC`: stop and ask ([rule 3](#rules-for-the-agent)). If the user confirms all three controls, use a join token without a runner and [step 5](#5-add-a-runner).
- `PRIVATE` or `INTERNAL`: under Settings → Actions → General, "Run workflows from fork pull requests" must be off, unless everyone with read access is trusted.
- Everyone who can push to the repo or edit its workflows can run code on the runner. That includes code a workflow checks out, such as a fork's branch. Attach it only if you trust all of them.

## 💻&nbsp;2. Set up the runner account

- **Path A**: an admin account with sudo on the CI machine. Recommended; required on macOS for an always-on runner.
- **Path B**: only a shell in the runner account.

Path A needs **passwordless or interactive sudo**: `sudo -n true` succeeds, or you have a terminal to type the password in. With neither, ask the user to run the `[admin]` lines that start with `sudo`.

### Path A: admin account on the CI machine

**Create the account [admin].** On Linux:

```sh
RUNNER_USER=ci-web
sudo useradd --create-home --shell /bin/bash "$RUNNER_USER"    # no sudo group, no password
```

On macOS, ask the user to create a Standard (not Administrator) user in System Settings → Users & Groups.

**Check it [admin].** No sudo rights, no admin group:

```sh
RUNNER_USER=ci-web
sudo -l -U "$RUNNER_USER"      # must say the user is not allowed to run sudo
id -Gn "$RUNNER_USER"          # must not list sudo, wheel, admin or another admin group
sudo -iu "$RUNNER_USER" sh -c 'command -v gh >/dev/null && gh auth status 2>&1 | head -n 3; ls -A ~/.ssh 2>/dev/null'    # runs as ci-web
```

Good result on Linux (macOS lists `staff` and other non-admin groups). The last command prints nothing, or only public files such as `known_hosts`:

```text
User ci-web is not allowed to run sudo on build-1.
ci-web
```

Stop and ask if `sudo -l -U` lists any rule, an admin group shows up, the account is signed in to `gh`, or it holds private SSH keys. For an account that existed before, also ask the admin to confirm it has no other administrative rights.

**Install the binary, root-owned [admin].** Fetch the installer into a new private directory. Run one of these two blocks.

HTTPS dashboard:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
umask 077
d=$(mktemp -d) &&
  test "$(curl -fsS --proto '=https' -L --max-redirs 0 -w '%{http_code}' -o "$d/install.sh" "$DASHBOARD_URL/install.sh")" = 200 &&
  echo "installer: $d/install.sh"
```

Plain `http://` dashboard, only on a confirmed encrypted overlay (rule 5). `--noproxy '*'` and the no-redirect check keep the download on the overlay address, so a reverse proxy must serve the file there without a redirect:

```sh
DASHBOARD_URL=http://dashboard.example.com:7878
umask 077
d=$(mktemp -d) &&
  test "$(curl -fsS --noproxy '*' -L --max-redirs 0 -w '%{http_code}' -o "$d/install.sh" "$DASHBOARD_URL/install.sh")" = 200 &&
  echo "installer: $d/install.sh"
```

Read the installer, then set `d` to the directory printed above and install:

```sh
d=/tmp/tmp.AbC123            # the directory printed above
sudo sh "$d/install.sh" --non-interactive && rm -rf "$d"
ls -l /usr/local/bin/agentsmith       # owned by root, not writable by others
```

As root without `--join`, the installer only verifies the SHA-256 and installs the binary.

As root **with** `--join` (the dashboard's `curl -fsS --connect-timeout 10 … /join/<code> | sh`), it creates the no-sudo system account `agentsmith` (home `/var/lib/agentsmith-agent`) and installs the service with `--user agentsmith`; `--user NAME` picks another account ([full setup](setup.md#step-by-step)). It refuses an account in the `sudo`, `wheel`, `admin`, `root`, `docker`, `lxd`, `incus`, `libvirt` or `disk` group, with sudo or doas rights, with SSH login keys, or that runs an AgentSmith dashboard. An existing `agentsmith` account it did not create is never taken over. It ends with `Installed: agent runs as 'agentsmith' (no sudo); runners will run as this account.`, or without a route to the dashboard, `Can't reach the dashboard at <url>. Is this machine on the same network (Tailscale)?`

> [!WARNING]
> Runner jobs can write files in the account's home, including `~/.ssh/authorized_keys`. Add `DenyUsers agentsmith` to `/etc/ssh/sshd_config` on machines that run sshd.

### Move a root agent to the `agentsmith` account

A machine enrolled as root by an earlier installer runs an observe-only agent that never starts managed runners. To move it, keeping its state:

1. On the dashboard, drain it (Manage → Drain) and wait for **Drained**.
2. On the machine, stop the root agent:
   ```sh
   sudo agentsmith service uninstall agent
   ```
3. Set the state aside:
   ```sh
   sudo mv ~root/.agentsmith ~root/.agentsmith.root-agent
   ```
4. Paste a new Add machine command as root.
5. When the new machine reads **Online · First heartbeat received**, disconnect the old one on the dashboard (Manage → Disconnect).

Observed runners keep running throughout (#122). Keep `~root/.agentsmith.root-agent` for a while: it holds the old enrollment and logs.

### Path B: only the runner account

Two ways to get a shell in the runner account:

- **Better: drive it from the admin side** over `ssh -a ci-web@build-1` (`-a`: no agent forwarding). Nothing to hand off.
- **The agent runs inside the runner account.** It may run the checks and install the binary below, then **must hand off** before step 4: see [Handoff](#handoff-agent-inside-the-runner-account).

**Check it.** Ask the admin to run `sudo -l -U ci-web` and confirm no sudo rules and no other administrative rights; that cannot be checked from inside. Then, in the account:

```sh
sudo -n true 2>/dev/null && echo "STOP: passwordless sudo" || echo "ok: no passwordless sudo"
id -Gn                     # must not list sudo, wheel or admin
gh auth status 2>&1 | head -n 3    # must not be logged in
```

**Install the binary** to `~/.local/bin`. `AGENTSMITH_INSTALL_DIR` keeps the installer from trying `sudo`. Run one of these two blocks.

HTTPS dashboard:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
umask 077
d=$(mktemp -d) &&
  test "$(curl -fsS --proto '=https' -L --max-redirs 0 -w '%{http_code}' -o "$d/install.sh" "$DASHBOARD_URL/install.sh")" = 200 &&
  AGENTSMITH_INSTALL_DIR="$HOME/.local/bin" sh "$d/install.sh" --non-interactive
rc=$?; rm -rf "$d"; (exit "$rc")
```

Plain `http://` dashboard, only on a confirmed encrypted overlay:

```sh
DASHBOARD_URL=http://dashboard.example.com:7878
umask 077
d=$(mktemp -d) &&
  test "$(curl -fsS --noproxy '*' -L --max-redirs 0 -w '%{http_code}' -o "$d/install.sh" "$DASHBOARD_URL/install.sh")" = 200 &&
  AGENTSMITH_INSTALL_DIR="$HOME/.local/bin" sh "$d/install.sh" --non-interactive
rc=$?; rm -rf "$d"; (exit "$rc")
```

The agent then runs as a user service. On Linux it stops at logout until the admin runs `sudo loginctl enable-linger ci-web` once. On macOS it runs only while `ci-web` is logged in; use path A for an always-on Mac.

### Handoff: agent inside the runner account

> [!WARNING]
> Stop here if the agent runs inside the runner account. Step 4 starts runners, a job can arrive at once, and the agent's process still holds its credentials.

1. **The agent** removes the credential files and keychain items it brought into this account, writes the remaining commands for the user (steps 3–6 of path B, real values filled in), and ends its session.
2. **The admin** finishes from a clean shell of the runner account (a fresh login, or `ssh -a ci-web@build-1`) with no agent running in it.
3. Afterwards an agent may continue from the admin side only: steps 7 and 8.

**Binary paths.** Runner-account blocks from here on set `AS`: `/usr/local/bin/agentsmith` in path A, `$HOME/.local/bin/agentsmith` in path B.

## 🔑&nbsp;3. Get a join token [admin]

Pick one:

- **Join token with a runner (preferred).** The dashboard mints the GitHub registration token, so no GitHub credential comes near the CI machine and [step 5](#5-add-a-runner) is not needed. Needs the repo on the dashboard's watch list and a provision token. (UI: Machines → Add machine → Options, tick "Also create a runner" with repo `acme/web` and role label `size-s`.)
- **Join token without a runner.** The runner comes later, in [step 5](#5-add-a-runner).

Run **one** block, once (each run makes a new token), on the dashboard host as the data directory's owner. The token goes into a new `0600` file and never appears in the output. Data directory: `~/.agentsmith/server` (`/var/lib/agentsmith` as root, `$AGENTSMITH_HOME/server` when that is set); for another, add `--data-dir DIR` to every `agentsmith server …` command, here and in [For the admin](#for-the-admin-set-up-the-dashboard-without-prompts).

With a runner:

```sh
umask 077
out=$(mktemp) &&
  agentsmith server token create --runner-repo acme/web --runner-labels size-s > "$out" &&
  rm -f ~/.agentsmith-join-token && head -n 1 "$out" > ~/.agentsmith-join-token &&
  test -s ~/.agentsmith-join-token && echo "join token saved"
rc=$?; rm -f "$out"; (exit "$rc")
```

Without a runner:

```sh
umask 077
out=$(mktemp) &&
  agentsmith server token create > "$out" &&
  rm -f ~/.agentsmith-join-token && head -n 1 "$out" > ~/.agentsmith-join-token &&
  test -s ~/.agentsmith-join-token && echo "join token saved"
rc=$?; rm -f "$out"; (exit "$rc")
```

- `--json` prints `{"id", "token", "expires_at", "command", "windows"}`, with `"short_command"` for `--short` and, when `"windows"` is `"ok"`, `"powershell_command"` and `"powershell_short_command"`. It holds the token: capture it to a file too.
- For a person pasting on the machine: `agentsmith server token create --short` prints a join code (`asc_…`, single use, 15 minutes) on line 1, the short command `curl -fsS [--noproxy '*'] <server-url>/join/<code> | sh` on line 2 and the full command on line 3. `agentsmith join` takes an `asc_` code like any join token.

Copy the file to the account that runs `join` (path A: the admin account; path B: the runner account) over a trusted channel, such as `scp` over the overlay, never chat. Keep the name `~/.agentsmith-join-token`: the step 4 blocks use it.

## 📡&nbsp;4. Join [runner]

**First, the account must not be enrolled yet.** `join` overwrites any `agent.json` it finds.

Proceed only if there is **no `agent.json`** in the account's agent home **and** `status` exits 3. Exit 3 alone is not enough: it also covers an incomplete `agent.json`, or one with an invalid server URL. Any other state (the file exists, a custom `AGENTSMITH_HOME`, or exit 0, 1 or 4) goes to the admin.

Path A, from the admin account. The block also stops if `ci-web`'s login sets `AGENTSMITH_HOME`, because the service uses `~ci-web/.agentsmith`:

```sh
RUNNER_USER=ci-web
# [runner] all three probes run as ci-web, in its login environment
custom_home=$(sudo -iu "$RUNNER_USER" printenv AGENTSMITH_HOME)
# the probe goes in on stdin (quoted heredoc), so only ci-web's own sh expands "$HOME"
sudo -iu "$RUNNER_USER" sh -s <<'PROBE'
test ! -e "$HOME/.agentsmith/agent.json" && test ! -L "$HOME/.agentsmith/agent.json"
PROBE
absent=$?
sudo -iu "$RUNNER_USER" /usr/local/bin/agentsmith status >/dev/null 2>&1
rc=$?
if [ -z "$custom_home" ] && [ "$absent" -eq 0 ] && [ "$rc" -eq 3 ]; then
  echo "ok: not enrolled (no agent.json, status exit 3)"
else
  echo "STOP: AGENTSMITH_HOME=[$custom_home], agent.json absent=$([ "$absent" -eq 0 ] && echo yes || echo no), status exit $rc: ask the admin"; (exit 1)
fi
```

Path B, in the runner account:

```sh
AGENT_HOME="${AGENTSMITH_HOME:-$HOME/.agentsmith}"    # the agent home status, join and the service use
"$HOME/.local/bin/agentsmith" status >/dev/null 2>&1
rc=$?
if [ ! -e "$AGENT_HOME/agent.json" ] && [ ! -L "$AGENT_HOME/agent.json" ] && [ "$rc" -eq 3 ]; then
  echo "ok: not enrolled (no $AGENT_HOME/agent.json, status exit 3)"
else
  echo "STOP: $AGENT_HOME/agent.json exists or status exited $rc (not 3): ask the admin"; (exit 1)
fi
```

If it prints `STOP`, stop and ask the admin.

**Re-enrolling on purpose.** First do the [Undo](#troubleshooting) steps. Then, as the runner account (path A: `sudo -iu ci-web` from the admin account), move the old config aside:

```sh
AGENT_HOME="${AGENTSMITH_HOME:-$HOME/.agentsmith}"    # the same agent home as the check
mv "$AGENT_HOME/agent.json" "$AGENT_HOME/agent.json.old"
```

Run the check again; it must print `ok`. Once the new join works, delete the old file, in the same account; it holds the revoked credential:

```sh
AGENT_HOME="${AGENTSMITH_HOME:-$HOME/.agentsmith}"
rm -f "$AGENT_HOME/agent.json.old"
```

**Then join.** Never join twice. Install the service and delete the token only if this attempt's `join` exited 0 or printed `Enrollment saved.`. That line with a non-zero exit means enrolled but no runner: install the service anyway (a managed runner needs the agent service) and recover the runner in step 5.

**Path A**, from the admin account. `ci-web` cannot read the admin's token file, so the admin shell passes it on stdin (`-`). Run one of these two blocks.

HTTPS dashboard:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
MACHINE_NAME=$(hostname -s)    # free choice shown on the dashboard, e.g. build-1; the host name is the default
log=$(mktemp)
# [runner] join runs as ci-web; the admin shell feeds it the token file on stdin
sudo -iu ci-web /usr/local/bin/agentsmith join "$DASHBOARD_URL" - --name "$MACHINE_NAME" < ~/.agentsmith-join-token > "$log" 2>&1
rc=$?
cat "$log"
if [ "$rc" -eq 0 ] || grep -q '^Enrollment saved\.' "$log"; then
  # [admin] the system service is installed as root, to run as ci-web
  sudo /usr/local/bin/agentsmith service install agent --user ci-web && rm -f ~/.agentsmith-join-token
else
  echo "join failed (exit $rc); the token file is kept"; (exit "$rc")
fi
rc=$?; rm -f "$log"; (exit "$rc")
```

Plain `http://` dashboard, only on a confirmed encrypted overlay. `--allow-http` goes after the `-`:

```sh
DASHBOARD_URL=http://dashboard.example.com:7878
MACHINE_NAME=$(hostname -s)    # free choice shown on the dashboard, e.g. build-1; the host name is the default
log=$(mktemp)
# [runner] join runs as ci-web; the admin shell feeds it the token file on stdin
sudo -iu ci-web /usr/local/bin/agentsmith join "$DASHBOARD_URL" - --allow-http --name "$MACHINE_NAME" < ~/.agentsmith-join-token > "$log" 2>&1
rc=$?
cat "$log"
if [ "$rc" -eq 0 ] || grep -q '^Enrollment saved\.' "$log"; then
  # [admin] the system service is installed as root, to run as ci-web
  sudo /usr/local/bin/agentsmith service install agent --user ci-web && rm -f ~/.agentsmith-join-token
else
  echo "join failed (exit $rc); the token file is kept"; (exit "$rc")
fi
rc=$?; rm -f "$log"; (exit "$rc")
```

**Path B**, in the runner account (after the handoff, if the agent was inside it). `--token-file` reads a `0600` file this account owns. Either the direct join, HTTPS:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
MACHINE_NAME=$(hostname -s)    # free choice shown on the dashboard, e.g. build-1; the host name is the default
AS="$HOME/.local/bin/agentsmith"
log=$(mktemp)
"$AS" join "$DASHBOARD_URL" --token-file ~/.agentsmith-join-token --name "$MACHINE_NAME" > "$log" 2>&1
rc=$?
cat "$log"
if [ "$rc" -eq 0 ] || grep -q '^Enrollment saved\.' "$log"; then
  "$AS" service install agent && rm -f ~/.agentsmith-join-token
else
  echo "join failed (exit $rc); the token file is kept"; (exit "$rc")
fi
rc=$?; rm -f "$log"; (exit "$rc")
```

or plain `http://` on a confirmed encrypted overlay:

```sh
DASHBOARD_URL=http://dashboard.example.com:7878
MACHINE_NAME=$(hostname -s)    # free choice shown on the dashboard, e.g. build-1; the host name is the default
AS="$HOME/.local/bin/agentsmith"
log=$(mktemp)
"$AS" join "$DASHBOARD_URL" --token-file ~/.agentsmith-join-token --allow-http --name "$MACHINE_NAME" > "$log" 2>&1
rc=$?
cat "$log"
if [ "$rc" -eq 0 ] || grep -q '^Enrollment saved\.' "$log"; then
  "$AS" service install agent && rm -f ~/.agentsmith-join-token
else
  echo "join failed (exit $rc); the token file is kept"; (exit "$rc")
fi
rc=$?; rm -f "$log"; (exit "$rc")
```

or the installer, which joins and installs the service in one go, even when the join's runner fails. `--non-interactive` never prompts and uses `sudo -n` only; `--join-token-file` reads a `0600` file you own. HTTPS:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
MACHINE_NAME=$(hostname -s)    # free choice shown on the dashboard, e.g. build-1; the host name is the default
umask 077
log=$(mktemp)
d=$(mktemp -d) &&
  test "$(curl -fsS --proto '=https' -L --max-redirs 0 -w '%{http_code}' -o "$d/install.sh" "$DASHBOARD_URL/install.sh")" = 200 &&
  AGENTSMITH_INSTALL_DIR="$HOME/.local/bin" sh "$d/install.sh" --non-interactive \
    --join "$DASHBOARD_URL" --join-token-file ~/.agentsmith-join-token --name "$MACHINE_NAME" > "$log" 2>&1
rc=$?
cat "$log"
if [ "$rc" -eq 0 ] || grep -q '^Enrollment saved\.' "$log"; then rm -f ~/.agentsmith-join-token; fi
rm -rf "$d" "$log"; (exit "$rc")
```

Plain `http://` on a confirmed encrypted overlay:

```sh
DASHBOARD_URL=http://dashboard.example.com:7878
MACHINE_NAME=$(hostname -s)    # free choice shown on the dashboard, e.g. build-1; the host name is the default
umask 077
log=$(mktemp)
d=$(mktemp -d) &&
  test "$(curl -fsS --noproxy '*' -L --max-redirs 0 -w '%{http_code}' -o "$d/install.sh" "$DASHBOARD_URL/install.sh")" = 200 &&
  AGENTSMITH_INSTALL_DIR="$HOME/.local/bin" sh "$d/install.sh" --non-interactive \
    --join "$DASHBOARD_URL" --join-token-file ~/.agentsmith-join-token --allow-http --name "$MACHINE_NAME" > "$log" 2>&1
rc=$?
cat "$log"
if [ "$rc" -eq 0 ] || grep -q '^Enrollment saved\.' "$log"; then rm -f ~/.agentsmith-join-token; fi
rm -rf "$d" "$log"; (exit "$rc")
```

**Success.** `join` exits 0, and so does the block after installing the service. With a join token without a runner, `join` prints only:

```text
Enrollment saved.
```

- A join token that creates a runner adds its download and registration lines, ending with `Managed runner added: <runner name>`.
- The installer route ends with `done; this machine should appear on the dashboard within 15 seconds`.
- `enrolled, but runner provisioning failed` (`runner_error` in `join --json`; installer: `enrolled and the agent service is installed, but the runner was not created`, exit 1): the machine is enrolled and the service installed. Add the runner in [step 5](#5-add-a-runner). Do not join again.
- Join failed: the token file is kept; see [Troubleshooting](#troubleshooting). A token refused as used or expired cannot be reused.

**Check.** Each block runs every check and exits with the first failure's code. Path A, from the admin account:

```sh
RUNNER_USER=ci-web
first=0
step() { "$@"; s=$?; [ "$first" -ne 0 ] || first=$s; }    # keeps the first failure
# [runner] Server:, Machine:, Health: reachable, then the runner table; exit 0
step sudo -iu "$RUNNER_USER" /usr/local/bin/agentsmith status
# [runner] "ok": true; exit 0
step sudo -iu "$RUNNER_USER" /usr/local/bin/agentsmith doctor --json
# [admin] the agent service runs as the runner account
if command -v systemctl >/dev/null 2>&1; then
  svc_user=$(systemctl show agentsmith-agent -p User --value)
else
  svc_user=$(plutil -extract UserName raw /Library/LaunchDaemons/dev.agentsmith.agent.plist)    # macOS
fi
echo "service runs as: $svc_user"                                    # ci-web
step test "$svc_user" = "$RUNNER_USER"
(exit "$first")
```

Path B, in the runner account:

```sh
AS="$HOME/.local/bin/agentsmith"
first=0
step() { "$@"; s=$?; [ "$first" -ne 0 ] || first=$s; }    # keeps the first failure
step "$AS" status            # Server:, Machine:, Health: reachable, then the runner table; exit 0
step "$AS" status --json     # "server_reachable": true
step "$AS" doctor --json     # "ok": true; exit 0
(exit "$first")
```

The machine appears on the dashboard's Machines page within 15 seconds.

Plain `doctor`, on a healthy path A machine on Linux with one runner:

```text
ok  install.binary       agentsmith v1.2.3 at /usr/local/bin/agentsmith
ok  install.home         /home/ci-web/.agentsmith (0700)
ok  install.config       enrolled as machine m_0123456789abcdef with https://dashboard.example.com:7878
ok  service              systemd system service agentsmith-agent.service is running
ok  server.health        https://dashboard.example.com:7878 is reachable
ok  server.auth          the server accepted this machine's credential (machine m_0123456789abcdef)
ok  runners.discovery    1 runner(s): 1 managed, 0 observed
ok  runner:build-1-3f9a  managed, online for acme/web
ok  github.api           api.github.com is reachable over HTTPS
```

On macOS the service row reads `launchd system service dev.agentsmith.agent is running` (path B: `user service`). With no runners on the host, `runners.discovery` says `0 runner(s): 0 managed, 0 observed`.

`doctor` is read-only apart from one ordinary heartbeat. `--json` prints `{"ok", "checks": [{"name", "status", "message", "fix"}]}`: each `status` is `ok`, `warn` or `fail`, and every `warn` and `fail` carries a one-line `fix`. Exit 0 when nothing fails, 6 otherwise.

| Check | Looks at |
|---|---|
| `install.binary` | Path and version. Warns when `agentsmith` is not on `PATH`, or `PATH` finds another copy |
| `install.home` | `~/.agentsmith` exists and is `0700` |
| `install.config` | `agent.json` is `0600`, valid and enrolled |
| `service` | The launchd or systemd service is installed and running |
| `server.health` | `GET /healthz` on the dashboard |
| `server.auth` | A heartbeat is accepted. `fail` says why: credential refused (revoked), heartbeat did not arrive, or another HTTP status |
| `runners.discovery` | `ps` works |
| `runner:<name>` | One per runner. Managed: `ok` with a connected listener, `warn` while `run.sh` runs but the listener is not connected yet, `fail` when offline or its directory is gone |
| `github.api` | One anonymous HTTPS request to `api.github.com`; no token is sent |

Not enrolled: the `server.*` checks are left out.

**Enrollment only (no runner): skip step 5.** You are done; step 5 adds a runner later. If the join token created the runner, go to step 6. Otherwise go to step 5.

## 🔧&nbsp;5. Add a runner

Skip this if the join token created the runner; [step 6](#6-check-the-runner) shows it.

A **registration token** registers runners with one repo. It lasts 1 hour and can register several runners (`--count`). Mint it on the admin side and send only that token to the runner account.

**Path A**, `gh` in the admin account on the same machine:

```sh
REPO=acme/web
LABEL=size-s
RUNNER_USER=ci-web
# [admin] gh mints the registration token; [runner] runner add runs as ci-web through sudo -iu
gh api -X POST "repos/$REPO/actions/runners/registration-token" --jq .token \
  | sudo -iu "$RUNNER_USER" /usr/local/bin/agentsmith runner add --repo "$REPO" --labels "$LABEL" --token -
```

**From another machine**, with SSH into the runner account:

```sh
REPO=acme/web
LABEL=size-s
gh api -X POST "repos/$REPO/actions/runners/registration-token" --jq .token \
  | ssh -a ci-web@build-1 "/usr/local/bin/agentsmith runner add --repo $REPO --labels $LABEL --token -"
# path B binary: replace /usr/local/bin/agentsmith with \$HOME/.local/bin/agentsmith
```

Without SSH, the admin saves the token into a new `0600` file owned by `ci-web` in its home (`--token-file` refuses a file group or others can read). Then, in the runner account:

```sh
AS=/usr/local/bin/agentsmith            # path B: AS="$HOME/.local/bin/agentsmith"
"$AS" runner add --repo acme/web --labels size-s --token-file ~/.agentsmith-runner-token &&
  rm -f ~/.agentsmith-runner-token
```

- The runner is named `<os>-<arch>-<n>` (`linux-x64-1`) and carries GitHub's default labels (`self-hosted`, OS, architecture) plus its one role label. Jobs that ask for less than the role, such as `runs-on: self-hosted` alone, can land on it too: check the repo for such jobs first, release and deploy jobs above all. Machine- or repo-named labels are refused.
- `--labels` sets the role (`ci` when omitted) plus any `as-<slug>` rule labels: lower case, 2–32 characters, no release-lane word.
- `--no-default-labels` registers the runner without GitHub's own labels, so it has only what `--labels` names, and that must include the role. A machine that the dashboard is to stop on its own needs runners without GitHub's labels too, but of an organization, which this command doesn't add ([azure-power.md](azure-power.md#what-a-stop-needs-besides)). Only jobs whose `runs-on` names nothing beyond these labels reach it, such as `runs-on: size-s`; `[self-hosted, size-s]` never does. It works only with this command: a join token with it is refused, and orders from the dashboard have no such option.
- `--count N` (1–8) adds several runners. Each wants a CPU core and a few GB of RAM.
- `--json` prints `{"runners": [{"name", "repo", "labels", "version"}]}`, with `"no_default_labels": true` for a runner added that way; runner output then goes to stderr.

**Linux runner dependencies [admin].** If `runner add` stops with the hint `run sudo ./bin/installdependencies.sh`:

> [!WARNING]
> Do not run that script as root from the runner account's directory: `ci-web` can rewrite it.

Install the packages with the OS package manager instead (Debian or Ubuntu, usually `sudo apt-get install -y libicu-dev libkrb5-3 zlib1g libssl3`). Then delete the directory `runner add` kept and repeat this step.

## 🩺&nbsp;6. Check the runner

**[runner]**

```sh
AS=/usr/local/bin/agentsmith            # path B: AS="$HOME/.local/bin/agentsmith"
"$AS" runner list
"$AS" runner list --json     # items[].managed true, items[].state "online"
```

Expect one row per runner: `KIND managed`, `STATE online` (`busy` during a job; `offline` for up to 10 seconds after `runner add`).

**[admin]**, from GitHub's side:

```sh
REPO=acme/web
gh api --paginate "repos/$REPO/actions/runners" \
  --jq '.runners[] | {name, status, busy, labels: [.labels[].name]}'
```

Expect your runner (`linux-x64-1`) with `"status": "online"`, the default platform labels and its role.

### Windows: name a runner this agent only watches [admin]

On Windows an elevated prompt cannot write the agent's state. From an elevated PowerShell (or as SYSTEM), with the `agentsmith-agent` service running, `runner observe` hands the entry to the agent service:

```powershell
# [admin] elevated PowerShell; the agent service writes the entry
& "$env:ProgramFiles\agentsmith\agentsmith.exe" runner observe C:\runners\build-1-release --name build-1-release --repo acme/web --id 1234
# [admin] an organization runner: --repo with the owner alone (needed for job attribution)
& "$env:ProgramFiles\agentsmith\agentsmith.exe" runner observe C:\runners\build-2 --name build-2 --repo acme
# [admin] keep the entry while its runner's folder exists; remove the folder first
& "$env:ProgramFiles\agentsmith\agentsmith.exe" runner unobserve C:\runners\build-2
# [admin] read-only, answered by the agent service
& "$env:ProgramFiles\agentsmith\agentsmith.exe" runner list
```

- The root must be a drive-letter path (no `\\server\share` or `\\?\` paths) outside the agent home. It need not exist.
- The agent never starts, stops or changes the observed runner.
- If the runner scan fails, `runner list` adds `runner process discovery failed or is unavailable; runners listed from agent.json only`.
- Service stopped: `start the agentsmith-agent service, or run as the agent account`. A non-elevated account other than the agent account is refused.

To remove one entry, run `agentsmith runner unobserve ROOT` as the agent account on macOS or Linux, or from elevated PowerShell on Windows. It matches roots like `observe` and removes only that entry, leaving the runner and its directory alone. A managed root is refused: use `runner remove` for managed runners. No match exits 1. Before acting (and in `--help`), the command says that removing the entry can reopen managed admission (not yet built: #227); remove the runner's folder first and keep the entry while the folder exists. There is no prompt.

## 🧪&nbsp;7. Prove that a job runs on it [admin]

Check that the machine shows Online on the dashboard's Machines page and picks up the next job that targets its labels (after step 8, the next run of the job you moved).

## 🔖&nbsp;8. Switch `runs-on` [admin]

Once the machine is online, move one real job over, by pull request:

```yaml
# before: GitHub-hosted
jobs:
  test:
    runs-on: ubuntu-latest
```

```yaml
# after: any size-s runner of that platform in the repo (the capability line)
jobs:
  test:
    runs-on: [self-hosted, Linux, X64, size-s]
```

- A job goes to a runner that has **every** label in its `runs-on`. Ask for the platform and the role (`[self-hosted, macOS, ARM64, size-s]` on a Mac), never a machine's name. Never leave the role out: the defaults alone also match a release runner of that platform.
- A separate lane uses another role, `[self-hosted, Linux, X64, size-m]`, on runners added with `--labels size-m`.
- Self-hosted machines lack the hosted images' preinstalled tools: keep `actions/setup-*` steps, or install toolchains once.

Watch the PR's checks. A job that stays queued means no online runner has all of its labels.

## 📝&nbsp;Exit codes and errors

An error is one line on stderr, `agentsmith: error: …`, ending with the next step.

| Code | Meaning |
|---:|---|
| 0 | Success (also `-h`). |
| 1 | Any other failure. Read the error line. |
| 2 | Usage: unknown command or flag, an unexpected, missing or conflicting argument, or a secret missing, empty, readable by others or offered on a terminal. Nothing changed. Fix the command; pipe the secret in or use a `0600` file. |
| 3 | Not enrolled (for `server` commands: no `server.json`). Run `join` (or `server init`). |
| 4 | `join` or `status` could not reach the dashboard. Check `/healthz` and the network. |
| 5 | The dashboard refused the join token (HTTP 401 or 403 on join). Get a new one. |
| 6 | `doctor` or `server doctor` found at least one `fail`. Apply each failing check's `fix`. |

`install.sh` exits 0, 1 or 2, or its `agentsmith join`'s 3–5. Releases before #97 exit 1 for every failure and print `error: …`.

With `--json`, stdout holds exactly one JSON object and progress goes to stderr:

- `join`, `status` and `doctor` print their normal result even when they exit non-zero: it says what failed (`runner_error`, `server_reachable`, the failed checks).
- `runner add` prints its result when it created at least one runner.
- Any other failure prints `{"error": {"code", "message"}}`; `code` is `usage`, `not_configured`, `unreachable`, `auth_refused`, `check_failed` or `error`.

## 🔄&nbsp;Drain a machine before a reboot [admin]

On the dashboard host: `agentsmith server drain <machine> --until reboot --wait`.

- Exit 0 means safe to reboot; 3, 4 and 5 mean still draining, offline or idle.
- While an observed runner runs a job, the command keeps waiting and times out with 5.
- `agentsmith server undrain <machine>` returns it to service; on the CI machine, `agentsmith agent undrain` does the same without the server.
- On the dashboard's own machine, "until reboot" never ends by itself. Run `server undrain` after the reboot, or choose `--until undrain`.

## 🧰&nbsp;Troubleshooting

Start with `/usr/local/bin/agentsmith doctor` as the runner account (path B: `~/.local/bin/agentsmith doctor`), then `status`.

| Message or symptom | Fix |
|---|---|
| `enrolled, but runner provisioning failed` (`runner_error` in `join --json`) | Keep the enrollment; install the service (step 4), then add the runner in step 5. Do not join again. |
| `run sudo ./bin/installdependencies.sh` (Linux) | Install the missing libraries with the OS package manager on the admin side (step 5), not with that script. |
| `--join needs a join token` (installer), `join token required` (exit 2) | Pass `--token-file ~/.agentsmith-join-token` (installer: `--join-token-file`), pipe it to `-`, or set `AGENTSMITH_JOIN_TOKEN` from a `0600` file. |
| `token on stdin is empty`, `the secret file is empty`, `the secret file is accessible to group or others` (exit 2); installer: `the --join-token-file file is accessible to group or others`, `--join-token-file must name a regular file you own` | The token file must be non-empty, `0600` and owned by this account: `chmod 600` it, or copy it into this account's home as a new file under `umask 077`. |
| `` `join URL -` reads the token from stdin, which is a terminal `` (exit 2) | Nothing was piped in. Use `--token-file`. |
| `unexpected extra argument` (exit 2) | Remove it; never pass a token as an argument. |
| `the server refused the join token (invalid, expired or used up)` (exit 5) | Ask the admin for a new one. |
| `the server refused this join token (HTTP 403)` (exit 5) | The token's runner repo is no longer watched, or its lifetime is too long for a runner token. Ask the admin to watch the repo, or for a join token without a runner (then step 5). |
| `the server could not get a runner registration token from GitHub (HTTP 502)` | The join token was not used. The admin checks the provision token (`Administration: write` on the repo); then run the same join again. |
| `cannot reach the server at …` (exit 4) | `curl -fsS https://dashboard.example.com:7878/healthz` (add `--noproxy '*'` for `http://`); check the overlay. |
| `plain HTTP to a non-loopback server requires --allow-http` (exit 2) | Rule 5: ask the user first. |
| `this machine is not enrolled (no agent.json in …)` (exit 3) | Run step 4 as the runner account. |
| `Health: unreachable` in `status`, exit 4 | Ask the admin. The agent queues samples and resends them. |
| `unsafe agent home: … is owned by uid N; agent state and every directory on its path must be owned by uid M or root (fix the owner or move AGENTSMITH_HOME)`, `… is writable by group or others (mode …); agent state and every directory on its path must not be`, `… has an ACL entry that lets another account change it`; in the agent log, `managed runner … not started:` plus one of these | Fix the owner, the mode (`chmod go-w`) or the ACL (`chmod -a` on macOS, `setfacl -x` on Linux) of the agent home, the runner directory or a directory above, or set `AGENTSMITH_HOME` to a directory this account owns. The agent retries on its next tick. |
| `agent.json must be a regular file with permissions 0600` | `chmod 600 ~/.agentsmith/agent.json`. |
| `agent runs as root: managed runners are observed only and never started` in the agent log | `sudo /usr/local/bin/agentsmith service install agent --user ci-web`. |
| `server.auth` fails in `doctor` | `refused this machine's credential`: the admin revoked the machine; get a new join token and join again. `did not reach the server` or another HTTP status: fix the network or the server; do not re-enroll. |
| `runner add must run as the runner's non-root user, not root` | Run it as the runner account (`sudo -iu ci-web …`). |
| `a GitHub runner registration token is required` (exit 2) | Mint one on the admin side (step 5) and pipe it in. |
| `configure <name>: …` from `runner add` | `config.sh` rejected the registration, usually an expired token. Mint a fresh one and repeat step 5. |
| `could not reach GitHub runner releases`, `runner download failed` | Allow outbound HTTPS to `api.github.com` and `github.com`. |
| `runner:<name>` fails in `doctor`, or the dashboard shows the runner failing | After 5 failed starts in an hour the agent stops trying. Read `~/.agentsmith/runners/<name>/agentsmith-run.log`, then remove the runner (below) and add it again. |
| The machine is offline on the dashboard; `service` fails in `doctor` | System service: `sudo /usr/local/bin/agentsmith service status agent --user ci-web`. User service, as the runner account: `~/.local/bin/agentsmith service status agent`; on Linux the admin runs `sudo loginctl enable-linger ci-web`. |
| The job stays `Queued` | No online runner has every label in `runs-on`: compare step 6's labels with the workflow's. |
| The job ran, but the dashboard does not show it | Ask the admin to watch the repo (`agentsmith server watch add acme/web`) and set the poll token. |

**Logs.** macOS: `~/.agentsmith/logs/agent.log` in the runner account. Linux: `journalctl -u agentsmith-agent` (system service), or `journalctl --user -u agentsmith-agent` as the runner account (user service). Per runner: `~/.agentsmith/runners/<name>/agentsmith-run.log`.

**Undo.**

1. Mint a removal token on the admin side (`gh api -X POST repos/acme/web/actions/runners/remove-token --jq .token`) and pipe it to `/usr/local/bin/agentsmith runner remove <name> --token -` (path B: `~/.local/bin/agentsmith`) in the runner account, as in step 5.
2. Uninstall the service in the scope it was installed in: `sudo /usr/local/bin/agentsmith service uninstall agent --user ci-web`, or `~/.local/bin/agentsmith service uninstall agent` as the runner account.
3. The admin revokes the machine on the dashboard.

## 📊&nbsp;For the admin: set up the dashboard without prompts

Only if the user asked you to set up the dashboard too. Work on the dashboard host, as an account that no CI job runs as. With a non-default data directory, pass `--data-dir DIR` to every `agentsmith server …` command and run them as its owner ([step 3](#3-get-a-join-token-admin)). Release files in `dist/`, the service, TLS and the two GitHub tokens: [Full setup and reference](setup.md#full-setup).

**Initialize, keeping the admin password out of your output.** `--password-file` writes the generated password to a new `0600` file, which must not exist yet and must be outside the data directory. Give the user the path; never `cat` the file:

```sh
d=$(mktemp -d) &&
  agentsmith server init --tailscale --password-file "$d/admin-password" --json &&
  echo "tell the user: the admin password is in $d/admin-password; read it there, then delete $d"
```

Or the user writes a chosen password into a file created under `umask 077`. `--password-stdin` reads it:

```sh
agentsmith server init --tailscale --password-stdin --json < ~/agentsmith-admin-password &&
  rm -f ~/agentsmith-admin-password
```

`--json` prints `{"data_dir", "public_url", "listen", "password_file"}`. Without `--password-file` or `--password-stdin`, `server init` prints the generated password: ask the user to run that form themselves, outside your session. `server passwd` takes the same two flags.

Then follow steps 4 and 5 of [Full setup](setup.md#full-setup) (release files into `dist/`, the service), connect GitHub and watch the repo. The GitHub token comes from a `0600` file, deleted afterwards:

```sh
agentsmith server github set-token --token-file ~/poll-token.txt && rm -f ~/poll-token.txt
agentsmith server watch add acme/web
```

**Check the whole server.** `server doctor` changes no server files and exits 6 when a check fails. Run it as the data directory's owner:

```sh
agentsmith server doctor --json
```

| Message | Fix |
|---|---|
| `refusing to run server doctor as root on a data dir owned by uid N; run it as that account: sudo -u '#N' agentsmith server doctor --data-dir DIR` | Run the printed `sudo -u '#N'` command. |
| `server.data_dir`: `… is owned by another user` | Run doctor as the owner, with the `sudo -u` command in its `fix`. |
| `--tls-cert: cannot read the file; give the path of the PEM file` (or `--tls-key:`), exit 2 | Give a readable PEM file path. |
| `the public URL must not contain a user or password; give http(s)://host[:port]` | Remove the `user@` part from `--public-url`. |
| `the password file already exists; remove it or give a new path (it is never overwritten)` | Use a new path. |
| ``unexpected argument; run `agentsmith server init -h` …`` (exit 2), or `unexpected argument: the token goes on stdin or in --token-file, never in the arguments` | Remove the extra argument. |

Join tokens: see [step 3](#3-get-a-join-token-admin).
