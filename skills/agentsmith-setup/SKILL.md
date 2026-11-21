---
name: agentsmith-setup
description: Install Agent Smith on a macOS or Linux machine, join it to a fleet dashboard, add a GitHub Actions self-hosted runner for a repository, prove a job runs on it, switch a workflow's runs-on, and troubleshoot. Use when asked to "add this machine to my fleet", "install agentsmith", "set up a self-hosted runner with Agent Smith", or to debug an Agent Smith machine or runner.
---

# Agent Smith setup

Adds this machine to an Agent Smith fleet and gives it a GitHub Actions runner. The full runbook, with every error message, is [docs/agents.md](https://github.com/agent-grid/agentsmith/blob/main/docs/agents.md). Background: [Self-hosted runners in 5 minutes](https://github.com/agent-grid/agentsmith/blob/main/docs/self-hosted-runners-in-5-minutes.md).

Flags marked **(needs #97)** come from [#97](https://github.com/agent-grid/agentsmith/pull/97) and may not exist in the installed version yet. If one is rejected with a usage error, use the fallback shown next to it.

## Hard rules

- **Secrets never go in arguments.** Join tokens, registration tokens and passwords go on stdin (`-`), in a `0600` file, or in an environment variable set from a file. Never echo or print them, and never repeat them to the user.
- **Not as root.** Run the installer and `runner add` as the ordinary account that should own the runners.
- **Never touch runners Agent Smith did not create** (`KIND observed` in `runner list`).
- **Change workflows by pull request**, never by pushing to the default branch.
- **Refuse public repos that run workflows from fork pull requests.** Use only private repos for the canary.
- **Stop and ask** for missing tokens, MFA, plain `http://` outside an encrypted overlay, or a choice of OS account.

## Inputs

Ask for the ones you do not have:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878   # from the admin
JOIN_TOKEN_FILE=~/.agentsmith-join-token            # admin writes asj_... here, 0600; single use, 1 hour
REPO=acme/web                                       # private repo the runner serves
LABEL=as-build-1                                    # a label no other runner has
```

## 1. Preflight

```sh
uname -sm; id -u                       # Darwin/Linux; id must not be 0
curl -fsS "$DASHBOARD_URL/healthz"     # ok
```

An `http://` URL that is not loopback is allowed only over Tailscale, WireGuard or a similar overlay. Add `--allow-http` to the install and join commands.

## 2. Install and join

```sh
curl --proto '=https' --proto-redir '=https' -fsSL "$DASHBOARD_URL/install.sh" -o /tmp/agentsmith-install.sh
AGENTSMITH_JOIN_TOKEN="$(cat "$JOIN_TOKEN_FILE")" sh /tmp/agentsmith-install.sh --join "$DASHBOARD_URL" --name build-1
# or (needs #97):
sh /tmp/agentsmith-install.sh --non-interactive --join "$DASHBOARD_URL" --join-token-file "$JOIN_TOKEN_FILE" --name build-1
rm -f "$JOIN_TOKEN_FILE"
```

For a plain `http://` dashboard on an overlay, fetch with `curl --noproxy '*' -fsSL` and add `--allow-http`.

Check:

```sh
agentsmith status                 # Health: reachable
agentsmith doctor --json          # (needs #97) "ok": true, no check "status": "fail"; exit 0. Follow the "fix" of every warn/fail
```

On Linux with a user service, the agent stops at logout until someone runs `sudo loginctl enable-linger "$(id -un)"` once. Ask the user to run it.

## 3. Add a runner

Skip this if the admin's join token already created a runner (`agentsmith runner list` shows one).

```sh
gh api -X POST "repos/$REPO/actions/runners/registration-token" --jq .token \
  | agentsmith runner add --repo "$REPO" --labels "$LABEL" --no-default-labels --token -
agentsmith runner list            # KIND managed, STATE online within ~10 s
agentsmith runner list --json     # (needs #97)
```

`gh` needs admin rights on `$REPO`. Without them, ask the admin for a join token with a runner spec instead.

## 4. Verify a job ran

Copy `.github/workflows/selfhosted-canary.yml` from the Agent Smith repo into `$REPO`'s default branch through a PR (ask first). Then:

```sh
gh workflow run selfhosted-canary.yml --repo "$REPO" -f runner_label="$LABEL"
sleep 5
RUN_ID=$(gh run list --repo "$REPO" --workflow selfhosted-canary.yml --limit 1 --json databaseId --jq '.[0].databaseId')
gh run watch "$RUN_ID" --repo "$REPO" --exit-status
gh run view "$RUN_ID" --repo "$REPO" --log | grep 'canary ok'
```

Done when `gh run watch` exits 0 and the log shows `canary ok`.

## 5. Switch runs-on

In a PR, change one job first:

```yaml
runs-on: ubuntu-latest          # before
runs-on: [self-hosted, as-build-1]   # after; use [as-build-1] alone if the runner has no default labels
```

A job needs a runner with every label it lists. Keep `actions/setup-*` steps: self-hosted machines lack the hosted images' tools.

## Troubleshooting

Exit codes (needs #97): 0 ok · 1 failure · 2 usage, or a secret missing or offered on a terminal · 3 not enrolled · 4 dashboard unreachable · 5 join token refused · 6 doctor found a `fail`. With `--json`, a failure prints `{"error": {"code", "message"}}` on stdout. Errors are one line on stderr: `agentsmith: error: …` with #97, `error: …` before it, when every failure exits 1.

| Message | Fix |
|---|---|
| `join token required` / `--join needs a join token` | Set the token from the file, pass `-` with the file on stdin, or `--token-file` (needs #97). |
| `enroll: server returned HTTP 401`, or `the server refused the join token` (exit 5) | Token wrong, expired or used: ask the admin for a new one. |
| `enroll: server returned HTTP 403`, or `refused this join token (HTTP 403)` (exit 5) | The token's runner repo is not watched: ask the admin, or join without a runner and use step 3. |
| `enroll: server returned HTTP 502`, or `could not get a runner registration token from GitHub` | GitHub refused to mint a runner token; the join token is still valid. The admin checks the provision token, then retry. |
| `plain HTTP to a non-loopback server requires --allow-http` | Only on an encrypted overlay: add `--allow-http`. |
| `enroll: server request failed`, or `cannot reach the server` (exit 4) | Check `curl -fsS "$DASHBOARD_URL/healthz"` and the overlay network. |
| `agent is not enrolled`, or `this machine is not enrolled` (exit 3) | Join as the same account the service runs as. |
| `runner add must run as the runner's non-root user` | Drop sudo; use the runner account. |
| `a valid runner registration token is required`, or `a GitHub runner registration token is required` (exit 2) | Mint a fresh registration token; they last one hour. |
| `run sudo ./bin/installdependencies.sh` | Ask the user to run it in the printed directory, remove that directory, repeat step 3. |
| `STATE failing` | Read `~/.agentsmith/runners/<name>/agentsmith-run.log`; `agentsmith runner remove <name>` and add again. |
| Job stuck in `Queued` | No online runner has every `runs-on` label; compare with `gh api repos/$REPO/actions/runners`. |
| `server.auth` fails in `doctor` | The machine was revoked: get a new join token and run `join` again. |
| Machine offline on the dashboard, or `service` fails in `doctor` | `agentsmith service status agent`; on Linux user services, enable linger. |

Logs: `~/.agentsmith/logs/agent.log` (macOS), `journalctl --user -u agentsmith-agent` or `journalctl -u agentsmith-agent` (Linux).
