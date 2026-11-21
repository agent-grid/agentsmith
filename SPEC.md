# Agent Smith — v0 spec

Status: v0.3, converged after two review rounds · Target: working deploy on a real fleet the same day.

## 1. Problem and goal

Cloud CI is billed per minute. When AI agents open and merge PRs all day, CI minutes grow with merges, not with headcount: a bill can go from under $100 to over $1,000 in a week. CI does not need five nines or low latency. It needs cheap CPU and RAM, and capacity that keeps up with the merge rate.

A month is 43,800 minutes. A $10/month VPS, a Hetzner box or a Mac mini you already own runs CI for every one of them at a fixed cost. GitHub already supports self-hosted runners. What is missing is the boring part: putting runners on many machines for many repos, and seeing whether the fleet is healthy, busy, saturated or wasted.

**Agent Smith v0** is one static binary, `agentsmith`, with two roles:

- `agentsmith agent` runs on every CI machine. It reports machine stats and the state of every GitHub Actions runner on the machine, and it creates and keeps alive the runners you ask it to manage (any number of repos per machine).
- `agentsmith server` runs on one primary machine. It hosts the dashboard: fleet health, jobs, utilization, queue time, per-machine benchmarks and capacity hints.

**Acceptance for v0**

1. The dashboard runs on a real Mac mini behind a login, reachable over a private network.
2. That Mac mini and one Linux box report in. Their existing runners appear, observe-only, with live busy state. Nothing about those runners changes.
3. Real jobs from a watched repo appear with machine, duration and queue time.
4. A fresh VM joins with one pasted command, gets a managed runner for a test repo with a unique label, and completes a job dispatched to that label.

