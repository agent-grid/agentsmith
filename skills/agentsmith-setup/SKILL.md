---
name: agentsmith-setup
description: Install Agent Smith on a macOS or Linux machine, join it to a fleet dashboard, add a GitHub Actions self-hosted runner for a private repository in a dedicated OS account, prove a job runs on it, switch a workflow's runs-on, and troubleshoot. Use when asked to "add this machine to my fleet", "install agentsmith", "set up a self-hosted runner with Agent Smith", or to debug an Agent Smith machine or runner.
---

# Agent Smith setup

Adds a CI machine to an Agent Smith fleet and gives it a GitHub Actions runner. The full runbook, with every error message, is [docs/agents.md](https://github.com/agent-grid/agentsmith/blob/main/docs/agents.md). Background: [Self-hosted runners in 5 minutes](https://github.com/agent-grid/agentsmith/blob/main/docs/self-hosted-runners-in-5-minutes.md).

Items marked **(needs #97)** come from [#97](https://github.com/agent-grid/agentsmith/pull/97), and the dashboard must serve #97's installer and binary for them. If a flag is rejected with a usage error, use the fallback shown. Every block sets its own variables, so each runs in a fresh shell. Replace the placeholders (`dashboard.example.com`, `acme/web`, `as-build-1`, `ci-web`, `build-1`) in each block.

## Two places

- **Admin side** (trusted): the user's workstation, or an admin account on the CI machine that runs no jobs. It holds `gh` with repo admin rights and `sudo`. It runs the repo checks, the registration tokens, root installs, the canary and the workflow PRs.
- **Runner account** (runs every CI job): a dedicated OS account such as `ci-web`, one per repo or trust level. It holds no `gh` or PAT login, no SSH keys to other hosts, no agent API keys, no sudo and no admin group. It runs `join`, `runner add`, `status` and `doctor`. From an admin account on the same machine, reach it with `sudo -iu ci-web`.

## Hard rules

- **Secrets never go in arguments.** Tokens and passwords go on stdin (`-`), in a file created under `umask 077`, or in an environment variable read from such a file. Never echo or print them, never repeat them to the user, and delete the files after use.
- **Never sign `gh` in inside the runner account.**
- **Private repos only:** `gh repo view acme/web --json visibility --jq .visibility` must print `PRIVATE` or `INTERNAL`. For `PUBLIC`, stop and ask. Fork-PR workflows must be off unless everyone with read access is trusted.
- **The runner account must not have passwordless sudo:** `sudo -n true` must fail in it. If it succeeds, stop and ask.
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
sudo -iu ci-web sh -c 'sudo -n true 2>/dev/null && echo "STOP: passwordless sudo" || echo ok'
id -Gn ci-web          # no sudo, wheel or admin
```

Install a root-owned binary. Fetch into a private directory, using one curl line only, read the script, then install:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
umask 077
d="$HOME/agentsmith-install"
rm -rf "$d" && mkdir -m 700 "$d" &&
  curl --proto '=https' --proto-redir '=https' -fsSL "$DASHBOARD_URL/install.sh" -o "$d/install.sh" &&
  echo "read ~/agentsmith-install/install.sh, then: sudo sh ~/agentsmith-install/install.sh && rm -rf ~/agentsmith-install"
# confirmed encrypted-overlay http:// only: curl --noproxy '*' -fsSL instead
```

**Path B** (only the runner account, which has no sudo). Run the same `sudo -n true` check in it, then:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
umask 077
d=$(mktemp -d) &&
  curl --proto '=https' --proto-redir '=https' -fsSL "$DASHBOARD_URL/install.sh" -o "$d/install.sh" &&
  AGENTSMITH_INSTALL_DIR="$HOME/.local/bin" sh "$d/install.sh" && rm -rf "$d"
```

## 3. Join token [admin]

Prefer a join token that creates the runner, so no GitHub credential reaches the CI machine. The repo must be watched and the dashboard needs a provision token. Use Settings → Add machine → create a runner, with label `as-build-1` and no default labels. Or, on the dashboard host:

```sh
umask 077
out=$(mktemp) &&
  agentsmith server token create --runner-repo acme/web --runner-labels as-build-1 --no-default-labels > "$out" &&
  rm -f ~/.agentsmith-join-token && head -n 1 "$out" > ~/.agentsmith-join-token &&
  rm -f "$out" && test -s ~/.agentsmith-join-token && echo "join token saved"
```

Copy the file to the account that runs `join` (`scp` over the overlay), never through chat. It is single-use and valid for 1 hour.

## 4. Join [runner]

Path A, from the admin account:

```sh
sudo -iu ci-web /usr/local/bin/agentsmith join https://dashboard.example.com:7878 - --name build-1 < ~/.agentsmith-join-token &&
  sudo /usr/local/bin/agentsmith service install agent --user ci-web
```

Path B, in the runner account:

```sh
PATH="$HOME/.local/bin:$PATH"
agentsmith join https://dashboard.example.com:7878 - --name build-1 < ~/.agentsmith-join-token &&
  agentsmith service install agent
# (needs #97): --token-file ~/.agentsmith-join-token instead of "- <"
```

On a confirmed overlay `http://` URL, add `--allow-http` after `-`.

Delete the token only after the join worked: path A `sudo -iu ci-web /usr/local/bin/agentsmith status && rm -f ~/.agentsmith-join-token`; path B `agentsmith status && rm -f ~/.agentsmith-join-token`. If join says `enrolled, but runner provisioning failed`, keep the enrollment and do step 5; never join twice.

Checks, as the runner account: `agentsmith status` should show `Health: reachable`. `agentsmith doctor --json` (needs #97) should report `"ok": true`; apply the `fix` of every `warn` or `fail`. A Linux user service also needs the admin to run `sudo loginctl enable-linger ci-web`.

## 5. Add a runner (only if the join token had none)

Mint the registration token on the admin side and pipe it into the runner account. One token lasts 1 hour and can register several runners.

```sh
gh api -X POST repos/acme/web/actions/runners/registration-token --jq .token \
  | sudo -iu ci-web /usr/local/bin/agentsmith runner add --repo acme/web --labels as-build-1 --no-default-labels --token -
```

From another machine, pipe into `ssh ci-web@build-1 'PATH=/usr/local/bin:$HOME/.local/bin:$PATH agentsmith runner add … --token -'`. Then, as the runner account:

```sh
PATH="/usr/local/bin:$HOME/.local/bin:$PATH"
agentsmith runner list            # KIND managed, STATE online within ~10 s
```

The runner has **only** the label `as-build-1` (`--no-default-labels`: no `self-hosted`, OS or arch labels).

If Linux says to run `installdependencies.sh`, install the libraries with the OS package manager on the admin side. Do not run that script as root from the runner account's directory.

## 6. Verify a job ran [admin]

Add `.github/workflows/selfhosted-canary.yml` from the Agent Smith repo to the default branch of `acme/web` by PR (ask first). Then dispatch it and follow exactly that run, all in one shell:

```sh
REPO=acme/web
BRANCH=$(gh repo view "$REPO" --json defaultBranchRef --jq .defaultBranchRef.name)
SINCE=$(date -u +%Y-%m-%dT%H:%M:%SZ)
RUN_ID=$(gh api -X POST "repos/$REPO/actions/workflows/selfhosted-canary.yml/dispatches" \
  -f ref="$BRANCH" -f "inputs[runner_label]=as-build-1" -F return_run_details=true --jq '.workflow_run_id // empty')
ME=$(gh api user --jq .login)
for i in 1 2 3 4 5 6 7 8 9 10 11 12; do
  [ -n "$RUN_ID" ] && break
  sleep 5
  RUN_ID=$(gh run list --repo "$REPO" --workflow selfhosted-canary.yml --event workflow_dispatch --user "$ME" \
    --limit 20 --json databaseId,createdAt \
    --jq "[.[] | select(.createdAt >= \"$SINCE\")] | if length == 1 then .[0].databaseId else empty end")
done
[ -n "$RUN_ID" ] && gh run watch "$RUN_ID" --repo "$REPO" --exit-status &&
  gh run view "$RUN_ID" --repo "$REPO" --log | grep 'canary ok'
```

Never dispatch twice. If no single run matches, open the run you started in the Actions tab. You are done when `gh run watch` exits 0 and the log shows `canary ok`.

## 7. Switch runs-on [admin]

By PR, one job first:

```yaml
runs-on: ubuntu-latest      # before
runs-on: [as-build-1]       # after: matches the runner added with --no-default-labels
```

A job needs a runner with every label it lists, so `[self-hosted, as-build-1]` never matches this runner. Only runners added without `--no-default-labels` carry `self-hosted`, the OS and the architecture. Keep `actions/setup-*` steps: self-hosted machines lack the hosted images' tools.

## Troubleshooting

Current release: every failure prints `error: …` and exits 1, and the installer exits 1 on any error. With #97: `agentsmith: error: …` and exit codes 0 ok, 1 failure, 2 usage (bad flag, or a secret missing, empty or on a terminal), 3 not enrolled, 4 dashboard unreachable, 5 join token refused, 6 doctor found a `fail`. Under `--json`, `join`, `status` and `doctor` print their result even on failure, and `runner add` does once it created a runner. Otherwise stdout carries `{"error": {"code", "message"}}`.

| Message | Fix |
|---|---|
| `join token required`, `--join needs a join token`, `token on stdin is empty` | Pipe the token file in with `- < file`; check it is not empty. |
| `enroll: server returned HTTP 401`, or `the server refused the join token` (exit 5) | Token wrong, expired or used: ask the admin for a new one. |
| `enroll: server returned HTTP 403`, or `refused this join token (HTTP 403)` (exit 5) | The runner repo is not watched: ask the admin, or join without a runner and do step 5. |
| `enroll: server returned HTTP 502`, or `could not get a runner registration token from GitHub` | The admin checks the provision token, then retry. The join token is still valid. |
| `enroll: server request failed`, or `cannot reach the server` (exit 4) | Check `/healthz` and the overlay network. |
| `plain HTTP to a non-loopback server requires --allow-http` | Ask the user to confirm an encrypted overlay before adding `--allow-http`. |
| `agent.json: no such file or directory`, or `this machine is not enrolled` (exit 3) | Join as the runner account. |
| `server.auth` fails in `doctor` | `refused this machine's credential`: revoked, so get a new join token. Otherwise fix the network or the server; do not re-enroll. |
| `runner add must run as the runner's non-root user` | Run it via `sudo -iu ci-web`, not as root. |
| `a valid runner registration token is required` | Mint one on the admin side and pipe it in. |
| `configure <name>: …` | The registration token probably expired (1 hour): mint a fresh one. |
| `run sudo ./bin/installdependencies.sh` | Install the libraries with the OS package manager on the admin side. |
| Runner stays `offline`, or the dashboard shows it failing | Read `~/.agentsmith/runners/<name>/agentsmith-run.log`; remove the runner and add it again. |
| Machine offline; `service` fails in `doctor` | System service: `sudo /usr/local/bin/agentsmith service status agent --user ci-web`. User service: `agentsmith service status agent` as `ci-web`, plus `loginctl enable-linger`. |
| Job stuck in `Queued` | No online runner has every `runs-on` label; for this runner use `[as-build-1]`. |

Logs: `~/.agentsmith/logs/agent.log` (macOS); `journalctl -u agentsmith-agent`, or `journalctl --user -u agentsmith-agent` as `ci-web` (Linux).
