---
name: agentsmith-setup
description: Install Agent Smith on a macOS or Linux machine, join it to a fleet dashboard, add a GitHub Actions self-hosted runner for a private repository in a dedicated OS account, prove a job runs on it, switch a workflow's runs-on, and troubleshoot. Use when asked to "add this machine to my fleet", "install agentsmith", "set up a self-hosted runner with Agent Smith", or to debug an Agent Smith machine or runner.
---

# Agent Smith setup

Adds a CI machine to an Agent Smith fleet and gives it a GitHub Actions runner. The full runbook, with every error message, is [docs/agents.md](https://github.com/agent-grid/agentsmith/blob/main/docs/agents.md). Background: [Self-hosted runners in 5 minutes](https://github.com/agent-grid/agentsmith/blob/main/docs/self-hosted-runners-in-5-minutes.md).

This needs Agent Smith with non-interactive setup (`--json`, `--token-file`, `install.sh --non-interactive`, `doctor`), on main since [#97](https://github.com/agent-grid/agentsmith/pull/97). The dashboard serves the installer and binary from its `dist/`; if a flag is rejected as unknown, ask the admin to update those files. Every block sets its own variables and calls the binary by absolute path, so each runs in a fresh shell. Replace the placeholders (`dashboard.example.com`, `acme/web`, `as-build-1`, `ci-web`, `build-1`) in each block. Where a block has two `curl` lines or two `AS=` lines, keep one.

## Two places

- **Admin side** (trusted): the user's workstation, or an admin account on the CI machine that runs no jobs. It holds `gh` with repo admin rights and `sudo`. It runs the repo checks, the tokens, root installs, the canary and the workflow PRs. Without a terminal for sudo passwords, ask the user to run the `sudo` lines.
- **Runner account** (runs every CI job): a dedicated OS account such as `ci-web`, one per repo or trust level. It holds no `gh` or PAT login, no SSH keys to other hosts, no agent credentials, no sudo rules and no admin group. It runs `join`, `runner add`, `status` and `doctor`. From an admin account on the same machine, reach it with `sudo -iu ci-web`; from elsewhere, with `ssh -a ci-web@build-1` (no agent forwarding).

## Hard rules

- **Secrets never go in arguments or output.** Tokens and passwords go on stdin (`-`), in a file created under `umask 077`, or in an environment variable read from such a file. Never echo or print them, never repeat them to the user, and delete the files after use.
- **Never sign `gh` in inside the runner account.** Leave no agent credentials there either. Drive it over `ssh -a` from the admin side; if you run inside it, hand off before step 4 (see Handoff).
- **Private or internal repos only:** `gh repo view acme/web --json visibility --jq .visibility` must print `PRIVATE` or `INTERNAL`. For `PUBLIC`, stop and ask. Fork-PR workflows must be off unless everyone with read access is trusted.
- **The runner account has no sudo rights:** the admin runs `sudo -l -U ci-web`, which must list no rules, and checks `id -Gn ci-web` shows no admin group. If the account already existed, the admin must confirm it has no other administrative rights.
- **Never add `--allow-http` on your own.** Ask the user to confirm the `http://` address is on Tailscale, WireGuard or another encrypted overlay.
- **Never touch runners Agent Smith did not create** (`KIND observed`).
- **Change workflows by pull request.**
- **Stop and ask** for missing tokens, MFA, a public repo, or a choice of account.

## 1. Repo check [admin]

```sh
gh repo view acme/web --json visibility --jq .visibility    # PRIVATE or INTERNAL, else stop
```

## 2. Runner account and binary

**Path A** (admin account with sudo on the CI machine; needed for an always-on Mac). Linux: `sudo useradd --create-home --shell /bin/bash ci-web`. macOS: ask the user to create a Standard user. Then check the account:

```sh
sudo -l -U ci-web      # must say ci-web is not allowed to run sudo
id -Gn ci-web          # no sudo, wheel, admin or other admin group
```

Fetch the installer into a new private directory:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
umask 077
d=$(mktemp -d) &&
  curl --proto '=https' --proto-redir '=https' -fsSL "$DASHBOARD_URL/install.sh" -o "$d/install.sh" &&
  echo "installer: $d/install.sh"
# confirmed encrypted-overlay http:// only, instead of the curl line above:
#   curl --noproxy '*' -fsSL "$DASHBOARD_URL/install.sh" -o "$d/install.sh" &&
```

Read it. Then install a root-owned binary, removing only that directory:

```sh
d=/tmp/tmp.AbC123            # the directory printed above
sudo sh "$d/install.sh" && rm -rf "$d"     # installs /usr/local/bin/agentsmith; joins nothing
```

**Path B** (only the runner account, which has no sudo). The admin confirms `sudo -l -U ci-web` lists no rules. Then, in the runner account:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
umask 077
d=$(mktemp -d) &&
  curl --proto '=https' --proto-redir '=https' -fsSL "$DASHBOARD_URL/install.sh" -o "$d/install.sh" &&
  AGENTSMITH_INSTALL_DIR="$HOME/.local/bin" sh "$d/install.sh"
rc=$?; rm -rf "$d"; (exit "$rc")
# confirmed encrypted-overlay http:// only, instead of the curl line above (keep the &&):
#   curl --noproxy '*' -fsSL "$DASHBOARD_URL/install.sh" -o "$d/install.sh" &&
```

**Handoff (agent inside the runner account).** Stop after installing the binary. Step 4 registers runners and starts the service, and a job can arrive as soon as a listener connects, while your process and environment still hold your credentials. Remove the credential files and keychain items you brought, write the remaining commands for the user (steps 3–5, values filled in), and end your session. The admin finishes from a clean runner shell: a fresh login, or `ssh -a ci-web@build-1`, with no agent running. Afterwards, continue only from the admin side (steps 6–7). If you drive the account over `ssh -a` from the admin side instead, there is nothing to hand off.

The binary is `/usr/local/bin/agentsmith` in path A and `$HOME/.local/bin/agentsmith` in path B.

## 3. Join token [admin]

Prefer a join token that creates the runner, so no GitHub credential reaches the CI machine. The repo must be watched and the dashboard needs a provision token. (In the UI: Settings → Add machine → create a runner, label `as-build-1`, no default labels.) On the dashboard host, create it straight into a `0600` file. Run one block, once: each run makes a token. The exit status says whether it worked.

With a runner:

```sh
umask 077
out=$(mktemp) &&
  agentsmith server token create --runner-repo acme/web --runner-labels as-build-1 --no-default-labels > "$out" &&
  rm -f ~/.agentsmith-join-token && head -n 1 "$out" > ~/.agentsmith-join-token &&
  test -s ~/.agentsmith-join-token && echo "join token saved"
rc=$?; rm -f "$out"; (exit "$rc")
```

Without a runner (step 5 adds it later):

```sh
umask 077
out=$(mktemp) &&
  agentsmith server token create > "$out" &&
  rm -f ~/.agentsmith-join-token && head -n 1 "$out" > ~/.agentsmith-join-token &&
  test -s ~/.agentsmith-join-token && echo "join token saved"
rc=$?; rm -f "$out"; (exit "$rc")
```

Copy the file to the account that runs `join` (`scp` over the overlay), never through chat. It is single-use and valid for 1 hour.

## 4. Join [runner]

First, the account must not be enrolled. If this prints `STOP`, stop and ask the admin (re-enrolling needs the old machine revoked first):

```sh
sudo -iu ci-web /usr/local/bin/agentsmith status 2>&1 | grep -q '^Machine: ' && echo "STOP: already enrolled" || echo "ok: not enrolled"
# path B, in the runner account instead:
#   "$HOME/.local/bin/agentsmith" status 2>&1 | grep -q '^Machine: ' && echo "STOP: already enrolled" || echo "ok: not enrolled"
```

Then join. Install the service and delete the token only on this attempt's evidence: `join` exited 0, or printed `Enrollment saved.`. The second case is a saved enrollment whose runner failed; install the service then too, and recover the runner in step 5. Never join twice.

Path A, from the admin account:

```sh
log=$(mktemp)
sudo -iu ci-web /usr/local/bin/agentsmith join https://dashboard.example.com:7878 - --name build-1 < ~/.agentsmith-join-token > "$log" 2>&1
rc=$?
cat "$log"
if [ "$rc" -eq 0 ] || grep -q '^Enrollment saved\.' "$log"; then
  sudo /usr/local/bin/agentsmith service install agent --user ci-web && rm -f ~/.agentsmith-join-token
else
  echo "join failed (exit $rc); the token file is kept"; (exit "$rc")
fi
rc=$?; rm -f "$log"; (exit "$rc")
```

Path B, in a clean runner-account shell:

```sh
AS="$HOME/.local/bin/agentsmith"
log=$(mktemp)
"$AS" join https://dashboard.example.com:7878 --token-file ~/.agentsmith-join-token --name build-1 > "$log" 2>&1
rc=$?
cat "$log"
if [ "$rc" -eq 0 ] || grep -q '^Enrollment saved\.' "$log"; then
  "$AS" service install agent && rm -f ~/.agentsmith-join-token
else
  echo "join failed (exit $rc); the token file is kept"; (exit "$rc")
fi
rc=$?; rm -f "$log"; (exit "$rc")
```

On a confirmed overlay `http://` URL, add `--allow-http` after `-`. If the join failed, read its error (Troubleshooting); a used or expired token needs a new one from the admin.

Check, in the runner account:

```sh
AS=/usr/local/bin/agentsmith            # path B: AS="$HOME/.local/bin/agentsmith"
"$AS" status                 # Health: reachable
"$AS" doctor --json          # "ok": true, exit 0; apply the "fix" of every warn/fail
```

A Linux user service (path B) also needs the admin to run `sudo loginctl enable-linger ci-web`.

## 5. Add a runner (only if the join token created none)

Mint the registration token on the admin side and pipe it into the runner account. One token lasts 1 hour and can register several runners.

```sh
gh api -X POST repos/acme/web/actions/runners/registration-token --jq .token \
  | sudo -iu ci-web /usr/local/bin/agentsmith runner add --repo acme/web --labels as-build-1 --no-default-labels --token -
```

From another machine, pipe it into `ssh -a ci-web@build-1 '/usr/local/bin/agentsmith runner add --repo acme/web --labels as-build-1 --no-default-labels --token -'` instead. In path B, use `$HOME/.local/bin/agentsmith` as the binary.

Check, in the runner account:

```sh
AS=/usr/local/bin/agentsmith            # path B: AS="$HOME/.local/bin/agentsmith"
"$AS" runner list            # KIND managed, STATE online within ~10 s
```

The runner has **only** the label `as-build-1`: with `--no-default-labels` it gets no `self-hosted`, OS or architecture label.

If Linux says to run `installdependencies.sh`, install the libraries with the OS package manager on the admin side. Do not run that script as root from the runner account's directory.

## 6. Verify a job ran [admin]

Add `.github/workflows/selfhosted-canary.yml` from the Agent Smith repo to the default branch of `acme/web` by PR (ask first). Then dispatch it and follow exactly that run:

```sh
REPO=acme/web
BRANCH=$(gh repo view "$REPO" --json defaultBranchRef --jq .defaultBranchRef.name) &&
if RUN_ID=$(gh api -X POST "repos/$REPO/actions/workflows/selfhosted-canary.yml/dispatches" \
     -f ref="$BRANCH" -f "inputs[runner_label]=as-build-1" -F return_run_details=true --jq '.workflow_run_id // empty'); then
  if [ -n "$RUN_ID" ]; then
    gh run watch "$RUN_ID" --repo "$REPO" --exit-status &&
      gh run view "$RUN_ID" --repo "$REPO" --log | grep 'canary ok'
  else
    echo "dispatched, but no run id returned: open the run you started in the Actions tab"; false
  fi
else
  echo "dispatch failed: read the error, and check the Actions tab before dispatching again"; false
fi
```

Never dispatch twice. If no ID came back, pick the run you started in the Actions tab and `gh run watch <id> --repo acme/web --exit-status` it. You are done when `gh run watch` exits 0 and the log shows `canary ok`.

## 7. Switch runs-on [admin]

By PR, one job first. Before:

```yaml
runs-on: ubuntu-latest
```

After, for the runner added with `--no-default-labels`:

```yaml
runs-on: [as-build-1]
```

A job needs a runner with every label it lists, so `[self-hosted, as-build-1]` never matches this runner. Only runners added without `--no-default-labels` carry `self-hosted`, the OS and the architecture. Keep `actions/setup-*` steps: self-hosted machines lack the hosted images' tools.

## Troubleshooting

Errors are one line on stderr, `agentsmith: error: …`, ending with the next step. Exit codes: 0 ok, 1 failure, 2 usage (a bad flag or extra argument, or a secret missing, empty, readable by others or on a terminal), 3 not enrolled, 4 dashboard unreachable, 5 join token refused, 6 doctor found a `fail`; `install.sh` passes `join`'s 3–5 through. Under `--json`, `join`, `status` and `doctor` print their result even on failure, and `runner add` does once it created a runner; otherwise stdout carries `{"error": {"code", "message"}}`.

| Message | Fix |
|---|---|
| `join token required`, `--join needs a join token`, `the secret file is empty`, `token on stdin is empty` (exit 2) | Pass `--token-file ~/.agentsmith-join-token` (installer: `--join-token-file`); check the file is not empty. |
| `the secret file is accessible to group or others` (exit 2) | `chmod 600` the token file. |
| `--join-token-file must name a regular file you own` (installer) | Copy the token into this account as a new `0600` file. |
| `unexpected extra argument` (exit 2) | Remove it; a token never goes in the arguments. |
| `the server refused the join token (invalid, expired or used up)` (exit 5) | Ask the admin for a new token. |
| `the server refused this join token (HTTP 403)` (exit 5) | The runner repo is not watched: ask the admin, or join without a runner and do step 5. |
| `could not get a runner registration token from GitHub (HTTP 502)` | The admin checks the provision token, then retry. The join token is still valid. |
| `cannot reach the server at …` (exit 4) | Check `/healthz` and the overlay network. |
| `plain HTTP to a non-loopback server requires --allow-http` | Ask the user to confirm an encrypted overlay before adding `--allow-http`. |
| `enrolled, but runner provisioning failed` | Enrolled: step 4's block installs the service on `Enrollment saved.`; then do step 5. Do not join again. |
| `this machine is not enrolled (no agent.json in …)` (exit 3) | Join as the runner account. |
| `unsafe agent home: … is owned by uid N; agent state and every directory on its path must be owned by uid M or root` | The agent home or a parent belongs to another account: fix the owner, or set `AGENTSMITH_HOME` to a directory this account owns. |
| `… is writable by group or others (mode …)`, or `… has an ACL entry that lets another account change it` | Remove that write access (`chmod go-w`, or `chmod -a` / `setfacl -x`). |
| `agent runs as root: managed runners are observed only and never started` (agent log) | Reinstall the service for the runner account: `sudo /usr/local/bin/agentsmith service install agent --user ci-web`. |
| `server.auth` fails in `doctor` | `refused this machine's credential`: revoked, so get a new join token. Otherwise fix the network or the server; do not re-enroll. |
| `runner add must run as the runner's non-root user, not root` | Run it through `sudo -iu ci-web`, not as root. |
| `a GitHub runner registration token is required` (exit 2) | Mint one on the admin side and pipe it in. |
| `configure <name>: …` | The registration token probably expired (1 hour): mint a fresh one. |
| `run sudo ./bin/installdependencies.sh` | Install the libraries with the OS package manager on the admin side. |
| `runner:<name>` fails in `doctor`, or the dashboard shows it failing | Read `~/.agentsmith/runners/<name>/agentsmith-run.log`; remove it with `/usr/local/bin/agentsmith runner remove <name> --token -` (path B: `~/.local/bin/agentsmith`, removal token piped in) and add it again. |
| Machine offline; `service` fails in `doctor` | System service: `sudo /usr/local/bin/agentsmith service status agent --user ci-web`. User service: `"$HOME/.local/bin/agentsmith" service status agent` as `ci-web`, plus `loginctl enable-linger`. |
| Job stuck in `Queued` | No online runner has every `runs-on` label; for this runner use `[as-build-1]`. |

Logs: `~/.agentsmith/logs/agent.log` (macOS); `journalctl -u agentsmith-agent`, or `journalctl --user -u agentsmith-agent` as `ci-web` (Linux).
