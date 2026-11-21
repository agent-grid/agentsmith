# Agent runbook: add this machine to an Agent Smith fleet

This runbook is for an AI agent (or a person) with a shell on a CI machine. Follow it top to bottom: install `agentsmith`, join the fleet, add a runner for one repository, prove a job runs on it, then switch a workflow over.

- The same steps as a skill: [`skills/agentsmith-setup/SKILL.md`](../skills/agentsmith-setup/SKILL.md).
- New to self-hosted runners? Read [Self-hosted runners in 5 minutes](self-hosted-runners-in-5-minutes.md) first.
- How the pieces fit: [How Agent Smith works](how-it-works.md).

Flags marked **(needs #83 CLI PR)** (`--json`, `--password-stdin`, `agentsmith doctor`, stable exit codes) come from a pull request that is still open. If `agentsmith <command> --help` or an "invalid options" error shows the flag does not exist yet, use the fallback given next to it.

## Rules for the agent

1. **Secrets never go in arguments.** Read join tokens, registration tokens and passwords from stdin (`-`), a `0600` file or an environment variable set from a file. Never type a token into a command line, never `echo` it, never print it back to the user.
2. **Never run as root.** Run the installer and `agentsmith runner add` as the ordinary account that should own the runners. Use `sudo` only where this runbook says so.
3. **Do not touch runners you did not create.** If the machine already runs GitHub Actions runners, Agent Smith shows them as `observed`. Leave them alone.
4. **Change workflows by pull request.** Editing `runs-on` changes where other people's jobs run. Open a PR; do not push to the default branch.
5. **Stop and ask** if anything needs a human: a missing token, MFA, a public repository, or a choice between OS accounts.

## Inputs to collect first

| Input | Example (placeholder) | Where it comes from |
|---|---|---|
| Dashboard URL | `https://dashboard.example.com:7878` | The admin. It ends without a path. |
| Join token | file `~/.agentsmith-join-token` holding `asj_…` | The admin: Settings → Add machine, or `agentsmith server token create`. Single use, valid for 1 hour. |
| Repository | `acme/web` | The user. It must be **private**, or public without workflows from fork pull requests. |
| Runner label | `as-build-1` | Pick a label no other runner has. |
| GitHub access for a registration token | `gh` signed in with admin rights on the repo | The user. Not needed if the admin's join token already includes a runner. |

Ask the admin to put the join token in a file on this machine rather than paste it into chat:

```sh
umask 077
cat > ~/.agentsmith-join-token    # paste the token, press Enter, then Ctrl-D
```

If the token was pasted into chat anyway, it is single-use and expires within an hour: use it promptly and delete the file afterwards.

## 1. Check prerequisites

```sh
uname -sm                     # Darwin or Linux; x86_64, amd64, arm64 or aarch64
id -u                         # must not be 0 (root)
command -v curl               # required for https:// dashboards
curl -fsS "$DASHBOARD_URL/healthz"    # prints: ok
```

| Result | Meaning | Do this |
|---|---|---|
| `id -u` prints `0` | You are root. | Switch to (or ask the user to create) an ordinary account without sudo for the runners. |
| `healthz` fails to connect | No network path to the dashboard. | Check the private network (for example `tailscale status`). Do not open the dashboard to the internet. |
| URL starts with `http://` and is not `localhost` | Plain HTTP. | Allowed only over an encrypted overlay such as Tailscale or WireGuard. Add `--allow-http` below. Otherwise stop and ask. |

Set the variables used below:

```sh
DASHBOARD_URL=https://dashboard.example.com:7878
JOIN_TOKEN_FILE=~/.agentsmith-join-token
REPO=acme/web
LABEL=as-build-1
```

## 2. Install and join

The dashboard serves the installer and binaries itself, so this machine needs no GitHub access to enroll. The installer checks each download's SHA-256, installs `agentsmith`, joins the fleet and installs the agent service.

Download the installer first, so you can read it before running it:

```sh
# https:// dashboard: refuse any redirect to plain HTTP
curl --proto '=https' --proto-redir '=https' -fsSL "$DASHBOARD_URL/install.sh" -o /tmp/agentsmith-install.sh
# http:// dashboard on an encrypted overlay: keep the download off any proxy
curl --noproxy '*' -fsSL "$DASHBOARD_URL/install.sh" -o /tmp/agentsmith-install.sh
```

Run it with the token in its environment, read from the file. The token never appears in an argument list or in shell history:

```sh
AGENTSMITH_JOIN_TOKEN="$(cat "$JOIN_TOKEN_FILE")" sh /tmp/agentsmith-install.sh --join "$DASHBOARD_URL" --name build-1
# plain http:// dashboard on an encrypted overlay: add --allow-http
```

Or let the installer read the file itself, and never prompt or wait for a `sudo` password (needs #83 CLI PR):

```sh
sh /tmp/agentsmith-install.sh --non-interactive --join "$DASHBOARD_URL" --join-token-file "$JOIN_TOKEN_FILE" --name build-1
```

Without a token and without a terminal, the installer stops with `--join needs a join token`; it never waits for input.

- The binary goes to `/usr/local/bin` when `sudo` works without a password, else `~/.local/bin`. Add `~/.local/bin` to `PATH` if needed.
- The agent runs as a system service when `sudo -n` works, else as a user service. On Linux, a user service stops at logout unless someone runs `sudo loginctl enable-linger "$(id -un)"` once; the installer prints that hint. On macOS a user service runs only while that user is logged in.
- If the admin's join token included a runner, the installer creates it too. Skip to [step 4](#4-check-the-runner).

Delete the token file once the join succeeded: `rm -f "$JOIN_TOKEN_FILE"`.

**Step by step instead** (same result, easier to retry one part):

```sh
AGENTSMITH_INSTALL_DIR="$HOME/.local/bin" sh /tmp/agentsmith-install.sh   # binary only
agentsmith join "$DASHBOARD_URL" - --name build-1 < "$JOIN_TOKEN_FILE"
agentsmith join "$DASHBOARD_URL" --token-file "$JOIN_TOKEN_FILE" --name build-1 --json   # (needs #83 CLI PR)
agentsmith service install agent                                    # user service
sudo agentsmith service install agent --user "$(id -un)"             # or a system service
```

**Check:**

```sh
agentsmith status
agentsmith status --json      # (needs #83 CLI PR)
```

`status` prints `Server:`, `Machine:` and `Health: reachable`, then the runner table. With `--json`, expect `"server_reachable": true`. The machine appears on the dashboard's Machines page within 15 seconds.

```sh
agentsmith doctor --json      # (needs #83 CLI PR)
```

`doctor` checks the install, the service, server connectivity and auth, runner discovery, each runner, and GitHub reachability. It prints `{"ok": …, "checks": [{"name", "status", "message", "fix"}]}`, where `status` is `ok`, `warn` or `fail`. It exits 0 when nothing fails and 6 when a check fails. For each `warn` or `fail`, do what its `fix` says.

## 3. Add a runner for the repository

A runner needs a **registration token**: a short-lived (1 hour) GitHub token that lets one `config.sh` register a runner with the repo. Mint it with `gh` (needs admin rights on the repo) and pipe it straight in:

```sh
gh api -X POST "repos/$REPO/actions/runners/registration-token" --jq .token \
  | agentsmith runner add --repo "$REPO" --labels "$LABEL" --no-default-labels --token -
```

- `--no-default-labels` drops `self-hosted`, the OS and the architecture labels, so only a job that names `$LABEL` can land here. That is the safe way to try a new machine. Leave it off once you want ordinary `runs-on: [self-hosted, linux, x64]` jobs here.
- `--count N` (1–8) adds several runners at once, so several jobs run in parallel. Each needs one CPU core and a few GB of RAM to spare.
- `runner add` downloads the latest `actions/runner` release, checks its SHA-256, registers it and records it in `~/.agentsmith/agent.json`. The running agent starts it within 10 seconds.
- `--json` (needs #83 CLI PR) prints `{"runners": [{"name", "repo", "labels", "version"}]}`.
- A token saved in a `0600` file works too: `--token-file FILE` (needs #83 CLI PR), or `AGENTSMITH_RUNNER_TOKEN` set from the file.

If `gh` is not available, ask the admin for a join token with a runner (Settings → Add machine → create a runner, or `agentsmith server token create --runner-repo acme/web --runner-labels as-build-1 --no-default-labels`). The repo must be on the dashboard's watch list for that.

## 4. Check the runner

```sh
agentsmith runner list
agentsmith runner list --json     # (needs #83 CLI PR)
```

Expect one row per runner, `KIND managed`, `STATE online` (or `busy` while it runs a job). `offline` right after `runner add` is normal for up to 10 seconds. With `--json`, each item in `items` has `"managed": true` and `"state": "online"`.

From GitHub's side:

```sh
gh api "repos/$REPO/actions/runners" \
  --jq '.runners[] | {name, status, busy, labels: [.labels[].name]}'
```

Expect your runner with `"status": "online"` and `$LABEL` among its labels.

## 5. Prove a job runs on it

Agent Smith ships a canary workflow, [`.github/workflows/selfhosted-canary.yml`](../.github/workflows/selfhosted-canary.yml). It takes one input, `runner_label`, runs `runs-on: ${{ inputs.runner_label }}`, prints the OS, architecture, CPU count and memory, then `canary ok`. It uses no secrets and no token permissions.

Use it only in a private repository: GitHub's runner writes the runner name and machine name into every job log.

1. Add the file to `$REPO`'s default branch through a pull request (GitHub only offers `workflow_dispatch` for workflows on the default branch). If the user has not asked you to change their repo, ask first.
2. Dispatch it and wait for the result:

```sh
gh workflow run selfhosted-canary.yml --repo "$REPO" -f runner_label="$LABEL"
sleep 5
RUN_ID=$(gh run list --repo "$REPO" --workflow selfhosted-canary.yml --limit 1 --json databaseId --jq '.[0].databaseId')
gh run watch "$RUN_ID" --repo "$REPO" --exit-status
gh run view "$RUN_ID" --repo "$REPO" --log | grep 'canary ok'
```

`gh run watch --exit-status` exits 0 when the run succeeded. The job also appears on the dashboard's Jobs page with this machine in the "Ran on" column once the server's next poll cycle runs (about a minute), if `$REPO` is on the watch list.

## 6. Switch `runs-on`

Once the canary passes, move real jobs over. Change one job first, by pull request:

```yaml
# before: GitHub-hosted
jobs:
  test:
    runs-on: ubuntu-latest
```

```yaml
# after: only runners with your label
jobs:
  test:
    runs-on: [self-hosted, as-build-1]
```

- A job goes to a runner that has **every** label it lists. With `--no-default-labels` the runner has only your labels, so use `runs-on: [as-build-1]` or re-add the runner without that flag.
- For "any of my Linux x64 runners": `runs-on: [self-hosted, linux, x64]`, on runners that kept the default labels.
- Self-hosted machines lack the hosted images' preinstalled tools. Keep `actions/setup-*` steps, or install toolchains on the machine once.
- Watch the PR's checks. If the job queues with no runner, the labels do not match any online runner.

## Exit codes and errors

Today every failure exits 1 with one `error:` line on stderr, and an unknown top-level command exits 2. The stable codes below are **(needs #83 CLI PR)**:

| Code | Meaning | Usual next step |
|---:|---|---|
| 0 | Success. | |
| 1 | Other failure. | Read the one-line error on stderr. |
| 2 | Usage: unknown command or bad flags. | Check the command against this page. |
| 3 | Not configured: not enrolled, or no `server.json`. | Run `join` (or `server init`). |
| 4 | Cannot reach the dashboard. | Check `$DASHBOARD_URL/healthz` and the network. |
| 5 | Auth refused: bad, expired or used join token, or a revoked machine. | Get a new join token from the admin. |
| 6 | `doctor` found a failing check. | Follow each failing check's `fix`. |

With `--json`, a failure also prints `{"error": {"code", "message"}}` on stdout, with `code` one of `usage`, `not_configured`, `unreachable`, `auth_refused` or `error`. Human-readable progress goes to stderr, so stdout stays parseable.

## Troubleshooting

Start with `agentsmith status` and `agentsmith doctor` (needs #83 CLI PR). Then match the message:

| Message or symptom | Cause | Fix |
|---|---|---|
| `--join needs a join token` (installer) / `join token required` | No token in the environment or on stdin. | Set `AGENTSMITH_JOIN_TOKEN` from the token file, or pass `-` and the file on stdin. |
| `enroll: server returned HTTP 401` | The join token is wrong, expired (1 hour) or used. | Ask the admin for a new one. |
| `enroll: server returned HTTP 403` | The token's runner repo is no longer watched, or the token was created with too long a lifetime. | Ask the admin to watch the repo, or to create a join token without a runner and use step 3. |
| `enroll: server returned HTTP 502` | GitHub refused to mint the registration token for the join token's runner. The join token was not used. | Ask the admin to check the provision token (`Administration: write` on the repo), then retry the same command. |
| `enroll: server request failed` | No network path. | `curl -fsS "$DASHBOARD_URL/healthz"`; check the overlay network. |
| `plain HTTP to a non-loopback server requires --allow-http` | `http://` dashboard URL. | Only over an encrypted overlay: add `--allow-http`. Otherwise ask for the `https://` URL. |
| `agent is not enrolled; run agentsmith join` | `join` never succeeded for this account. | Run step 2 as the same account the agent service runs as. |
| `Health: unavailable` in `status` | The dashboard is down or unreachable. | Ask the admin; the agent keeps queuing samples and resends. |
| `runner add must run as the runner's non-root user` | Run as root or with sudo. | Run it as the ordinary runner account, without sudo. |
| `a valid runner registration token is required` | Empty stdin or an expired registration token. | Mint a fresh token (step 3); they last one hour. |
| `could not reach GitHub runner releases` / `runner download failed` | No HTTPS access to `api.github.com` or `github.com`. | Allow outbound HTTPS to GitHub; runners need it to take jobs anyway. |
| `run sudo ./bin/installdependencies.sh` (Linux) | The runner's system libraries are missing. | Ask the user to run it once in the directory printed, with sudo, then remove that directory and repeat step 3. |
| `STATE failing` in `runner list` | The runner failed to start 5 times within an hour. | Read `~/.agentsmith/runners/<name>/agentsmith-run.log`. Then `agentsmith runner remove <name>` and add it again. |
| Runner `offline` and the machine offline on the dashboard | The agent service is not running. | `agentsmith service status agent`; on Linux user services, `loginctl enable-linger`. |
| The job stays `Queued` | No online runner has every label in `runs-on`. | Compare `gh api repos/$REPO/actions/runners` labels with the workflow's `runs-on`. |
| The job ran, but the dashboard shows no job | The repo is not watched, or GitHub is not connected. | Ask the admin to add it (`agentsmith server watch add acme/web`) and set the poll token. |

Logs: the agent logs to `~/.agentsmith/logs/agent.log` on macOS and to the journal on Linux (`journalctl --user -u agentsmith-agent` for a user service, `journalctl -u agentsmith-agent` for a system service). A runner's own output is in `~/.agentsmith/runners/<name>/agentsmith-run.log`.

To undo: `agentsmith runner remove <name> --token -` with a removal token on stdin (`gh api -X POST repos/$REPO/actions/runners/remove-token --jq .token`), then `agentsmith service uninstall agent`. The admin revokes the machine on the dashboard.

## For the admin: create the dashboard and a join token without prompts

Only if the user asked you to set up the dashboard too, on the dashboard machine, as an account that no CI job runs as:

```sh
agentsmith server init --tailscale                          # prints URL and a generated admin password, once
agentsmith server init --tailscale --password-file admin-password.txt --json   # (needs #83 CLI PR): writes a generated password 0600, prints none
agentsmith server init --tailscale --password-stdin --json < chosen-password.txt   # (needs #83 CLI PR): your own password, never printed
agentsmith server github set-token < poll-token.txt         # GitHub token on stdin
agentsmith server watch add acme/web
umask 077; agentsmith server token create | head -n 1 > join-token   # line 1 is the token, line 2 the install command
agentsmith server token create --json                       # (needs #83 CLI PR)
```

The full dashboard setup (release files, service, TLS, two GitHub tokens) is in the [README Quickstart](../README.md#quickstart). Copy the join token file to the CI machine over a channel you trust (for example `scp` over the overlay network), not through chat.