Non-goals for v0: executing jobs ourselves (GitHub's runner does that), autoscaling, VM-per-job isolation, a hosted service, billing.

## 2. Core flows

1. **Dashboard (2 min).** Install the binary, `agentsmith server init --tailscale` (or `--listen`/`--public-url`), copy the release files (four binaries, `checksums.txt`, `install.sh`) into `<data-dir>/dist` so the server can hand them to new machines, then `sudo agentsmith service install server --user <service-user> --data-dir <data-dir>`. Init prints the URL and the admin password once.
2. **Connect GitHub.** Settings → GitHub → **Connect GitHub** (device flow, §4.1), confirm the account, tick repos to watch. Or, under "Use a token instead", paste a token (write-only) or pipe it to `agentsmith server github set-token`, and add repos as `owner/repo`.
3. **Add a machine (one command).** Settings → Add machine shows:
   `curl -fsSL <public-url>/install.sh | AGENTSMITH_JOIN_TOKEN=asj_… sh -s -- --join <public-url>` (plus `--allow-http` when the dashboard is plain HTTP on a private overlay)
   The server itself serves the installer and binaries, so a new machine needs no GitHub access to enroll. The script installs the binary, enrolls, and installs the agent service. The machine appears within 15 s.
4. **Give it a runner.** Either tick "create a runner" when creating the join token (repo, labels, count), or later run `agentsmith runner add --repo owner/repo --labels x --token -` with a GitHub registration token on stdin.
5. **Existing runners.** The agent finds runners that already run on the machine and reports them. It never starts, stops, reconfigures or deletes a runner it did not create.
6. **Use it.** `runs-on: [self-hosted, linux, x64]` or a custom label such as `runs-on: [self-hosted, my-fleet]`.

## 3. Architecture

```
          GitHub REST API (runs, jobs, runners; registration tokens)
                 ▲  server-held token
┌────────────────┴─────────────────┐        ┌──────────────────────────┐
│ agentsmith server                │◀──────▶│ browser (session login)  │
│  JSON API + embedded web UI      │        └──────────────────────────┘
│  SQLite (WAL) · GitHub poller    │◀── heartbeat every 10 s (bearer) ──┐
│  serves /install.sh and /dl/*    │                                    │
└──────────────────────────────────┘        ┌───────────────────────────┴──┐
                                            │ agentsmith agent (each host) │
                                            │  stats sampler               │
                                            │  runner discovery (ps)       │
                                            │  managed-runner keeper       │
                                            └──────────────────────────────┘
```

- **Go**, one static binary, `CGO_ENABLED=0`, for darwin and linux on amd64 and arm64. SQLite through `modernc.org/sqlite`. `golang.org/x/crypto/bcrypt`. `gopsutil/v4` for stats where it works without cgo, shell fallbacks otherwise. Standard `net/http` (Go 1.22 routing patterns), `flag`, `log/slog`. No other dependencies without the lead's approval.
- **UI:** static HTML, CSS and vanilla JS modules embedded with `embed.FS` (`web/static`). No build step, no CDN or external requests. Charts are inline SVG. All colours and fonts are CSS variables in one file, so a palette swap is one edit.
- **Paths:** server data dir `--data-dir` (default `~/.agentsmith/server`, or `/var/lib/agentsmith` when root) holding `server.json`, `agentsmith.db` and optional `dist/`. Agent home `~/.agentsmith/` holding `agent.json`, `runners/`, `cache/`, `logs/`. Override with `AGENTSMITH_HOME`. Dirs `0700`, files `0600`.
- **Default port** 7878.

### 3.1 Jobs come from the GitHub API

The agent never reads job content. The server polls GitHub for each watched repo (explicit `owner/repo` list; whole-org watch is deferred).

Each cycle (default every 60 s, one request budget per token):

1. `GET /repos/{o}/{r}/actions/runs?per_page=100&created=>={now − 24 h}`, following `Link` pagination. GitHub returns at most 1,000 results for a `created` filter, so when a tenth page comes back full the window is split in half and each half is listed on its own. On first sight of a repo the window is `backfill_hours` (default 72, max 168). The repo's `default_branch` comes from `GET /repos/{o}/{r}` (refreshed daily).
2. For every listed run whose `updated_at` or `run_attempt` differs from the stored row, and for every stored run that is not `completed` (fetched by id if it fell out of the window): upsert the run, then `GET /repos/{o}/{r}/actions/runs/{id}/jobs?filter=all&per_page=100` with pagination and upsert jobs by job id. Only after the last page is stored are `jobs_synced_updated_at` and `jobs_synced_attempt` set on the run; a run needs a jobs sync whenever they differ from its `updated_at` and `run_attempt`, completed or not, so a failure on page two is retried next cycle.
3. Every 5 cycles: `GET /repos/{o}/{r}/actions/runners?per_page=100` for runner id, name, labels, status and busy. A 403 or 404 here is recorded and ignored; job ingestion continues and labels stay unknown.

Known limit: a re-run of a run created more than 24 h ago is not picked up. Fields GitHub returns as null are never invented: unknown timestamps and `runner_id` are stored as NULL, and absent text (`runner_name`, `head_branch`, `workflow_name`, `conclusion`) is stored as the empty string and omitted from API responses. `workflow_name`, `event`, `head_branch` and `head_sha` fall back to the parent run.

Rate limits: a 403/429 with `Retry-After`, or with `x-ratelimit-remaining: 0`, is throttling: set `next_retry_at` from the header (at least 60 s for a secondary limit without one) and skip cycles until then. Any other 403 is a permission problem for that call only: record it and carry on. In-progress runs are refreshed before backfill. `GitHubStatus` exposes `last_success_at`, `next_retry_at`, `last_error`, `rate_remaining`, so stale data is visible. No ETag handling in v0.

**Which machine ran a job.** `jobs.runner_id` is matched to a runner an agent reported with the same `github_runner_id` (and a compatible scope). If the agent could not read the id, the fallback is `runner_name` when exactly one machine reports that name with a compatible scope. Conflicting reports and anything else are `machine_id = NULL`. Attribution is retried for unattributed jobs of the last 72 h whenever a machine reports a runner for the first time. `ran_on` is `fleet` (attributed), `hosted` (`runner_group_name == "GitHub Actions"`; a heuristic, since larger hosted runners can sit in custom groups), `other` (unclassified: a runner we do not see, such as a third-party runner service or a machine without an agent), or absent until a runner picks the job up. Showing `hosted` and `other` is deliberate: that is the work that ran outside the fleet.

### 3.2 Runners on a machine

Two kinds, never mixed up:

- **Observed**: found on the machine, created by someone else. Read-only. The agent never executes anything inside an observed runner's directory and never signals its processes.
- **Managed**: created by `agentsmith runner add` (or by a join token with a runner spec) under `~/.agentsmith/runners/<name>/`. The agent keeps its listener running.

**Discovery (every 10 s, no privileges needed).** Run `ps -A -ww -o pid=,ppid=,user=,args=` (works on macOS and Linux, shows other users' commands). `args` is the rendered argv, so matching is textual: a listener is a process whose command starts with a path matching `…/bin(\.[^/]+)?/Runner\.Listener` followed by a space or the end (the runner's self-update leaves `bin` as a link to `bin.<version>`, and paths may contain spaces); its runner root is the parent of that `bin` directory. A worker matches the same pattern with `Runner.Worker` and has that listener as its parent pid (fallback: same root). `listener` = a listener process exists for the root. `busy` = it has a worker. If `ps` fails, the tick reports `runners_ok: false` and null runner counts, and the keeper does nothing. The agent never signals a process it identified only from argv.

The set of roots = roots seen in `ps` ∪ managed roots ∪ `observe` entries in `agent.json`. For each root, identity comes from, in order:
1. `<root>/.runner` if readable: decode only `agentId`, `agentName`, `gitHubUrl` (tolerate a UTF-8 BOM and missing fields). Never open `.credentials*`, `.env`, `.path` or `_diag`.
2. An `observe` entry (`agentsmith runner observe <root> --name NAME [--repo o/r] [--id GITHUB_RUNNER_ID]`), for runners owned by another OS user whose files the agent cannot read.
3. Linux only, best effort: a systemd unit named `actions.runner.<scope>.<name>.service` whose `WorkingDirectory` is the root.
4. Otherwise the runner is reported with an empty name; the UI shows "unnamed runner" with a hint to map it.

Only `root_hash` (first 12 hex of SHA-256 of the absolute root) leaves the machine, never the path.

**`agentsmith runner add --repo o/r [--labels a,b] [--no-default-labels] [--count N] [--token -]`** (refuses to run as root):
1. Registration token from stdin (`--token -`), `AGENTSMITH_RUNNER_TOKEN`, or the provision block of the enroll response. The agent's long-lived credential cannot mint tokens.
2. Resolve the latest `actions/runner` release (`api.github.com/repos/actions/runner/releases/latest`), pick `actions-runner-{osx|linux}-{x64|arm64}-<ver>.tar.gz`, download to `cache/`, verify SHA-256 against the asset's `digest`. No digest and no `--sha256` means stop.
3. Name `<hostname-slug>-<4 hex>`; create `runners/<name>/` exclusively (fail if it exists), extract.
4. `./config.sh --unattended --url https://github.com/<o>/<r> --name <name> --work _work [--labels …] [--no-default-labels]` with the token in the child's `ACTIONS_RUNNER_INPUT_TOKEN` environment variable, never in argv. No `--replace`. Output is shown with the token masked. If the runner's dependency check fails on Linux, print the `sudo ./bin/installdependencies.sh` hint.
5. Append to `agent.json` `managed`. The running agent picks it up on its next tick.

**Keeping managed runners alive.** The unit of supervision is the `run.sh` wrapper, not the listener: the runner deliberately has no listener for a while during retries and self-update. The agent starts `<root>/run.sh` detached (own session, output appended to `<root>/agentsmith-run.log`) and records the wrapper's pid in `<root>/agentsmith.pid`. A managed runner is alive when that pid exists and its command is still that root's `run.sh`/`run-helper.sh`, or when a listener for the root exists. Each tick, for each managed runner that is not alive and not marked `removing`, the agent takes a per-root lock and starts one wrapper. At most 5 starts per hour per runner; after that it is reported `failing` until the agent restarts or `runner add/remove` touches it. The agent never stops or restarts a live runner, so an agent upgrade does not kill jobs (the agent's service unit leaves children alone, see §8).

**`agentsmith runner remove NAME [--token -] [--force]`**: managed only. First marks the runner `removing` in `agent.json` so the keeper leaves it alone. Refuses while the runner is busy unless `--force`. Stops the wrapper's own process group (the pid it recorded; SIGINT, then SIGKILL after 10 s) and checks it is gone. Runs `config.sh remove` with a removal token if one is given; if unregistering fails the directory and the `removing` state are kept so the command can be retried. Then deletes the directory and the entry.

**`agentsmith runner list`**: local table.

Cut from v0: adopting or restarting observed runners, `svc.sh`, org-scoped registration, runner auto-update control.

### 3.3 Machine stats

Every 10 s: CPU % (all cores), load 1/5/15, memory used, swap used, disk total/used of the volume holding the agent home, plus `runners_online` and `runners_busy` from the same tick (both null when discovery failed at that tick). Host facts (OS, arch, CPU model, cores, RAM, kernel, uptime, agent version) ride in every heartbeat. If a send fails, samples queue (max 60) and go with the next heartbeat.

Server keeps raw samples 7 days and buckets at query time. A janitor runs hourly.

## 4. Security model

The dashboard is for a private network (Tailscale, WireGuard or a trusted LAN). We defend against: other hosts on the network, a leaked join token or agent credential, a CI job on a runner trying to reach Agent Smith's secrets, and secrets leaking through UI, logs or API.

- **Bind and URL.** Default listen is `127.0.0.1:7878`. `server init --tailscale` asks the local `tailscale ip -4` and binds only that address. Any other address needs an explicit `--listen`. `public_url` (flag `--public-url`, stored in `server.json`) is what join commands and the installer use. Plain HTTP to a non-loopback address is only for an encrypted overlay, and the admin has to say so: `server init --tailscale` records `plain_http_ok`, any other non-loopback http URL needs `--insecure-http`. Without that approval or TLS, `server run` refuses to start on a non-loopback address (and join tokens are refused); a `--listen` override that differs from the stored address needs `run --insecure-http` again. `--tls-cert/--tls-key` turn on HTTPS.
- **Agent side of transport.** `join` and the agent refuse a plain `http://` server that is not loopback unless enrolled with `--allow-http` (the generated join command adds it when `public_url` is http). With https the certificate is always verified.
- **Dashboard login.** One admin. `server init` generates a 24-character password, prints it once, stores bcrypt (cost 12). `server passwd` resets (stdin or generated). Session: 32 random bytes in cookie `as_session` (`HttpOnly`, `SameSite=Strict`, `Path=/`, `Secure` under TLS); the server stores only its SHA-256; 14-day expiry; logout deletes it. Login: 5 failures per 5 min per client IP, then 429. Constant-time comparisons.
- **Browser boundary.** Everything under `/api/ui/` except `POST /api/ui/login` needs a session. Every state-changing request, login included, must carry an `Origin` equal to `public_url`'s origin or to `scheme://Host` of the request, and `Content-Type: application/json`; otherwise 403. Responses carry `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and a CSP of `default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:`. The UI writes all dynamic text with `textContent` and only links to `https://github.com/…` URLs. Runner, branch, workflow and job names are attacker-influenced strings.
- **Enrollment.** Join token: `asj_` + 32 random bytes (base32), stored as SHA-256 with expiry (default 1 h) and uses (default 1). Enroll is one transaction: check expiry and uses, decrement, create machine and credential. The agent credential is `asa_` + 32 random bytes, stored as SHA-256 server-side and in `agent.json` (`0600`) on the machine. The token is read from `AGENTSMITH_JOIN_TOKEN` or stdin (`-`); passing it as an argument works but is discouraged. The pasted one-line command puts a single-use, one-hour token in shell history; the installer also accepts no token and then prompts for it on the terminal without echo. Responses that carry tokens set `Cache-Control: no-store`. A join token with a runner spec is single-use and lasts at most 1 hour: creating one with other uses or TTL is refused with 400, and enroll refuses a stored one that exceeds those limits with 403.
- **Agent credential = heartbeat only.** It authenticates heartbeats for its own machine (the machine id comes from the credential, never from the body). It cannot read dashboard data and cannot mint GitHub tokens. Revoking a machine in the UI deletes the credential; the agent then gets 401 and stops sending.
- **Runner provisioning.** A registration token is minted only (a) at enroll time, when the admin created the join token with a runner spec, for exactly that repo, and (b) by the operator on their own (`--token -`). The repo must be on the watch list. The token is handed to `config.sh` through the environment and is never logged, stored or shown.
- **GitHub token.** Lives only in the server's SQLite `secrets` table (`0600` file in a `0700` dir). No API returns it; Settings shows only "configured". A fine-grained PAT has one repository selection and one permission set, so least privilege needs two tokens: the poll token (`Actions: read` on the watched repos, plus `Administration: read` if you want runner labels) and an optional provision token (`Administration: write` on only the repos where the server may register runners). Registration tokens are minted with the provision token, falling back to the poll token.
- **Connect GitHub (device flow).** See §4.1. The app connection is read-only; the provision PAT stays the only way to register runners, and the pasted poll PAT stays as a fallback.
- **Process isolation.** Run the server under an OS account that no CI job runs as; otherwise a job can read the database. The agent and its managed runners share an account, so treat them as one trust domain: a job there can read and rewrite `agent.json`, replace runner files and interfere with sibling runners on that account. What it gains from Agent Smith is bounded to forged heartbeats for that one machine. Keep that account without sudo, and keep the server's credentials, binary and service files unwritable by any account that runs jobs.
- **Input bounds.** Heartbeat body ≤ 256 KiB, ≤ 120 samples, ≤ 128 runners, strings ≤ 256 bytes, samples more than 5 min in the future or older than 7 days are dropped, the rest keep their own time. Liveness uses server receipt time. A runner snapshot whose `sent_at` is older than the stored one is ignored. Samples dedupe on `(machine_id, t)`. Other JSON bodies ≤ 64 KiB.
- **Logs.** No request bodies, no `Authorization` header, no subprocess environment. A redactor masks `asj_…`, `asa_…`, `gh[pousr]_…`, `github_pat_…`. GitHub registration tokens have no recognisable prefix, so they are never passed to a logger at all.
- **Known limits (README).** A self-hosted runner executes whatever a workflow says, as the runner's OS user. Do not attach runners to public repos that run fork PRs. The served `/install.sh` and `/dl/*` are unauthenticated and trust the same channel as the dashboard.

### 4.1 Connect GitHub (GitHub App, device flow)

Goal: the admin clicks **Connect GitHub**, types a short code at `https://github.com/login/device`, approves, confirms the GitHub account shown, then ticks the repos to watch from a list. No token pasting and no callback URL, so it works for a dashboard on a private address. Non-loopback plain HTTP stays limited to an approved encrypted overlay (§4).

**What the app may do.** The shared app is read-only: repository permissions Actions: read, Administration: read (runner inventory), Metadata: read. It never registers runners. Registering managed runners keeps using the provision PAT (or `runner add --token -`). So connecting GitHub never widens what Agent Smith can change on GitHub.

**Why a GitHub App and the device flow.** A GitHub App user access token can do only what both the app and the user can do. For private repos and any write, that is further limited to the repos where the app is installed (a user token also reads public resources). An OAuth app would need the broad `repo` scope. The device flow needs only the app's client ID. The code request, the token exchange and the refresh of a device-flow token all work without a client secret. So no secret ships in the binary, and GitHub never needs to reach the dashboard.

**The shared app and its trust.** A public GitHub App "Agent Smith", owned by the project's org.
- **Settings:**
  - Device flow enabled, and user-to-server token expiration on (8 h access token, 6-month refresh token).
  - No webhook (Active off), no callback or setup URL, and OAuth during installation off.
  - Installable by any account.
  - No private key is ever generated for it.
- **Trust:** whoever owns an app registration can, by creating a private key, act as any of its installations within the granted read permissions. The install screen and README say so. They also recommend choosing "Only select repositories" at install, and point orgs that do not accept that trust to bring their own app.
- **Bring your own app:** `server.json` keys `github_app_client_id` and `github_app_slug` (flag `server init --github-app-client-id … --github-app-slug …`) override the built-in defaults. They must be set together, and the slug must be a single path segment (`[a-z0-9][a-z0-9-]*`). A stored connection records the client ID it was made with and is not used under a different one (state `reconnect_needed`, reason `client_id_changed`).
- **Built-in defaults:** compile-time constants. While the shared app is not registered they are empty, which means "not configured": Settings shows that state and the pasted tokens.

**Flow.**
1. **Start.** Settings → **Connect GitHub** sends `POST /api/ui/github/device` (session and browser-write rules apply).
   - The server POSTs form-encoded `client_id` and `scope=offline_access` to `https://github.com/login/device/code` and asks for JSON.
   - It returns `{user_code, verification_uri, expires_at, interval_s}` under `Cache-Control: no-store`, to the initiating session only.
   - The `device_code` stays in server memory, bound to that session and to a flow generation. Nothing is persisted.
   - There is one pending flow at a time: a second start answers 409. At most 5 starts per 10 minutes, then 429 with `Retry-After`.
2. **Show the code.**
   - The UI shows:
     - the code, selectable and copyable only on a click;
     - the fixed destination `https://github.com/login/device`;
     - the expected app and owner;
     - the expiry;
     - a Cancel button.
   - The code is never put in a URL or prefilled.
   - One warning line: "Enter only a code you just requested here. Never enter a code someone sends you."
   - `GET /api/ui/github/device` returns local status only (pending, awaiting-confirmation with the verified identity, denied, expired, cancelled, error). Reads never start or advance anything. `DELETE /api/ui/github/device` cancels the initiating session's flow and is idempotent.
3. **Exchange (server-side).**
   - The server polls `https://github.com/login/oauth/access_token` with form-encoded `client_id`, `device_code` and `grant_type=urn:ietf:params:oauth:grant-type:device_code`, asking for JSON.
   - It honours `interval`, and `slow_down` (add 5 s). `authorization_pending` means keep waiting. `expired_token`, `access_denied`, `incorrect_client_credentials`, `incorrect_device_code` and `device_flow_disabled` end the flow with a fixed local error code.
   - The response must contain an access token, a refresh token and both expiries. Otherwise the flow fails with a fixed local error code.
   - The token pair is staged in memory and the server calls `GET https://api.github.com/user` with it. It then shows the verified login and numeric user id to the initiating session.
4. **Confirm.**
   - `POST /api/ui/github/device/confirm` re-checks the live session and the flow generation. Only then does it publish, in one write, the token pair, both expiries, the client ID, the verified GitHub user id and login, and a new connection id and token version. The previous connection stays active until this moment.
   - Denial, cancel, timeout, logout or session expiry, disconnect or a restart discards the staged pair.
5. **Repos.**
   - `GET /api/ui/github/repos` pages through `GET /user/installations` and `GET /user/installations/{id}/repositories` on `api.github.com`, deduplicates, and caps total work.
   - It returns only `{id, full_name, private, installation_id}` per repo, never upstream JSON, under `no-store`.
   - Errors are distinct: a real empty result, an incomplete page, SSO or permission errors, suspension and rate limiting. On a discovery failure the current watch list is kept.
   - No installations: one line plus **Install on GitHub** (`https://github.com/apps/<slug>/installations/new`) and a Retry.
   - The admin ticks repos. Saving goes through the existing settings write with the existing name and 50-repo limits. In app mode, additions must be among the connection's discovered repos. GitHub remains authoritative at use time.
6. **Using and refreshing the token.**
   - **One credential provider** serves polling, repo discovery and runner inventory.
   - **Requests carry a version:** every request records the connection id and token version it used.
   - **Before expiry, or on a 401:** under a single refresh lock the provider reloads the current version. If a newer one exists it uses it. Otherwise it refreshes once at `https://github.com/login/oauth/access_token` with `client_id`, `grant_type=refresh_token` and `refresh_token`.
   - **Committing the new pair:** the new pair and both expiries are committed only if the connection id and version are unchanged. GitHub invalidates both old tokens on a successful refresh.
   - **Retries:** a request rejected with 401 is retried at most once.
   - **Fencing:** a late refresh, status write or error after a disconnect or reconnect is dropped and cannot recreate a deleted connection.
   - **Refresh failures:** a refresh token rejected before its expiry puts the connection in "reconnect needed" and stops calls until the admin reconnects. The message names both causes: the grant was revoked or the token stolen, or the server stopped between GitHub's refresh and saving the new pair.
   - **What does not trigger a refresh:** a 403 permission denial affects that call only, and a rate limit pauses the budget. Neither causes a refresh.
   - **Budget key:** the request budget is keyed by the GitHub user id, not by the token, so rotation does not reset throttling. It is shared by discovery and polling.
7. **Credentials.**
   - **Polling and runner inventory:** use the app connection when one exists, otherwise the poll PAT.
   - **Registration tokens:** minted only with the provision PAT (or operator `--token -`), never with the app token or the poll PAT once an app connection exists. A denial is never retried with another credential.
   - **Settings view:** shows the effective source for each operation.
   - **Disconnect:** `DELETE /api/ui/github/connection` deletes this dashboard's app credentials and identity, fences pending work, and shows which PATs would take effect. It says that local deletion does not revoke the grant on GitHub. It links to GitHub → Settings → Applications → Authorized GitHub Apps (revoke for this user) and to Installed GitHub Apps (suspend or uninstall the installation).

**Security rules.**
- **Endpoints:** fixed HTTPS endpoints only (`github.com`, `api.github.com`), verified TLS, no redirects, request deadlines and bounded response bodies. Credentials go only to the endpoint that needs them.
- **Where secrets may not appear:** tokens, the device code and the user code never appear in URLs, logs, upstream error text, generic status records or browser storage. Failures map to fixed local codes. The prefix redactor (`ghu_`, `ghr_`, …) stays as a backstop only.
- **Storage:** the app credential record is one row in the `secrets` table, under the same file and backup rules as the PAT.
- **Who can act:** every GitHub endpoint needs the admin session. Every write needs the browser-write rules.
- **Demo mode:** `server run --demo` disables Connect GitHub, repo discovery and the pasted tokens. Its password is public, so the GitHub endpoints answer 403 there.
- **Host check:** the dashboard rejects requests whose Host is not the `public_url` host and port, the listen address and port, or the literal loopback names `localhost`, `127.0.0.1` and `[::1]` with the listen port (compared as strings, never looked up in DNS) (issue #13). A Host without a port matches an allowed name whose port is 80 or 443. Ports compare as numbers. IP literals compare in canonical form (an expanded IPv6 address equals its compressed form; an IPv4-mapped IPv6 address equals the IPv4 address); a zone never matches; `public_url` is stored with the canonical IP and port. Host names compare exactly, case-insensitive. Forwarded headers are ignored. It applies to every request, agent API and installer included (agents use `public_url`). A rejected request gets 421 `forbidden`. This ships with this feature.

**API.** §5.2 and `internal/api` define the device start, status, cancel and confirm calls, the repo list and the disconnect, with the codes:
- 401: no session.
- 403: rejected browser write.
- 409: a flow is already pending.
- 429 with `Retry-After`: the start limit is reached.
- Terminal flow states and their expiries.
Settings and `GitHubStatus` expose only the sanitized identity, the effective sources and the connection state.

**Tests.** A fake GitHub server covers:
- concurrent 401s;
- a disconnect or reconnect during a refresh or an authorization;
- an expiry or a logout before confirm;
- `slow_down`;
- missing refresh fields;
- paginated discovery with a failed page;
- budget continuity across rotation.

**Later (not built): more people, and GitHub as a sign-in option.**
- **Accounts:** no usernames, passwords or email invites (a self-hosted box usually has no mail server, and they widen the attack surface). The single admin password login stays, and is also the break-glass path (works offline and when github.com is down, and can be reset from the CLI).
- **Viewers:** an optional "Sign in with GitHub" for extra people, read-only. Admin actions stay password-only.
- **Mechanism:** the web authorization flow with PKCE on an identity-only app that each operator registers (no repository permissions), not the device flow. Device-flow sign-in can be phished in reverse: whoever starts it gets the session. The browser redirect never needs GitHub to reach the dashboard.
- **Who may sign in:** an allow-list of immutable GitHub user, org and team ids (shown as names), set by the admin from the CLI or a password session. Never "first to sign in becomes admin". Org and team checks need a members-read permission on that app.
- **Sessions:** short sessions with a fixed end. Membership is rechecked on each sign-in, and any unclear check denies. GitHub tokens are discarded after the identity check and never stored.
- **Prerequisites:** the Host check (#13), an audit log, and rate limits on the new pre-login endpoint. Worth building only when several people need to view the dashboard.

## 5. API contract

The Go types in `internal/api/types.go` are the contract. Every endpoint below returns exactly the named type as JSON. Rules:

- Times: RFC 3339 UTC strings. Durations: seconds as numbers, suffix `_s`. Bytes: integers. Percentages: 0–100 numbers, suffix `_pct`.
- Machine ids are strings. GitHub ids (run, job, runner) are JSON integers.
- Unknown or not-yet-observed values are `null` or omitted, never `0` or `""` standing in for "unknown".
- Lists are `{ "items": [...], "next_cursor": "…" }`; `next_cursor` is absent on the last page.
- Errors are `{ "error": { "code": "snake_case", "message": "human text" } }` with a fitting status (400 `bad_request`, 401 `unauthorized`, 403 `forbidden`, 404 `not_found`, 429 `rate_limited`, 500 `internal`).
- `window` query values: `1h`, `24h`, `7d`, `14d`, `30d`.

### 5.1 Agent API

| Method | Path | Auth | Request → Response |
|---|---|---|---|
| POST | `/api/agent/v1/enroll` | join token in body | `EnrollRequest` → `EnrollResponse` |
| POST | `/api/agent/v1/heartbeat` | `Authorization: Bearer asa_…` | `Heartbeat` → `HeartbeatResponse` |

Enroll answers 502 `bad_gateway` with a fixed message when a runner spec is attached and GitHub refuses to mint the registration token; the join token is not consumed, so the agent can retry.

`Heartbeat.runners` is a full snapshot when `runners_ok` is true; the server replaces that machine's runner set. When false (discovery failed) the server keeps what it had.

### 5.2 UI API (session cookie)

| Method | Path | Response |
|---|---|---|
| POST | `/api/ui/login` body `LoginRequest` | `Me` |
| POST | `/api/ui/logout` | 204 |
| GET | `/api/ui/me` | `Me` (401 when logged out) |
| GET | `/api/ui/overview?window=` | `Overview` |
| GET | `/api/ui/machines` | `List[Machine]` (each with 24 h hourly sparklines, below) |
| GET | `/api/ui/machines/{id}?window=` | `MachineDetail` |
| PATCH | `/api/ui/machines/{id}` body `MachinePatch` | `Machine` |
| POST | `/api/ui/machines/{id}/revoke` | 204 |
| GET | `/api/ui/jobs?window=&repo=&workflow=&name=&machine=&ran_on=&status=&conclusion=&branch=&limit=&cursor=` | `List[Job]` (newest first by `created_at`, then id; `window` filters on `created_at`, default 30d; `machine` is a machine id; `name` and `branch` are exact) |
| GET | `/api/ui/repos?window=` | `List[RepoRollup]` (repo → workflows → jobs) |
| GET | `/api/ui/benchmarks?repo=&workflow=&window=` | `Benchmarks` (empty repo/workflow → the busiest pair) |
| GET | `/api/ui/capacity?window=` | `Capacity` |
| GET / PUT | `/api/ui/settings` | `Settings` (unknown fields in a PUT body are ignored) |
| PUT / DELETE | `/api/ui/settings/github-token?kind=poll\|provision` body `SetTokenRequest` | 204 |
| POST | `/api/ui/join-tokens` body `JoinTokenRequest` | `JoinTokenResponse` |
| POST / GET / DELETE | `/api/ui/github/device` | start a device flow (`GitHubDeviceStart`, `no-store`), read its status (`GitHubDeviceStatus`, `no-store`), cancel (204, idempotent); 400 when no app is configured, 409 `conflict` when a flow is pending, 429 with `Retry-After` past the start limit, 502 `bad_gateway` when GitHub refuses to start |
| POST | `/api/ui/github/device/confirm` body `GitHubDeviceConfirm` (`flow_id`) | activate the staged connection after the admin confirms the account (`GitHubConnection`); 409 `conflict` when nothing is awaiting confirmation for this session, or when `flow_id` is missing or is not the staged flow's (nothing is persisted) |
| GET | `/api/ui/github/repos` | `GitHubRepoList`: `items` of `GitHubRepo` (`id`, `full_name`, `private`, `installation_id`), `incomplete`, `error` (`no_installations`, `incomplete`, `sso_required`, `forbidden`, `suspended`, `rate_limited`, `reconnect_needed`, `not_connected`, `unavailable`) and `install_url`; `no-store` |
| GET / DELETE | `/api/ui/github/connection` | `GitHubConnection` (state, reason, login, numeric user id, client id, app slug, effective `sources`) / disconnect (204) |

Every `/api/ui/github/` call needs a session (401) and, for writes, the browser-write rules (403). Under `--demo` they all answer 403, and so do `PUT`/`DELETE /api/ui/settings/github-token`. `Settings.github_app` is the same `GitHubConnection` (state `demo_disabled` in demo mode, `not_configured` without a client ID). `GitHubStatus` adds `source` (`app` or `poll_token`) and `connection` (the app connection state when one exists). Device states: `none`, `other_session`, `pending`, `awaiting_confirmation` (with `login`, `user_id` and an opaque 128-bit `flow_id` that confirm must send back), `connected`, `denied`, `expired`, `cancelled`, `error` (with a fixed `error` code). In app mode, `PUT /api/ui/settings` refuses (400) watch-list additions that the connection's last complete repo listing did not contain (a failed or incomplete listing keeps the previous one). The Host check compares ports as numbers, and `public_url` is stored with a canonical port.

`Machine` sparklines: `spark_t` lists the start of each clock hour in the last 24 h that has samples, oldest first; `cpu_spark`, `mem_spark` and `disk_spark` hold that hour's average CPU %, memory % (of `host.mem_total`) and disk % (used ÷ total per sample), index for index. Hours without samples are left out of all four arrays, so the series have no nulls; the UI places points by `spark_t` and leaves gaps. They are built in one pass over the machine's samples. `mem_spark` is `[]` when `host.mem_total` is unknown, and `disk_spark` is `[]` when any sample in the window lacks a disk total.

### 5.3 Unauthenticated

`GET /healthz` → `ok`. `GET /install.sh` → the installer with `AGENTSMITH_BASE_URL` preset to `<public_url>/dl`. `GET /dl/{name}` → a file from `<data-dir>/dist/` whose name matches `agentsmith-(darwin|linux)-(amd64|arm64)`, `checksums.txt` or `install.sh` (the raw installer, so `checksums.txt` and the files it lists can be verified from one place). Files must be regular files inside `dist/`; symlinks are refused. Everything else that is not `/api/` serves the embedded UI (the login page needs no session; it holds no data).

### 5.4 Version handshake and release info (designed, not built)

§9.1 defines these; none is in `internal/api` yet:

- Agent API: `protocol_version` in `EnrollRequest` and `Heartbeat`, `server` (`ServerInfo`) in both responses, and the 426 `upgrade_required` reply (`UpgradeRequired`).
- UI API: `Machine.agent`, `Overview.agents` and `GET /api/ui/release` → `Release`.
- Unauthenticated: `GET /dl/manifest.json`.

## 6. Metric definitions

- **Machine online:** a heartbeat received in the last 30 s. **Busy:** online and at least one runner busy. **Offline:** otherwise. Revoked machines are hidden from counts.
- **Runner online:** its listener process exists at the last heartbeat of an online machine.
- **Utilization % (window):** busy runner-seconds ÷ online runner-seconds, both from the same samples (`runners_busy`, `runners_online`, each sample worth the gap to the previous one, capped at 30 s; samples with null counts are skipped). Fleet-wide and per machine. `coverage_pct` = observed machine-seconds ÷ (window × machines), so one chatty host cannot hide gaps on another. Samples are kept 7 days: sample-based numbers (utilization, runner-minutes available, peak hour) use at most the last 7 days, and the response echoes the effective window.
- **Queue time:** `started_at − created_at`, only for jobs that started, both timestamps present, and not negative. It is the wait between GitHub creating the job and a runner picking it up; the UI says so. p50 and p95, overall and per label set.
- **Duration:** `completed_at − started_at` for completed jobs. Running jobs show elapsed time separately and stay out of percentiles. Skipped jobs are excluded everywhere.
- **Success %:** `success ÷ (success + failure + timed_out)`; cancelled is left out.
- **Benchmark:** for one (repo, workflow, job name), per machine: `n` = successful jobs with a valid duration, p50 and p90 over those, and success % over all of that machine's success + failure + timed_out jobs. Machines with n < 3 are left out. Cells are keyed by machine id. `ratio` = p50 ÷ the lowest p50. The page states the caveat: different commits and cache states, so compare medians over many runs.
- **Capacity (estimate, labelled as one).** Per pool (machines grouped by OS) and fleet-wide, over the window:
  - `merges_per_day_observed` = distinct `head_sha` of `push` runs on each watched repo's default branch, per day. It is a proxy (a direct push counts too) and the same fleet-wide count is used for every pool.
  - `runner_minutes_per_merge` = that pool's fleet job minutes ÷ merges (so PR runs before the merge are counted in).
  - `runner_minutes_per_day_available` = average online runners × 1,440.
  - `load_pct` at the target merges/day (setting; default = observed) = 100 × target × minutes per merge ÷ available.
  - `headroom_merges_per_day` = merges/day beyond the target before load reaches 70% (negative when already past it).
  - `peak_hour_utilization_pct` = the busiest hour's utilization.
  - `wall_p95_s` = p95 wall time of the busiest PR-triggered workflow, measured per attempt from job rows: latest `completed_at` − earliest `created_at` among the jobs of one (run, attempt), attempts with all jobs completed. It is wall time, not a dependency critical path.
  - Hints, as plain sentences, fire when: load > 70%, peak hour > 85%, queue p95 > 120 s, workflow wall time p95 > 600 s, a pool has one machine, or hosted/other minutes > 0.
- **Hosted and other minutes:** job minutes in the window with `ran_on` = `hosted` or `other`: work that ran outside the fleet, on GitHub-hosted runners or on runners no agent reports.

## 7. Dashboard

Dark, dense, numbers in a monospace face with tabular figures. The sidebar has a light / dark / system theme switch (system, the default, follows the OS; the choice is remembered in the browser). Icons are a vendored subset of Lucide (ISC), drawn inline with `currentColor`; machines show a neutral platform glyph (not a vendor logo) beside their OS. Neutral greys, one accent variable, status colours as variables (pass, fail, running, queued, warn, offline); every status also has a shape or a word, never colour alone. Left nav: Overview · Machines · Jobs · Repos · Benchmarks · Capacity · Settings.

1. **Overview:** cards (machines online/busy, runners busy/online, jobs in window with success %, utilization %, queue p50/p95, job minutes that ran outside the fleet on hosted/other runners); busy vs online runners over time; running now; last 20 jobs; GitHub poll status.
2. **Machines:** table (name, OS/arch, status with "last seen" for offline machines, busy of online runners, CPU, RAM and disk each as a 24 h sparkline on a shared 0–100% scale plus the current %, 24 h utilization). Hovering or focusing a sparkline shows the hour and its value; an hour-less series draws only the baseline. Offline rows show last-known values muted and no current runner counts. **Machine detail:** H1 with status; tiles for CPU, memory, disk and busy runners ("Now", or one timestamped "Last reported" snapshot when offline); CPU, memory, load and average-busy-runner charts with their latest value (1 h / 24 h / 7 d; one empty row when the window has no samples); runners (name, status, managed or read-only, labels; scope, GitHub status, version and directory id behind an info button); recent jobs. A Manage menu holds Rename, Host details and Disconnect (revoke, confirmed in a dialog with Cancel).
3. **Jobs:** filterable, paginated table (job, repo, workflow, branch, ran on, queue, duration, result, started) linking to GitHub.
4. **Repos:** repo → workflow → job drill-down with runs, success %, p50/p95, minutes, queue p95, machine split.
5. **Benchmarks:** repo and workflow pickers; job × machine matrix of p50, fastest marked, ratio.
6. **Capacity:** the model in sentences and numbers, per pool, with hints.
7. **Settings:** GitHub panel (Connect GitHub, the device code panel, confirm account, connected-as, effective sources, repo checklist, Disconnect with the revoke and uninstall links; the write-only tokens under "Use a token instead"), watched repos, merges/day target, Add machine (join token with optional runner spec; command shown once).
8. **Login.** Empty states say what to do next (no machines → the add-machine command; no token → where to paste it).

Designed, not built (§9.1): each machine's agent version with a "behind server" or "ahead of server" marker, an "Upgrade required" state, and the upgrade command.

The UI also runs with `?mock=1`, which swaps the API client for in-browser generated data matching `internal/api`, so it can be developed and shown before the server exists. `agentsmith server --demo` runs the real server on an in-memory database seeded with fake machines and jobs.

## 8. CLI

```
agentsmith server init [--tailscale | --listen ADDR] [--public-url URL] [--tls-cert F --tls-key F] [--insecure-http] [--github-app-client-id ID --github-app-slug SLUG] [--force] [--data-dir DIR]
agentsmith server [run] [--data-dir DIR] [--listen ADDR] [--tls-cert F --tls-key F] [--insecure-http] [--demo]
agentsmith server passwd | token create [--ttl 1h] [--uses 1] [--runner-repo o/r --runner-labels a,b --runner-count N --no-default-labels]
agentsmith server github set-token [--provision]   # stdin
agentsmith server watch add|remove|list [owner/repo]
agentsmith join <server-url> [<join-token>|-] [--allow-http] [--name NAME]
agentsmith agent [run]
agentsmith runner list | add … | remove NAME | observe ROOT --name NAME [--repo o/r] [--id N]
agentsmith service install|uninstall|status server|agent [--user USER]
agentsmith status
agentsmith version
```

**Services.** As root: macOS LaunchDaemon `dev.agentsmith.<role>` with `UserName` (from `--user`, default `SUDO_USER`), `KeepAlive`, `AbandonProcessGroup` (so managed runners survive an agent restart); Linux systemd unit `agentsmith-<role>.service` with `User=`, `Restart=always`, `KillMode=process`. Not root: macOS LaunchAgent in `~/Library/LaunchAgents`; Linux `systemctl --user` unit plus a note about `loginctl enable-linger`. Logs go to `<home>/logs/<role>.log` on macOS and the journal on Linux.

**Designed, not built (§9.1):** `agentsmith upgrade`, `agentsmith join --check` and `--re-enroll`, and `install.sh --upgrade URL`.

## 9. Distribution

- **`scripts/install.sh`** (POSIX sh): detect OS/arch, download `agentsmith-<os>-<arch>` and `checksums.txt` from `AGENTSMITH_BASE_URL` (default: the GitHub release download URL; the server presets its own `/dl`), verify SHA-256, install to `/usr/local/bin` (sudo when needed) or `~/.local/bin`. With `--join URL`: run `agentsmith join` (token from `AGENTSMITH_JOIN_TOKEN`), then install the agent service (system service when `sudo -n true` works, else a user service). Managed runners refuse to run as root, so on a machine where you are root, join as an ordinary user or create one first.
- **`make dist`** cross-compiles the four binaries plus `checksums.txt` into `dist/`; copying that directory into the server's data dir is what makes `/dl` work.
- **GoReleaser** (`.goreleaser.yaml`): the same four binaries, tarballs, checksums, `.deb`/`.rpm` through nfpm, and a Homebrew formula for a tap repo (publishing switched on when the repo goes public). A release workflow runs on tags.

### 9.1 Version drift and agent upgrade

Status: designed, not built (issue #77). Until it ships, "Version drift" in `docs/how-it-works.md` says what the code does. Agent Smith's own upgrades need no drain (#78): nothing in this section stops, restarts or reconfigures a runner.

#### Versions

- **Build version** (`api.Version`): the `git describe` string stamped at build time. Used for display, the drift marker and the downgrade rule.
- **Protocol version** (`api.ProtocolVersion`, an integer): the agent API wire format. It goes up by one only when one side would misread the other: a field removed or renamed, a meaning or unit changed, a field made required, a new reply the peer must act on. A new optional field whose absence has a defined meaning is not a bump.
- **Numbering:** agents built before this design send no `protocol_version`. That is **legacy** and counts as protocol 1. This design is protocol 2: protocol 1 plus the handshake below, with no other wire change.
- **Window:** a server at protocol S accepts agents at S and S − 1 and refuses every other value. An agent speaks only its own protocol; only the server reads two generations.
  - Legacy agents work against a protocol-2 server. The first server at protocol 3 refuses them.
  - An agent above S is outside the window too: the server cannot read it.
- **Ordering build versions** (new package `internal/version`; `internal/api` stays types only):
  - Ordered form: `v<major>.<minor>.<patch>`, then optionally `-<n>-g<hex>` (n commits past the tag), then optionally `-dirty`. The leading `v` is optional.
  - Compare `(major, minor, patch, n)`; higher is newer. Equal tuples are `same` when the strings are identical, otherwise `different`.
  - Any other string (a bare commit, `0.0.0-dev`, a pre-release tag, a snapshot) is `unknown`: never called newer or older.

#### Heartbeat and enroll additions (version handshake)

Kept apart from the drain fields of #78: the two sets share no key and neither reads the other.

- **Request:** `Heartbeat` and `EnrollRequest` gain a top-level integer `protocol_version`. Absent or 0 means legacy (1).
- **Response:** `HeartbeatResponse` and `EnrollResponse` gain `server`, a `ServerInfo`: `version` (the server's build version), `protocol_version` (S) and `protocol_min` (S − 1). A reply without `server` comes from a legacy server, which checks nothing: an agent above protocol 2 treats such a reply as `agent_too_new`.
- **`server` is information only.** The agent logs it and shows it in `agentsmith status`. Nothing in any server reply makes an agent download, replace or run anything.
- **Outside the window:** 426 with the fixed body `UpgradeRequired`, a superset of the error envelope:
  ```json
  { "error": { "code": "upgrade_required", "message": "…" },
    "reason": "agent_too_old",
    "server": { "version": "v0.4.0", "protocol_version": 3, "protocol_min": 2 } }
  ```
  - `reason` is `agent_too_old` (below `protocol_min`) or `agent_too_new` (above `protocol_version`).
  - The message is a fixed template filled with integers and the server's own version. Nothing the agent sent is echoed.
- **Two rules that never change across protocols:** the request body is a JSON object with a top-level integer `protocol_version`, and the out-of-window reply is this 426 body.
- **Order of checks:**
  - Heartbeat: credential (401), body size and JSON (400), window (426), then today's validation. The server reads `protocol_version` and `host.agent_version` before anything else in the body, so a body it cannot otherwise parse still gets the 426.
  - Enroll: join token (401), window (426), then the rest. A 426 does not consume the join token and creates no machine.

**While a machine is refused**

| | What happens |
|---|---|
| Runners, on the machine | Nothing changes. The agent keeps its 10 s tick: discovery, sampling, and the keeper for managed runners. Observed runners stay untouched. Jobs keep running and new ones are picked up. |
| Agent | Logs one line on entering the state: reason, server version and window, its own version and protocol, and the command to run. It logs again only when the reason or server version changes, and once when heartbeats are accepted again. It then sends one heartbeat every 5 minutes instead of every 10 s, so a server upgrade or rollback clears the state without a restart. Samples queue as usual (max 60). It never upgrades itself. |
| Legacy agent | Knows nothing of 426: it logs "heartbeat failed" every tick and retries every 10 s. That cannot be changed after the fact. |
| Server stores | Only `agent_version`, `protocol_version`, the reason, when the refusals began and when the last one was. |
| Server ignores | Samples, the runner snapshot, the other host facts, `last_seen_at`. |
| Server keeps | The machine, its credential (a refusal is not a revoke), its history, and its runner rows as last accepted, so GitHub jobs are still attributed to it by runner id. |
| Dashboard | `status` stays `offline` (no accepted heartbeat, §6) and `agent.rejected` is set; the row reads "Upgrade required", not "Offline". Its time is unobserved, so it lowers `coverage_pct` and counts as no capacity. |
| Recovery | The first accepted heartbeat clears the refusal and carries the queued samples (the last 10 minutes at most). Earlier time stays a gap. |

A 401 still means revoked and is handled as today.

**Storage.** `machines` gains `protocol_version`, `rejected_reason`, `rejected_since` and `rejected_last_at`, in one migration. The schema is otherwise frozen, so this needs the lead's go-ahead and a migration number that does not collide with #78's.

**Agent state file.** `<home>/agent.state` (JSON, `0600`, written by temp file and rename): pid, build version, protocol, start time, and the server state (`ok`, `unreachable`, `upgrade_required` with its reason and the server version, `revoked`) with the time it began. Written at start, before the first heartbeat, and on each change of server state. `agentsmith status` prints it; `agentsmith upgrade` reads it to confirm a restart.

#### Dashboard

- **API:**
  - `Machine` gains `agent`: `version` (same as `host.agent_version`), `protocol_version` (1 for legacy), `drift` (`current` | `behind` | `ahead` | `different` | `unknown`, the server's comparison of the two build versions) and `rejected` (`reason`, `since`, `last_at`; present only while the latest heartbeat attempt was refused).
  - `Overview` gains `agents`: counts of `behind`, `ahead` and `rejected` machines (revoked ones left out).
  - `GET /api/ui/release` → `Release`: `version`, `protocol_version`, `protocol_min`, `dist` (below) and `upgrade_command` (empty unless `dist` is `current`).
- **Machines table:** an Agent column with the version and a marker in words, never colour alone: "behind server", "ahead of server", "different build". No marker when current. A refused machine shows "Upgrade required" as its status.
- **Above the table,** only when something is off: "2 of 5 agents are behind this server (v0.4.0)" with the upgrade command and a copy button.
- **Machine detail:** the Agent row shows version, protocol and marker. A refused machine shows the reason in one line, when it began, the last attempt and the command.
- **Overview:** one hint line when any agent is behind or refused.
- **The command** is the installer line, because it also works on agents that predate `agentsmith upgrade`:
  `curl -fsSL <public-url>/install.sh | sh -s -- --upgrade <public-url>` (plus `--allow-http` on a plain-HTTP dashboard). It carries no token.
- **`dist` not `current`:** in place of the command, one line says why agents cannot upgrade from this server and what to copy where.

#### What `/dl` offers

`GET /dl/manifest.json` (no auth; generated by the server, never a file in `dist/`):

```json
{ "version": "v0.4.0", "protocol_version": 3, "protocol_min": 2, "dist": "current",
  "files": [ { "name": "agentsmith-linux-amd64", "sha256": "…", "size": 12345678 } ] }
```

- **`dist` states:**
  - `missing`: no `dist/` or no `checksums.txt`.
  - `inconsistent`: a binary in `dist/` does not hash to its `checksums.txt` entry, or the server's own OS/arch has no entry.
  - `stale`: consistent, but the entry for the server's own OS/arch is not the SHA-256 of the running server executable.
  - `current`: consistent, and that entry equals the SHA-256 of the running server executable.
- **How it is computed:** the server hashes its own executable once at start. It hashes the binaries in `dist/` at start and again when a file's size, mtime or inode changes (checked at most once a minute). `checksums.txt` is parsed by the installer's rule: exactly one 64-hex entry per name.
- **`files`** is filled only when `current`, and lists only the binaries that hash to their entry.
- **Why `current` means "the server's own build":** one `make dist` or one release writes the four binaries and `checksums.txt` together. When the entry for the server's own target equals the running executable, `dist/` is that same build, and the same `checksums.txt` covers the other targets. This catches a `dist/` nobody refreshed after a server upgrade. It is no defence against someone who can write `dist/` (see Security).
- **Consequence:** install the server binary from the same `dist/` you serve. A server built apart from its `dist/` shows `stale`, and agents cannot upgrade from it.
- `GET /dl/{name}` and `GET /install.sh` are unchanged.

#### `agentsmith upgrade`

```
agentsmith upgrade [--server URL [--allow-http]] [--check] [--allow-downgrade] [--sha256 HEX] [--binary PATH] [--user USER]
agentsmith upgrade --rollback [--binary PATH] [--user USER]
```

It makes the agent binary on this machine the server's own build, then restarts only the agent service. It never enrolls: `agent.json` is not written, so the machine id, the credential and the `managed` and `observe` lists stay as they are.

1. **Find the binary and the agent service.** A unit file gives the binary path (already symlink-resolved by `service install`), the service account and the agent home. A unit that is not in the form `service install` writes is refused.
   - *Root, with a system unit:* that unit (root-owned) gives all three. A `--binary` that names another file is refused.
   - *Root, without one:* the binary is `--binary PATH`, default the running executable; the file must be named `agentsmith`. The agent may be a user service of `--user USER` (default `SUDO_USER`): it is restarted as that user, and only when its unit names the same binary. Root never takes a path to replace from a file that another account can write.
   - *Not root:* the user unit gives all three. If a system unit exists, or the binary's directory is not writable, stop and print the `sudo` form.
   - *No unit at all:* the binary is replaced and nothing is restarted.
2. **Refuse early:**
   - The unit lacks `KillMode=process` (systemd) or `AbandonProcessGroup` (launchd): stop and print the `service install agent` fix. Every unit written so far has them.
   - The binary lives under `/usr/bin` or a Homebrew prefix: a package manager owns it, so stop and name that tool.
   - Root, and the binary or its directory is not owned by root or is writable by group or others.
3. **Pick the server.**
   - Not root: `server_url` and `allow_http` from `agent.json`.
   - Root: `--server URL` is required. `agent.json` is writable by the account that runs CI jobs, so root never takes the download address from it.
   - A `--server` that is not the server in `agent.json` is refused: upgrade follows the enrolled server. This guards against a typo; it is not a security control.
   - Transport rules are those of `join` and the heartbeat: HTTPS with a verified certificate, or plain HTTP only with `allow_http` and never through a proxy. Redirects are not followed. No `Authorization` header is sent.
4. **Read `/dl/manifest.json`** (at most 64 KiB) and decide:
   - `dist` is not `current`, or no file for this OS/arch: stop.
   - The installed file already has the manifest's SHA-256: nothing to replace. If the running agent reports another version, or none (legacy), go to step 8; otherwise print "up to date" and exit 0.
   - The server's version is `older` than the installed binary's, or the two cannot be ordered (`different`, `unknown`): stop, unless `--allow-downgrade`.
   - `--sha256 HEX`: the manifest's digest for this file must equal it, else stop. This is the out-of-band check (the release's `checksums.txt`, read somewhere else).
   - `--check` prints the decision and stops here.
5. **Stage.** Create `.agentsmith-upgrade-<random>` in the binary's own directory with `O_EXCL|O_NOFOLLOW`, mode `0600`. Download `/dl/agentsmith-<os>-<arch>` into it, stopping at the manifest's `size` (at most 256 MiB); a shorter or longer body fails. Fsync. If the running `upgrade` executable itself has the manifest's SHA-256 (the installer runs the fresh binary), copy it and skip the download.
6. **Verify.** The staged file's SHA-256 must equal the manifest's; only then is it made executable. Then run `<staged> version`, as the service account when root, and require the manifest's version. Any failure deletes the staged file and changes nothing.
7. **Replace atomically.** One upgrade at a time (an exclusive lock on the directory). Make `agentsmith.prev` a hard link to the current binary (linked under a temporary name, then renamed over any old `.prev`), set the staged file to the old binary's mode and owner (`0755`), and rename it over the binary. The path always names a complete binary. The new file is a new inode: running processes keep the old one, and macOS never sees a signed binary change under a running process.
8. **Restart only the agent service** through its manager: `systemctl [--user] restart agentsmith-agent.service`, or `launchctl kickstart -k <domain>/dev.agentsmith.agent`. The unit file is not edited. No other service is touched, so on a machine that also runs the dashboard the server keeps running.
9. **Confirm, or roll back.** Wait up to 60 s for the service to be running and for `agent.state` to show a new pid and the new version. The test is that the new agent started, not that the server accepted it, so a server outage does not undo an upgrade. If it fails: rename `agentsmith.prev` back over the binary, restart again, and exit non-zero saying which version is running.

`--rollback` swaps the binary and `agentsmith.prev` (link, rename, rename, so the path is never empty), restarts and confirms the same way. It needs no network. The downgrade rule does not apply: it is an explicit local action with a binary that ran here before. One `.prev` is kept: the binary before the last replace.

**Why runners are unaffected, with no drain**

- The binary is replaced by rename. `run.sh` wrappers, listeners and workers never execute `agentsmith`.
- The restart signals only the agent's own process (`KillMode=process`, `AbandonProcessGroup`). Each wrapper has been in its own session since it started (§3.2).
- What the keeper needs is on disk (`agentsmith.pid`: pid and start time) or read again from `ps`. The new agent recognises live wrappers and starts nothing.
- Lost with the old process: restart counters (a `failing` runner gets five new attempts, as after any agent restart) and unsent samples.
- A wrapper that dies during the restart (seconds) is started on the new agent's first tick.
- Observed runners are not touched by any step.

#### `install.sh` and `join` on an enrolled machine

- **`join` decides** (`agentsmith join --check URL [--allow-http]` prints one word and changes nothing):
  - `none`: no `agent.json`, or one without a machine id and credential.
  - `enrolled`: `agent.json` names this server and the credential is live.
  - `revoked`: `agent.json` names this server and the server answers 401.
  - `other`: `agent.json` names another server.
- **Same server:** scheme, host (case-insensitive; IPs in canonical form) and effective port are equal.
- **Live credential:** one heartbeat with no samples and `runners_ok: false`. 200 or 426 means live, 401 means revoked. Anything else is an error: stop, never guess. This stays inside what the credential can already do: like any heartbeat it updates `last_seen_at` and the host facts, and the runner set is kept. The join token is not read or sent.
- **`agentsmith join URL`** on an `enrolled` machine prints the machine id, changes nothing and exits 0. On `other` it stops. `--re-enroll` forces a new identity in both cases. `none` and `revoked` enroll as today (`managed` and `observe` are kept, as today).
- **`install.sh --upgrade URL [--allow-http]`** (new; no token): download and verify as today, then run the downloaded binary's `upgrade --server URL`. A machine that is not `enrolled` with URL is an error.
- **`install.sh --join URL`:** `none` and `revoked` behave as today. `enrolled` behaves as `--upgrade URL`: no enroll request, and the join token is never sent. The script says the token is unused and will expire, and that any runner it would have created was not created (`agentsmith runner add` does that). `other` stops unless `--re-enroll` is passed.
- **Root.** When the upgrade needs root (a system service, or a root-owned binary), the script copies the verified file into the root-owned target directory under a temporary name with `sudo install`, and root runs that copy with `--binary <dir>/agentsmith`. Root never runs the file in the user's temp directory.
- **Existing service only.** The upgrade path never runs `service install`, so it cannot add a user service beside a system one or the reverse.
- **`install.sh` with neither flag** is unchanged: it installs the binary. If an agent service exists it adds a note that the running agent keeps the old binary until restarted.

#### Server upgrade, and the order

Server first, then agents. The server reads S and S − 1, so agents on the previous protocol keep reporting after it moves. `/dl` offers only the server's own build, so `upgrade` never puts an agent ahead of its server.

1. Copy `agentsmith.db` aside. Migrations only go forward, and an older binary refuses a newer schema.
2. Get the release into one `dist/`. Install the server binary from it and copy the whole directory to `<data-dir>/dist/`.
3. Restart the server service. Agents queue samples meanwhile (10 minutes at most) and runners are unaffected.
4. At start the server logs each machine whose last reported protocol is outside the new window.
5. Upgrade agents in any order, one machine at a time or all at once. No drain.
6. Move the server across the next protocol bump only when no agent is still on S − 1. The Machines page shows who is.

| Moment | Dashboard |
|---|---|
| Server restarted, agents not yet upgraded | Agents online, each marked "behind server"; the summary line and the command. |
| An agent restarting | Nothing, or offline for a few seconds; its runners keep their state. |
| Agents done | No markers and no summary line. |
| `dist/` not refreshed | `dist` is `stale`: the line says agents cannot upgrade from this server, and no command is shown. |
| Server skipped a protocol with agents left behind | Those machines show "Upgrade required" with `agent_too_old`. The installer line fixes them. |
| Server rolled back | Agents show "ahead of server". Those above its protocol show "Upgrade required" with `agent_too_new`: `agentsmith upgrade --allow-downgrade`, or move the server forward again. |

On a machine that runs both the dashboard and an agent from one binary, step 2 already replaced the file: `agentsmith upgrade` there replaces nothing and restarts the agent service only.

#### Security

- **Trust chain for the binary.**
  - *Which server:* a URL the operator typed (the installer line, `--server`), or `agent.json` for an unprivileged run. Never `agent.json` for root.
  - *Channel:* over HTTPS the certificate authenticates the server. Over plain HTTP the only protection is the overlay (WireGuard, Tailscale): it encrypts the traffic and ties the server's address to the server's key, so no other host can read or alter the download. What is left to trust is whoever can reassign that address: the overlay's admin or control plane. Plain HTTP on any other network has no protection, which is why it needs `--allow-http` and an overlay the admin approved (§4). This is the trust the first install and every heartbeat already rest on.
  - *Checksum:* from `/dl/manifest.json`, which the server builds from `dist/checksums.txt`. It travels the same channel as the binary, so it proves nothing about who sent it. It proves the download is complete and is the file that `checksums.txt` names.
  - *So:* whoever controls the server host or its `dist/` decides what an upgrading agent runs, exactly as at install. `--sha256` is the one check that does not depend on the server.
- **What cannot start an upgrade.** The dashboard has no upload and no "upgrade" action, and `dist/` is filled only from the server's filesystem. A stolen admin session or agent credential therefore can neither start an upgrade nor change what one installs. Upgrades start on the machine, from its operator.
- **Downgrade.** `upgrade` refuses a server build that is older than the installed one, or that cannot be ordered against it, unless `--allow-downgrade`.
  - It stops a rolled-back or mislabelled server from quietly moving the fleet back to an older build.
  - The manifest's version must be what the staged binary itself reports.
  - It is not a defence against whoever controls the server or the channel: they can serve any binary under any version. It becomes one only with signed releases (below).
- **Root.**
  - Root replaces only a root-owned binary in a root-owned directory that group and others cannot write.
  - Root treats the agent home as untrusted input: it reads `agent.json` and `agent.state` without following links, as regular files of bounded size, and writes nothing there. A forged `agent.state` can at worst skip a rollback.
- **File modes.**
  - Installed binary and `agentsmith.prev`: the mode and owner of the binary they replace (`0755`).
  - Staged file: `0600` until its SHA-256 is verified.
  - `agent.state`: `0600` in the `0700` agent home.
  - `agent.json`: untouched.
- **No new credential power.**
  - The agent credential still only authenticates heartbeats for its own machine.
  - The upgrade's requests (`/dl/manifest.json`, `/dl/<binary>`) send no credential, and no join token is involved.
  - The liveness check in `join --check` is an ordinary heartbeat.
  - A refused heartbeat can change only that machine's own version fields.
  - The 426 body and the manifest disclose the server's version and window: to an authenticated agent, and to anyone who can already fetch the binary from `/dl`.
- **Input bounds.** A refused heartbeat is read under the same 256 KiB limit, and its `agent_version` under the 256-byte string limit.

#### Tests to write

- **Unit**
  - `internal/version`: an ordering table covering tags, commits past a tag, `-dirty`, bare commits, `0.0.0-dev` and pre-releases.
  - Window table for enroll and heartbeat with the agent at missing, S − 2, S − 1, S and S + 1: status, the 426 body, and a message that echoes no agent input.
  - Enroll 426 leaves the join token's uses unchanged and creates no machine.
  - Heartbeat check order: a bad credential gets 401 whatever the protocol; an otherwise unparseable body with an out-of-window protocol gets 426.
  - A refused heartbeat stores no samples, no runner snapshot, no host facts and no `last_seen_at`. It keeps the runner rows and records version, protocol, reason and both times. The next accepted heartbeat clears them.
  - `Machine.agent.drift` for each relation; `Overview.agents` counts; revoked machines left out.
  - `dist` states `missing`, `inconsistent`, `stale` and `current`; `files` empty unless `current`; a re-hash after a file changes.
  - Agent on 426: one log line across many ticks; a 5-minute retry; the keeper still runs; recovery logs once; `agent.state` content and mode.
  - Agent against a legacy server (a reply without `server`).
- **`upgrade` against a fake server and a fake service manager**
  - Happy path: the binary is replaced, `.prev` is the old one, the restart is called once, and `agent.json` is byte-identical.
  - Nothing replaced on: a checksum mismatch, a short or long body, a redirect, a manifest over the limit, `dist` not `current`, a missing OS/arch, a `--sha256` mismatch.
  - Downgrade: refused when older, `different` or `unknown`; allowed with `--allow-downgrade`.
  - Already current: no replace; a restart only when the running agent reports another version.
  - Rollback when the new agent never writes `agent.state`; `--rollback`; the path names a complete binary at every step.
  - Root: `--server` required; a binary or directory not owned by root is refused; nothing is written in the agent home; a symlinked `agent.json` is not followed.
  - Plain HTTP without `allow_http` is refused; no `Authorization` header on `/dl` requests.
  - A unit without `KillMode=process` or `AbandonProcessGroup` is refused; a package-managed path is refused; the service kind is the existing one and no unit file is written.
  - Modes: staged `0600`, installed `0755`, owner preserved.
- **`join --check` and `scripts/install_test.sh`**
  - `none`, `enrolled`, `revoked`, `other`, and a network failure.
  - `--join` on an enrolled machine: no enroll request reaches the fake server, the token is never sent, the binary is replaced, `agent.json` is unchanged.
  - `--join` on a revoked machine enrolls; on another server it stops without `--re-enroll`.
  - `--upgrade` on a machine that is not enrolled fails.
  - An old binary without `upgrade` on PATH: the downloaded one drives.
- **A managed runner survives an agent upgrade mid-job**
  - Integration (CI, no GitHub): a fake managed runner whose `run.sh` starts a fake `Runner.Listener` and `Runner.Worker` that record every signal they receive. Start the agent, run `upgrade`, then assert: the same wrapper, listener and worker pids and start times; no signal recorded; no second wrapper; and the next heartbeat reports the runner busy under the new version and the same machine id.
  - systemd (CI job on Linux): the same with the agent installed as a real system unit and as a user unit, so `KillMode=process` is what is tested.
  - Live (canary VM and the Mac, once a GitHub token exists): dispatch the canary workflow with a step that sleeps two minutes; run `agentsmith upgrade` while it runs. The job must succeed, the listener and worker pids must not change, the machine keeps its id, the dashboard shows the new version, and the job is attributed to the same machine. Run it for a LaunchDaemon, a LaunchAgent, a systemd system unit and a user unit. The canary workflow needs a sleep input for this.
  - Observed runner: its pid and start time are unchanged across the same upgrade.

#### Not in this design

- **Automatic or dashboard-triggered upgrades.** They would let the server run code on agents, which nothing can do today.
- **Signed releases** (a project key in the binary, a signature over `checksums.txt`). They would give authenticity and a real downgrade defence, but only for release builds, not for a self-built `dist/`.
- **A server upgrade command.**
- **Pre-release ordering.**

## 10. Repo layout

```
cmd/agentsmith/main.go     CLI dispatch
internal/api/              the JSON contract (types only)
internal/server/           HTTP server, routes, auth, sessions, settings, installer endpoints, demo seed
internal/store/            SQLite schema, migrations, queries
internal/github/           REST client and poller
internal/analytics/        utilization, percentiles, benchmarks, capacity
internal/agent/            agent loop, heartbeat client, join, config file
internal/runner/           discovery, add/remove/observe, keeper
internal/stats/            sampler
internal/service/          launchd and systemd install
internal/redact/           log redaction
web/                       embed.go + static/ (index.html, css, js)
scripts/install.sh · Makefile · .goreleaser.yaml · packaging/
.github/workflows/ci.yml   gofmt, vet, test -race, 4-target build, gitleaks
```

Tables: `machines`, `runners` (unique on machine + root_hash), `samples` (PK machine + t), `repos`, `runs`, `jobs` (indexes on repo/workflow/name, machine/started_at, created_at), `gh_runners`, `join_tokens`, `sessions`, `secrets`, `settings`, `schema_migrations`.

## 11. Testing

- Unit: store, analytics maths, redaction, `ps` and `.runner` parsing (fake fixtures), auth (session, origin check, rate limit, token hashing, enroll atomicity), poller against an `httptest` GitHub fake covering a re-run, a queued job with no runner, and a matrix that spans two pages.
- Integration: start the server on a random port, enroll, heartbeat with a fake runner, assert UI API responses.
- CI under 3 min: gofmt, vet, `go test -race`, four-target build, gitleaks.
- Live: acceptance list in §1. The VM test uses a private test repo, a runner registered with `--no-default-labels` and one unique label, and a `workflow_dispatch` workflow that targets only that label, so no production job can land on it.
- Version drift and upgrade (designed, not built): the list in §9.1, including a managed runner that survives an agent upgrade mid-job.

## 12. Deferred

Webhooks · whole-org watch and org-scoped runners · adopting or restarting runners we did not create · multi-user, SSO, roles · relay or tunnel access · automatic TLS · ephemeral and just-in-time runners, VM-per-job · autoscaling and provisioning · cache and artifact metrics · Windows agent · hosted apt repo and published Homebrew tap · alerts · hardware cost and amortization inputs · job log viewing · rollup tables and long retention · ETag polling · server-minted tokens for already-enrolled machines · re-runs older than 24 h.

## 13. Build plan

0. Lead: skeleton, `internal/api`, CI, license, agent rules (done before workers branch).
1. **Server:** store, auth, agent API, UI API, GitHub poller, analytics, installer endpoints, demo seed, `server` CLI.
2. **Web UI:** all pages against §5 with mock mode.
3. **Agent:** stats, discovery, heartbeat, join, runner add/remove/observe, keeper, `service`, `status`.
4. **Packaging and docs:** `install.sh`, Makefile, GoReleaser, README.
5. Security review, deploy, VM acceptance.
