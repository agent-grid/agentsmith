# Agent runbook: add a machine to an Agent Smith fleet

This runbook is for an AI agent (or a person) adding a CI machine to an Agent Smith fleet. The steps run in order: check the repo, set up a runner account, install `agentsmith`, join the fleet, add a runner, prove that a job runs on it, then switch a workflow over.

- The same steps as a skill: [`skills/agentsmith-setup/SKILL.md`](../skills/agentsmith-setup/SKILL.md).
- New to self-hosted runners? Read [Self-hosted runners in 5 minutes](self-hosted-runners-in-5-minutes.md) first.
- How the pieces fit: [How Agent Smith works](how-it-works.md).

**Versions.** This runbook needs Agent Smith with non-interactive setup (`--json`, `--token-file`, `--password-file`, `install.sh --non-interactive`, `agentsmith doctor`, exit codes 0–6), on main since [#97](https://github.com/agent-grid/agentsmith/pull/97). The dashboard serves the installer and the binary from its `dist/` directory, so new machines get whatever is there. If a flag is rejected as unknown, the dashboard serves an older release: ask the admin to copy current release files into `dist/` ([full setup, step 4](setup.md#full-setup)).

**Fresh shells.** Each code block sets every variable it uses, so it runs in a new shell. Replace the placeholder values (`dashboard.example.com`, `acme/web`, `ci`, `ci-web`, `build-1`) with the real ones in every block. Every block runs unchanged in `sh`, `bash` and `zsh`. Where two blocks do the same thing (HTTPS or plain HTTP, path A or path B), run only the one that fits.

**Routes.**

- **Full setup** (machine plus runner): steps 0 to 8 in order.
- **Enrollment only** (the machine joins the fleet with no runner yet, for example because there is no GitHub token yet): steps [0](#0-collect-the-inputs), [2](#2-set-up-the-runner-account), [4](#4-join-runner) and step 4's **Check**. The admin makes the join token with step 3's "without a runner" block. Skip step 5 and everything after it; add a runner later from step 5.

## Two places, two trust levels

A self-hosted runner runs whatever a workflow tells it to, as the runner's OS user. Anything that account can read, every CI job can read. So the work is split:

| | **Admin side** (trusted) | **Runner account** (runs CI jobs) |
|---|---|---|
| What it is | Your workstation, or an admin account on the CI machine that never runs jobs | A dedicated OS account on the CI machine, for example `ci-web` |
| Holds | `gh` signed in with admin rights on the repo, `sudo`, the dashboard login | Only Agent Smith's own machine credential and the runners |
| Never holds | | `gh` or PAT logins, SSH keys to other hosts, agent API keys, `sudo` rights, admin group membership |
| Runs | repo checks, registration tokens, root installs, canary dispatch and checks, workflow PRs | `join`, `runner add`, `status`, `doctor`, `runner list` |

Runner-account commands are marked **[runner]**. Run them in a shell of that account: log in as it, use `ssh -a ci-web@build-1` (no agent forwarding), or prefix them with `sudo -iu ci-web` from an admin account on the same machine. Admin-side commands are marked **[admin]**.

## Rules for the agent

1. **Secrets never go in arguments.** Join tokens, registration tokens and passwords go on stdin (`-`), in a file you create with `umask 077`, or in an environment variable read from such a file. Never type a token into a command line, never `echo` it, never print it back to the user. Delete secret files once they are used.
2. **Never sign `gh` in inside the runner account, and leave no agent credentials there.** Run GitHub admin steps on the admin side only. Prefer driving the runner account over `ssh -a` from the admin side. If you run inside it, stop at the [handoff](#handoff-agent-inside-the-runner-account) before anything registers or starts a runner.
3. **Private or internal repositories only.** For a public repo, stop and ask the user: GitHub recommends against self-hosted runners on public repos.
4. **One runner account per repo or trust level.** Runners in one account can read and change each other's files.
5. **Never add `--allow-http` on your own.** Plain `http://` is acceptable only over an encrypted overlay such as Tailscale or WireGuard. Ask the user to confirm the address is on one.
6. **Do not touch runners you did not create.** Agent Smith lists them as `observed`. Leave them alone.
7. **Change workflows by pull request.** Never push to the default branch.
8. **Stop and ask** for anything that needs a human: a missing token, MFA, a public repo, an account with sudo, or a choice between accounts.

## 0. Collect the inputs

| Input | Placeholder | From |
|---|---|---|
| Dashboard URL | `https://dashboard.example.com:7878` | The admin. No trailing path. |
| Join token | file `~/.agentsmith-join-token` holding `asj_…` | The admin, [step 3](#3-get-a-join-token-admin). Single use, valid for 1 hour. The file name is only a convention: any `0600` file the account owns works. This runbook uses `~/.agentsmith-join-token` in every block; if you pick another name, change it everywhere. |
| Repository | `acme/web` | The user. Must be private, checked in [step 1](#1-check-the-repository-admin). |
| Runner role label | `size-s` | The runner's one role, `ci` by default. Another size (`size-m`) only for a separate lane: lower case, 2–32 characters, never a machine or repo name, no release-lane word (release, sign, deploy, publish, ship, prod, upload, promote, notarize). |
| Runner account | `ci-web` | Set up in [step 2](#2-set-up-the-runner-account). |
| Machine name | `build-1` | Your choice, shown on the dashboard (`--name`). The host name (`hostname -s`) is a good default. |

Ask the admin to put tokens in files rather than paste them into chat. If a join token was pasted into chat anyway and the chat is kept or shared, ask for a new token and let the pasted one expire unused (1 hour).

## 1. Check the repository [admin]

```sh
REPO=acme/web
gh repo view "$REPO" --json visibility --jq .visibility    # must print PRIVATE or INTERNAL
```

- `PUBLIC`: stop and ask. Do not attach a self-hosted runner.
- `PRIVATE` or `INTERNAL`: open the repo's Settings → Actions → General. "Run workflows from fork pull requests" must be off, unless everyone with read access is trusted: forks of a private repo come from people with read access.
- Everyone who can push to the repo, or edit its workflows, can run code on the runner. That includes code a workflow checks out, such as a fork's branch. Attach the runner only if you trust all of them.

## 2. Set up the runner account

Pick **path A** if you have an admin account with sudo on the CI machine (recommended, and required on macOS for an always-on runner). Pick **path B** if you only have a shell in the runner account.

Path A needs the admin account to have **passwordless or interactive sudo**: either `sudo -n true` succeeds, or sudo asks for a password and you have a terminal to type it in. If you have neither (sudo wants a password and you have no terminal), show the user the `[admin]` lines that start with `sudo` and ask them to run those.

In path A every command runs from the admin account. Commands that run *as the runner account* go through `sudo -iu ci-web`; each block marks its lines `[admin]` or `[runner]`.

### Path A: admin account on the CI machine

**Create the account [admin].** On Linux:

```sh
RUNNER_USER=ci-web
sudo useradd --create-home --shell /bin/bash "$RUNNER_USER"    # no sudo group, no password
```

On macOS, ask the user to create a Standard (not Administrator) user in System Settings → Users & Groups.

**Check it [admin].** The account must have no sudo rights at all and no admin group:

```sh
RUNNER_USER=ci-web
sudo -l -U "$RUNNER_USER"      # must say the user is not allowed to run sudo
id -Gn "$RUNNER_USER"          # must not list sudo, wheel, admin or another admin group
sudo -iu "$RUNNER_USER" sh -c 'command -v gh >/dev/null && gh auth status 2>&1 | head -n 3; ls -A ~/.ssh 2>/dev/null'    # runs as ci-web
```

A good result on Linux. `sudo -l -U` prints only this one line, `id -Gn` lists no admin group (on macOS it lists `staff` and other non-admin groups), and the last command prints nothing, or only public files such as `known_hosts`:

```text
User ci-web is not allowed to run sudo on build-1.
ci-web
```

Stop and ask if `sudo -l -U` lists any rule, an admin group shows up, the account is signed in to `gh`, or it holds private SSH keys. If the account already existed before this setup, ask the admin to confirm it has no other administrative rights (for example through a management tool or a group you do not recognise) before you attach a runner.

**Install the binary, root-owned [admin].** Fetch the installer into a new private directory. Run one of these two blocks.

HTTPS dashboard:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
umask 077
d=$(mktemp -d) &&
  test "$(curl -fsS --proto '=https' -L --max-redirs 0 -w '%{http_code}' -o "$d/install.sh" "$DASHBOARD_URL/install.sh")" = 200 &&
  echo "installer: $d/install.sh"
```

Plain `http://` dashboard, only on a confirmed encrypted overlay (rule 5). `--noproxy '*'` stops curl from sending the request through an HTTP proxy from the environment, and `-L --max-redirs 0` with the `200` check refuses any redirect, so the file comes only from the overlay address. The dashboard serves these files itself without redirecting; if a reverse proxy sits in front of it, that proxy must serve them on the same overlay address without a redirect:

```sh
DASHBOARD_URL=http://dashboard.example.com:7878
umask 077
d=$(mktemp -d) &&
  test "$(curl -fsS --noproxy '*' -L --max-redirs 0 -w '%{http_code}' -o "$d/install.sh" "$DASHBOARD_URL/install.sh")" = 200 &&
  echo "installer: $d/install.sh"
```

Read the installer (it is short). Then set `d` to the directory printed above and install. This removes only that directory:

```sh
d=/tmp/tmp.AbC123            # the directory printed above
sudo sh "$d/install.sh" --non-interactive && rm -rf "$d"
ls -l /usr/local/bin/agentsmith       # owned by root, not writable by others
```

Run as root without `--join`, the installer only verifies the SHA-256 and installs the binary. It joins nothing. `--non-interactive` makes it never prompt.

Run as root **with** `--join` (for example the dashboard's short command `curl -fsS --connect-timeout 10 … /join/<code> | sh` pasted into a root shell), the installer does not leave a root agent, which could only observe runners. It creates the system account `agentsmith` if it is missing (no login shell, no password, no sudo, no admin group, home `/var/lib/agentsmith-agent`), enrolls as that account with the token on stdin, installs the system service with `--user agentsmith`, and ends with `Installed: agent runs as 'agentsmith' (no sudo); runners will run as this account.` Pass `--user NAME` to use an existing account instead; one in the `sudo`, `wheel`, `admin`, `root`, `docker`, `lxd`, `incus`, `libvirt` or `disk` group, with sudo or doas rights, with SSH login keys, or that runs an Agent Smith dashboard is refused in one line. An `agentsmith` account the installer did not create itself is never taken over: choose an account with `--user`. Runner jobs can write files in the account's home, including `~/.ssh/authorized_keys`, so add `DenyUsers agentsmith` to `/etc/ssh/sshd_config` on machines that run sshd. Every download carries `--connect-timeout 10`; a machine that cannot reach the dashboard stops with `Can't reach the dashboard at <url>. Is this machine on the same network (Tailscale)?`.

### Move a root agent to the `agentsmith` account

A machine enrolled as root by an earlier installer runs an observe-only agent: it never starts managed runners. Move it without losing its state:

1. On the dashboard, drain it (Manage → Drain) and wait for **Drained**: no runner jobs are running.
2. On the machine, stop the root agent. Its state stays where it is:
   ```sh
   sudo agentsmith service uninstall agent
   ```
3. Set the state aside. It is kept, not deleted:
   ```sh
   sudo mv ~root/.agentsmith ~root/.agentsmith.root-agent
   ```
4. Paste a new Add machine command as root. The installer creates the `agentsmith` account, enrolls the agent as it and installs its system service.
5. When the new machine reads **Online · First heartbeat received**, disconnect the old one on the dashboard (Manage → Disconnect).

Runners the root agent only observes keep running throughout and are never touched: they are other accounts' processes (see #122).

Keep `~root/.agentsmith.root-agent` until the new agent has run for a while; it is the old identity's enrollment and logs.

### Path B: only the runner account

Path B is for a shell in the runner account itself. Two ways to get one:

- **Better: drive it from the admin side** over `ssh -a ci-web@build-1`. `-a` turns off SSH agent forwarding. The agent's own process and credentials stay on the admin side, and there is nothing to hand off.
- **The agent runs inside the runner account.** It may do the checks and install the binary below, then it **must hand off** before step 4: see [Handoff](#handoff-agent-inside-the-runner-account).

**Check it.** Ask the admin to run `sudo -l -U ci-web` and confirm the account has no sudo rules and no other administrative rights. You cannot check that fully from inside the account. Then run these supplementary checks in it:

```sh
sudo -n true 2>/dev/null && echo "STOP: passwordless sudo" || echo "ok: no passwordless sudo"
id -Gn                     # must not list sudo, wheel or admin
gh auth status 2>&1 | head -n 3    # must not be logged in
```

**Install the binary** to `~/.local/bin`. `AGENTSMITH_INSTALL_DIR` keeps the installer from trying `sudo`. Run one of these two blocks; each block's exit status is the installer's.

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

In path B the agent runs as a user service. On Linux it stops at logout until the admin runs `sudo loginctl enable-linger ci-web` once. On macOS it runs only while `ci-web` is logged in; use path A for an always-on Mac.

### Handoff: agent inside the runner account

Stop here if the agent runs inside the runner account. Step 4 registers runners and starts the service, and a job can arrive as soon as a runner's listener connects. The agent's process and environment still hold its credentials, so it must not be running when that happens.

1. **The agent** removes the credential files and keychain items it brought into this account, writes the remaining commands for the user (steps 3–6 of path B, with the real values filled in), and ends its session so its process exits.
2. **The admin** finishes from a clean shell of the runner account: a fresh login, or `ssh -a ci-web@build-1` (no agent forwarding), with no agent running in it.
3. Afterwards, an agent may continue from the admin side only: the canary (step 7) and `runs-on` (step 8).

**Binary paths.** Runner-account blocks from here on set `AS` to the binary: `/usr/local/bin/agentsmith` in path A, `$HOME/.local/bin/agentsmith` in path B. Keep the line for your path and delete the other.

## 3. Get a join token [admin]

Decide now whether the join should also create the runner:

- **Join token with a runner (preferred).** The dashboard mints the GitHub registration token itself, so no GitHub credential comes near the CI machine. The repo must be on the dashboard's watch list, and the dashboard needs a provision token. Then [step 5](#5-add-a-runner) is not needed. (In the UI: Machines → Add machine → Options, tick "Also create a runner" with repo `acme/web`, and choose the role label `size-s`.)
- **Join token without a runner.** For a machine that gets its runner later, from a registration token you mint on the admin side ([step 5](#5-add-a-runner)).

For the targeted canary in [step 7](#7-prove-that-a-job-runs-on-it-admin), use a dedicated ordinary runner. Have the fleet owner assign a unique neutral `canary-*` role such as `canary-build-1`. Use that role in the runner creation examples in this step or step 5.

On the dashboard host, as the account that owns the dashboard's data directory, create the token straight into a new `0600` file and check it was saved. The `server` commands find the data directory at `~/.agentsmith/server` (`/var/lib/agentsmith` as root, `$AGENTSMITH_HOME/server` when that is set); if the dashboard uses another directory, add `--data-dir DIR` to every `agentsmith server …` command, here and in [For the admin](#for-the-admin-set-up-the-dashboard-without-prompts). The token never appears in the output. Run **one** of these blocks, once: each run makes a new token. The block's exit status says whether it worked.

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

`token create` writes the token on line 1 and the install command on line 2 to stdout, which the block sends to the file. Only the expiry note reaches the terminal. `--json` prints `{"id", "token", "expires_at", "command", "windows"}`, with `"short_command"` for `--short`. When `"windows"` is `"ok"` it also has `"powershell_command"` and, for `--short`, `"powershell_short_command"`: the lines for an elevated PowerShell on a Windows machine. Without `--json` only the macOS/Linux commands are printed. The object also holds the token, so capture it to a file the same way.

For a person pasting on the machine instead, `agentsmith server token create --short` prints a short join code (`asc_…`, single use, 15 minutes) on line 1, the short command `curl -fsS [--noproxy '*'] <server-url>/join/<code> | sh` on line 2 and the full command on line 3. `agentsmith join` takes an `asc_` code like any join token.

Copy the file to the account that runs `join` (the admin account in path A, the runner account in path B) over a channel you trust, such as `scp` over the overlay network. Never send it through chat. Keep the name `~/.agentsmith-join-token` there too, so the step 4 blocks find it; the name is only this runbook's convention.

## 4. Join [runner]

**First, the account must not be enrolled yet.** `join` overwrites any `agent.json` it finds, so a join over an old enrollment would replace it. Proceed only on positive evidence that no config exists: **no `agent.json`** in the account's agent home **and** `status` exits 3. Exit 3 alone is not enough: it also covers an `agent.json` that is readable but incomplete or has an invalid server URL. Any other state (the file exists, a custom `AGENTSMITH_HOME`, or exit 0, 1 or 4) goes to the admin. Path A, from the admin account. The service installed in this path uses `~ci-web/.agentsmith`, so the block also stops if `ci-web`'s login sets `AGENTSMITH_HOME`:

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

If it prints `STOP`, stop and ask the admin. The account most likely is already in a fleet, and joining again would replace its enrollment.

**Re-enrolling on purpose.** `join` overwrites the local `agent.json`, so never let it run over an old enrollment. To move an enrolled account to a new enrollment: do the [Undo](#troubleshooting) steps first (remove its managed runners, uninstall the service, and the admin revokes the machine on the dashboard). Then, in a shell of the runner account (path A: `sudo -iu ci-web` from the admin account), move the old config aside. The block uses the same agent home as the check, so a custom `AGENTSMITH_HOME` is honoured:

```sh
AGENT_HOME="${AGENTSMITH_HOME:-$HOME/.agentsmith}"    # the same agent home as the check
mv "$AGENT_HOME/agent.json" "$AGENT_HOME/agent.json.old"
```

Run the check above again; it must print `ok`. Once the new join works, delete the old file in the same account; it holds the revoked credential:

```sh
AGENT_HOME="${AGENTSMITH_HOME:-$HOME/.agentsmith}"
rm -f "$AGENT_HOME/agent.json.old"
```

**Then join.** The service is installed and the token deleted only on this attempt's evidence: `join` exited 0, or it printed `Enrollment saved.`. The second case is a join that saved the enrollment but could not create its runner, which exits non-zero. Install the service then too, because a managed runner starts only once the agent service runs, and recover the runner in step 5. Never join twice.

`--name` sets the machine's name on the dashboard. It is your free choice; the blocks default to the host name (`hostname -s`). Set `MACHINE_NAME=build-1` instead to pick your own.

**Path A**, from the admin account. `join` runs as the runner account **[runner]**, through `sudo -iu ci-web`; `service install` runs as root from the admin account **[admin]**. The token file belongs to the admin account, which `ci-web` cannot read, so the admin shell passes it to `join` on stdin (`-`). Run one of these two blocks.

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

**Path B**, in the runner account (after the handoff, if the agent was inside it). Every command runs as the runner account. `--token-file` reads a `0600` file this account owns. Use either the direct join, HTTPS:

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

or the installer, which joins and installs the service in one go; it installs the service even when the join's runner fails. `--non-interactive` makes it never prompt and use `sudo -n` only; `--join-token-file` reads the token from a `0600` file you own. HTTPS:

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

**Success.** A join that worked prints `Enrollment saved.` and exits 0; the block then installs the service and also exits 0. With a join token without a runner, that line is all `join` prints:

```text
Enrollment saved.
```

With a join token that creates a runner, the runner's download and registration lines follow, ending with `Managed runner added: <runner name>`. `Enrollment saved.` with a non-zero exit is the enrolled-but-no-runner case below. The installer route prints its own progress lines around `join`'s and ends with `done; this machine should appear on the dashboard within 15 seconds`.

The installer exits 0, 1 or 2, or with `join`'s own code (3, 4, 5) when enrolling failed. If the join enrolled but its runner failed, it says `enrolled and the agent service is installed, but the runner was not created` and exits 1.

If the output says `enrolled, but runner provisioning failed` (`runner_error` in `join --json`), the machine is enrolled and the service installed: add the runner in [step 5](#5-add-a-runner). If the join failed, the token file is kept; read the error in [Troubleshooting](#troubleshooting). A token that was refused as used or expired cannot be reused, so ask the admin for a new one.

**Check.** Path A, from the admin account. `status` and `doctor` run as the runner account **[runner]**; the service check runs in the admin account **[admin]**. Each block runs every check and exits with the first failure's code:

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

Plain `doctor` (without `--json`) prints one row per check. A healthy path A machine on Linux with one runner looks like this; every row says `ok`:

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

With no runner yet (enrollment only), on a host without existing runners, `runners.discovery` says `0 runner(s): 0 managed, 0 observed` and there is no `runner:` row. Runners that already run on the host still show up as `observed`, and `github.api` is still checked. On macOS the service row reads `launchd system service dev.agentsmith.agent is running` (path B: `user service`).

`doctor` is read-only apart from one ordinary heartbeat. It prints `{"ok", "checks": [{"name", "status", "message", "fix"}]}`. Each `status` is `ok`, `warn` or `fail`, and every `warn` and `fail` carries a one-line `fix`. It exits 0 when nothing fails and 6 when something does.

| Check | Looks at |
|---|---|
| `install.binary` | This binary's path and version. Warns when `agentsmith` is not on `PATH`, or `PATH` finds another copy |
| `install.home` | `~/.agentsmith` exists and is `0700` |
| `install.config` | `agent.json` is `0600`, valid and enrolled |
| `service` | The launchd or systemd service is installed and running |
| `server.health` | `GET /healthz` on the dashboard |
| `server.auth` | A heartbeat is accepted. `fail` says why: credential refused (revoked), heartbeat did not arrive, or another HTTP status |
| `runners.discovery` | `ps` works |
| `runner:<name>` | One per runner. Managed: `ok` with a connected listener, `warn` while `run.sh` runs but the listener is not connected yet, `fail` when offline or its directory is gone |
| `github.api` | One anonymous HTTPS request to `api.github.com`; no token is sent |

When the machine is not enrolled, the `server.*` checks are left out.

**Enrollment only (no runner): skip step 5.** On the enrollment-only route you are done: the machine is in the fleet without a runner, and step 5 adds one later. If the join token created the runner, go to step 6. Otherwise add the runner in step 5.

## 5. Add a runner

Skip this if the join token created the runner; `runner list` in [step 6](#6-check-the-runner) then shows it.

A **registration token** lets `config.sh` register runners with one repo. It lasts 1 hour, and within that hour one token can register several runners; `--count` relies on that. Mint it on the admin side and send only that token to the runner account.

**Path A**, `gh` in the admin account on the same machine. The token goes straight from `gh` to `runner add` on stdin:

```sh
REPO=acme/web
LABEL=size-s
RUNNER_USER=ci-web
# [admin] gh mints the registration token; [runner] runner add runs as ci-web through sudo -iu
gh api -X POST "repos/$REPO/actions/runners/registration-token" --jq .token \
  | sudo -iu "$RUNNER_USER" /usr/local/bin/agentsmith runner add --repo "$REPO" --labels "$LABEL" --token -
```

**From another machine** (for example your workstation, with SSH into the runner account):

```sh
REPO=acme/web
LABEL=size-s
gh api -X POST "repos/$REPO/actions/runners/registration-token" --jq .token \
  | ssh -a ci-web@build-1 "/usr/local/bin/agentsmith runner add --repo $REPO --labels $LABEL --token -"
# path B binary: replace /usr/local/bin/agentsmith with \$HOME/.local/bin/agentsmith
```

Without SSH, have the admin save the token into a new `0600` file owned by `ci-web` in its home (`--token-file` refuses a file that group or others can read), then in the runner account:

```sh
AS=/usr/local/bin/agentsmith            # path B: AS="$HOME/.local/bin/agentsmith"
"$AS" runner add --repo acme/web --labels size-s --token-file ~/.agentsmith-runner-token &&
  rm -f ~/.agentsmith-runner-token
```

- The runner is named for what it is, `<os>-<arch>-<n>` (for example `linux-x64-1`), and carries GitHub's default labels `self-hosted`, its OS and its architecture, plus its one role label `size-s` in this example. Any job in the repo whose `runs-on` asks for that platform and `size-s` can land on it. Jobs asking for less, such as `self-hosted` and the platform alone, can too: the role doesn't keep them off, so check the repo's `runs-on: self-hosted` jobs first, release and deploy jobs above all. `--no-default-labels` and machine- or repo-named labels are refused.
- `--labels` sets the one role (`ci` when omitted) plus any `as-<slug>` rule labels: lower case, 2–32 characters, no release-lane word.
- `--count N` (1–8) adds several runners, so several jobs run in parallel. Each wants a CPU core and a few GB of RAM.
- `runner add` downloads the latest `actions/runner` release, checks its SHA-256, registers it and records it in `~/.agentsmith/agent.json`. The agent starts it within 10 seconds.
- `--json` prints `{"runners": [{"name", "repo", "labels", "version"}]}`; runner output then goes to stderr.

**Linux runner dependencies [admin].** If `runner add` stops with a hint to run `./bin/installdependencies.sh`, do not run that script as root from the runner account's directory, because `ci-web` can rewrite it. Install the packages it needs with the OS package manager instead. On Debian or Ubuntu that is usually `sudo apt-get install -y libicu-dev libkrb5-3 zlib1g libssl3`. Then delete the directory `runner add` kept and repeat this step.

## 6. Check the runner

**[runner]**

```sh
AS=/usr/local/bin/agentsmith            # path B: AS="$HOME/.local/bin/agentsmith"
"$AS" runner list
"$AS" runner list --json     # items[].managed true, items[].state "online"
```

Expect one row per runner with `KIND managed` and `STATE online`, or `busy` while it runs a job. Right after `runner add`, `offline` is normal for up to 10 seconds.

**[admin]**, from GitHub's side:

```sh
REPO=acme/web
gh api --paginate "repos/$REPO/actions/runners" \
  --jq '.runners[] | {name, status, busy, labels: [.labels[].name]}'
```

Expect your runner, named like `linux-x64-1`, with `"status": "online"`, the default GitHub platform labels, and its configured role. For the canary, verify that the dedicated ordinary runner is the only match for its `canary-*` label among repository-visible runners, including organization runners.

### Windows: name a runner this agent only watches [admin]

On Windows the agent's state belongs to the agent account, and an elevated prompt cannot write it directly. From an elevated PowerShell (or as SYSTEM), with the `agentsmith-agent` service running, `runner observe` hands the entry to the agent service, which checks it and writes it as the agent account:

```powershell
# [admin] elevated PowerShell; the agent service writes the entry
& "$env:ProgramFiles\agentsmith\agentsmith.exe" runner observe C:\runners\build-1-release --name build-1-release --repo acme/web --id 1234
# [admin] an organization runner: --repo with the owner alone (needed for job attribution)
& "$env:ProgramFiles\agentsmith\agentsmith.exe" runner observe C:\runners\build-2 --name build-2 --repo acme
# [admin] read-only, answered by the agent service
& "$env:ProgramFiles\agentsmith\agentsmith.exe" runner list
```

The root must be a drive-letter path (no `\\server\share` or `\\?\` paths) outside the agent home. It does not have to exist, and the agent account does not have to be able to read it. The service stores the entry in `agent.json`, and the agent's runner discovery picks it up on its next tick. If the agent's runner scan fails, `runner list` shows the stored entries with the line `runner process discovery failed or is unavailable; runners listed from agent.json only`. The agent never starts, stops or changes the observed runner or its service. With the service stopped the command fails with `start the agentsmith-agent service, or run as the agent account`. A non-elevated account other than the agent account is refused.

## 7. Prove that a job runs on it [admin]

Agent Smith ships a canary workflow, [`.github/workflows/selfhosted-canary.yml`](../.github/workflows/selfhosted-canary.yml). It takes one required string input, `runner_label`, and targets literal `self-hosted` plus that exact label. It prints the OS, architecture, CPU count and memory, then `canary ok`. It uses no secrets and no token permissions. GitHub writes the runner name and machine name into its log, another reason to keep runners off public repos.

1. Add the file to the repo's default branch through a pull request. GitHub offers `workflow_dispatch` only for workflows on the default branch. Ask first if the user has not asked you to change the repo.
2. Use the unique label verified in step 6. Saved dispatches keep the same `runner_label` input. Supply the registered `canary-*` role, using only lowercase ASCII letters, digits, and hyphens when creating it. Labels containing privileged or quarantine terms are refused. Dispatch it, wait for that run and check its log.

```sh
REPO=acme/web
LABEL=canary-build-1
BRANCH=$(gh repo view "$REPO" --json defaultBranchRef --jq .defaultBranchRef.name) &&
if RUN_ID=$(gh api -X POST "repos/$REPO/actions/workflows/selfhosted-canary.yml/dispatches" \
     -f ref="$BRANCH" -f "inputs[runner_label]=$LABEL" -F return_run_details=true --jq '.workflow_run_id // empty'); then
  if [ -n "$RUN_ID" ]; then
    echo "run id: $RUN_ID"
    gh run watch "$RUN_ID" --repo "$REPO" --exit-status &&
      gh run view "$RUN_ID" --repo "$REPO" --log | grep 'canary ok'
  else
    echo "dispatched, but GitHub returned no run id: open the run you started in the Actions tab"; false
  fi
else
  echo "dispatch failed: read the error above, and check the Actions tab before dispatching again"; false
fi
```

- The dispatch API returns the new run's ID, and the block follows exactly that run.
- If GitHub returns no ID (an older API answers 204 with no body), the run still started. The canary has no input unique to this dispatch, so another run cannot be told apart reliably. Open the Actions tab, pick the run you started (Self-hosted canary, triggered by you just now, with your label), and run `gh run watch <id> --repo acme/web --exit-status` on it.
- If the dispatch failed, fix the error first. **Never dispatch again** without checking the Actions tab: a run may have started anyway.

`gh run watch --exit-status` exits 0 when the run succeeded. Without `gh`, use the Actions tab: Self-hosted canary → Run workflow, with the label, then open that run. If the repo is on the watch list, the job also appears on the dashboard's Jobs page about a minute later, with this machine under "Ran on".

## 8. Switch `runs-on` [admin]

Once the canary passes, move one real job over, by pull request:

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

- A job goes to a runner that has **every** label in its `runs-on`. Ask for the platform the job needs and the role (`[self-hosted, macOS, ARM64, size-s]` on a Mac), never for a machine's name, so it can use every compatible runner. Never leave the role out: the defaults alone also match a release runner of that platform.
- A separate lane uses another role, `[self-hosted, Linux, X64, size-m]`, on runners added with `--labels size-m`.
- Self-hosted machines lack the hosted images' preinstalled tools. Keep `actions/setup-*` steps, or install toolchains on the machine once.
- Watch the PR's checks. A job that stays queued means no online runner has all of its labels.

## Exit codes and errors

An error is one line on stderr, `agentsmith: error: …`, that ends with the next step. Exit codes:

| Code | Meaning | Usual next step |
|---:|---|---|
| 0 | Success (also `-h`). | |
| 1 | Any other failure. | Read the error line. |
| 2 | Usage: unknown command or flag, an unexpected argument, a missing or conflicting argument, or a secret missing, empty, readable by others or offered on a terminal. Nothing changed. | Fix the command; pipe the secret in or use a `0600` file. |
| 3 | Not configured: the machine is not enrolled (for `server` commands: no `server.json`). | Run `join` (or `server init`). |
| 4 | `join` or `status` could not reach the dashboard. | Check `/healthz` and the network. |
| 5 | The dashboard refused the join token (HTTP 401 or 403 on join). | Get a new join token. |
| 6 | `doctor` or `server doctor` found at least one `fail`. | Apply each failing check's `fix`. |

`install.sh` exits 0, 1 or 2; when its `agentsmith join` fails with 3–5, it exits with that code. Older releases (before #97) exit 1 for every failure and print `error: …`.

With `--json`, stdout holds exactly one JSON object and progress goes to stderr:

- `join`, `status` and `doctor` print their normal result once they have one, even if they then exit non-zero, because the result says what failed (`runner_error`, `server_reachable`, the failed checks).
- `runner add` prints its result when it created at least one runner.
- Any other failure prints `{"error": {"code", "message"}}`, with `code` one of `usage`, `not_configured`, `unreachable`, `auth_refused`, `check_failed` or `error`.

## Drain a machine before a reboot [admin]

On the dashboard host: `agentsmith server drain <machine> --until reboot --wait`. Exit 0 means safe to reboot; 3, 4 and 5 mean still draining, offline or idle (`agentsmith help` lists them). Runners the agent only watches never hold a drain back, but while one of them is running a job the command does not exit 0: it keeps waiting and times out with 5, because a reboot would interrupt that job. `agentsmith server undrain <machine>` returns it to service; on the CI machine, `agentsmith agent undrain` does the same without the server.

On the dashboard's own machine, "until reboot" never returns by itself: the server is down for the reboot too, so it never sees the silence it needs. Expect `server undrain` after the reboot, or choose `--until undrain`.

## Troubleshooting

Start with `/usr/local/bin/agentsmith doctor` as the runner account (path B: `~/.local/bin/agentsmith doctor`), then `status`. Match the message:

| Message or symptom | Cause | Fix |
|---|---|---|
| `--join needs a join token` (installer), `join token required` (exit 2) | No token on stdin, in a file or in `AGENTSMITH_JOIN_TOKEN`. | Pass `--token-file ~/.agentsmith-join-token` (installer: `--join-token-file`), or pipe it to `-`. |
| `token on stdin is empty`, `the secret file is empty` (exit 2) | The pipe or file was empty. | Check the token file; ask the admin for a new token. |
| `the secret file is accessible to group or others` (exit 2); installer: `the --join-token-file file is accessible to group or others` | The token file is not `0600`. | `chmod 600` the file and retry. |
| `--join-token-file must name a regular file you own` (installer, exit 2) | The token file belongs to another account. | Copy it into this account's home as a new file under `umask 077`. |
| `` `join URL -` reads the token from stdin, which is a terminal `` (exit 2) | `-` was given, but nothing was piped in. | Use `--token-file` instead. |
| `unexpected extra argument` (exit 2) | Something follows the flags, for example a token typed as an argument. | Remove it; never pass a token as an argument. |
| `the server refused the join token (invalid, expired or used up)` (exit 5) | The join token is wrong, expired (1 hour) or used. | Ask the admin for a new one. |
| `the server refused this join token (HTTP 403)` (exit 5) | The token's runner repo is no longer watched, or the token's lifetime is too long for a runner token. | Ask the admin to watch the repo, or for a join token without a runner, then use step 5. |
| `the server could not get a runner registration token from GitHub (HTTP 502)` | GitHub refused the dashboard's request for a registration token. The join token was not used. | Ask the admin to check the provision token (`Administration: write` on the repo), then run the same join again. |
| `cannot reach the server at …` (exit 4) | No network path. | `curl -fsS https://dashboard.example.com:7878/healthz` (add `--noproxy '*'` for `http://`); check the overlay. |
| `plain HTTP to a non-loopback server requires --allow-http` (exit 2) | The URL is `http://`. | Ask the user whether it is on an encrypted overlay. Only then add `--allow-http`. |
| `enrolled, but runner provisioning failed` (`runner_error` in `join --json`) | Enrolled, but the runner was not created. | Keep the enrollment; install the service (step 4), then add the runner in step 5. Do not join again. |
| `this machine is not enrolled (no agent.json in …)` (exit 3) | `join` has not succeeded for this account. | Run step 4 as the runner account. |
| `Health: unreachable` in `status`, exit 4 | The dashboard is down or unreachable. | Ask the admin. The agent keeps queuing samples and resends them. |
| `unsafe agent home: … is owned by uid N; agent state and every directory on its path must be owned by uid M or root (fix the owner or move AGENTSMITH_HOME)` | `~/.agentsmith`, or a directory above it, belongs to another account. The agent refuses state another account could change. | Fix the owner, or set `AGENTSMITH_HOME` to a directory this account owns. |
| `… is writable by group or others (mode …); agent state and every directory on its path must not be` | Group or others can write to the agent home or a directory above it. | Remove that write access (`chmod go-w`). |
| `… has an ACL entry that lets another account change it` | An ACL grants another account write access. | Remove it (`chmod -a` on macOS, `setfacl -x` on Linux). |
| `agent.json must be a regular file with permissions 0600` | `agent.json` was copied or edited with other permissions. | `chmod 600 ~/.agentsmith/agent.json`. |
| `managed runner … not started:` followed by one of the three ownership messages above, in the agent log | A runner directory fails the same ownership check. | Fix the owner or mode as above; the agent retries on its next tick. |
| `agent runs as root: managed runners are observed only and never started` in the agent log | The agent service runs as root. | Reinstall it for the runner account: `sudo /usr/local/bin/agentsmith service install agent --user ci-web`. |
| `server.auth` fails in `doctor` | Read its message. | `refused this machine's credential`: the admin revoked the machine, so get a new join token and join again. `did not reach the server` or another HTTP status: fix the network or the server; do not re-enroll. |
| `runner add must run as the runner's non-root user, not root` | Run as root or with sudo. | Run it as the runner account (`sudo -iu ci-web …` from an admin account). |
| `a GitHub runner registration token is required` (exit 2) | No registration token was given. | Mint one on the admin side (step 5) and pipe it in. |
| `configure <name>: …` from `runner add` | `config.sh` rejected the registration, usually because the token expired (1 hour). | Mint a fresh token and repeat step 5. |
| `could not reach GitHub runner releases`, `runner download failed` | No HTTPS access to `api.github.com` or `github.com`. | Allow outbound HTTPS to GitHub; runners need it to take jobs anyway. |
| `run sudo ./bin/installdependencies.sh` (Linux) | The runner's system libraries are missing. | Install them with the OS package manager on the admin side (step 5), not with that script. |
| `runner:<name>` fails in `doctor`, or the dashboard shows the runner failing | The runner is offline; after 5 failed starts in an hour the agent stops trying. | Read `~/.agentsmith/runners/<name>/agentsmith-run.log`. Then remove the runner (below) and add it again. |
| The machine is offline on the dashboard; `service` fails in `doctor` | The agent service is not running. | System service: `sudo /usr/local/bin/agentsmith service status agent --user ci-web`. User service, as the runner account: `~/.local/bin/agentsmith service status agent`; on Linux the admin runs `sudo loginctl enable-linger ci-web`. |
| The job stays `Queued` | No online runner has every label in `runs-on`. | Compare step 6's labels with the workflow's `runs-on`. |
| The job ran, but the dashboard does not show it | The repo is not watched, or GitHub is not connected. | Ask the admin: `agentsmith server watch add acme/web`, and set the poll token. |

**Logs.** On macOS the agent writes `~/.agentsmith/logs/agent.log` in the runner account. On Linux it logs to the journal: `journalctl -u agentsmith-agent` for a system service, or `journalctl --user -u agentsmith-agent` as the runner account for a user service. A runner's own output is in `~/.agentsmith/runners/<name>/agentsmith-run.log`.

**Undo.** Mint a removal token on the admin side (`gh api -X POST repos/acme/web/actions/runners/remove-token --jq .token`) and pipe it to `/usr/local/bin/agentsmith runner remove <name> --token -` (path B: `~/.local/bin/agentsmith`) in the runner account, the same way as in step 5. Then uninstall the service in the scope it was installed in: `sudo /usr/local/bin/agentsmith service uninstall agent --user ci-web`, or `~/.local/bin/agentsmith service uninstall agent` as the runner account. The admin revokes the machine on the dashboard.

## For the admin: set up the dashboard without prompts

Only if the user asked you to set up the dashboard too. Work on the dashboard host, as an account that no CI job runs as. For a data directory other than the default (`~/.agentsmith/server`, or `/var/lib/agentsmith` as root), pass `--data-dir DIR` to every `agentsmith server …` command below, and run them as the account that owns that directory. The full setup (release files in `dist/`, the service, TLS, two GitHub tokens) is in [Full setup and reference](setup.md#full-setup).

**Initialize, keeping the admin password out of your output.** `--password-file` writes the generated password to a new `0600` file and never prints it. The file must not exist yet and must be outside the data directory. Give the user the path; never `cat` the file:

```sh
d=$(mktemp -d) &&
  agentsmith server init --tailscale --password-file "$d/admin-password" --json &&
  echo "tell the user: the admin password is in $d/admin-password; read it there, then delete $d"
```

Or, if the user chose the password, they write it into a file created under `umask 077`. `--password-stdin` reads it and never prints it; delete the file afterwards:

```sh
agentsmith server init --tailscale --password-stdin --json < ~/agentsmith-admin-password &&
  rm -f ~/agentsmith-admin-password
```

`--json` prints `{"data_dir", "public_url", "listen", "password_file"}`. Without `--password-file` or `--password-stdin`, `server init` prints the generated password: ask the user to run that form themselves, outside your session. `server passwd` takes the same two flags.

Then follow steps 4 and 5 of [Full setup](setup.md#full-setup) (release files into `dist/`, the service). Then connect GitHub and watch the repo. The GitHub token comes from a `0600` file, deleted afterwards:

```sh
agentsmith server github set-token --token-file ~/poll-token.txt && rm -f ~/poll-token.txt
agentsmith server watch add acme/web
```

**Check the whole server.** `server doctor` changes no server files: it inspects a copy of the database in a temporary directory. It covers the data dir, config, transport, health, GitHub token, watch list and `dist/` files, and exits 6 when a check fails. Run it as the account that owns the data directory:

```sh
agentsmith server doctor --json
```

| Message | Fix |
|---|---|
| `refusing to run server doctor as root on a data dir owned by uid N; run it as that account: sudo -u '#N' agentsmith server doctor --data-dir DIR` | Run the printed `sudo -u '#N'` command, as that account. |
| `server.data_dir`: `… is owned by another user` | Run doctor as the owner, with the `sudo -u` command in its `fix`. |
| `--tls-cert: cannot read the file; give the path of the PEM file` (or `--tls-key:`), exit 2 | Give a readable PEM file path. |
| `the public URL must not contain a user or password; give http(s)://host[:port]` | Remove the `user@` part from `--public-url`. |
| `the password file already exists; remove it or give a new path (it is never overwritten)` | Use a new path, as in the block above. |
| ``unexpected argument; run `agentsmith server init -h` …`` (exit 2), or `unexpected argument: the token goes on stdin or in --token-file, never in the arguments` | Remove the extra argument. Passwords and tokens never go in arguments. |

Join tokens: see [step 3](#3-get-a-join-token-admin).
