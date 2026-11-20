# Agent Smith — v0 spec

Status: v0.2 (review round 2 of 2) · Target: working deploy on a real fleet the same day.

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

1. **Dashboard (2 min).** Install the binary, `agentsmith server init --tailscale` (or `--listen`/`--public-url`), `sudo agentsmith service install server --user <service-user>`. Init prints the URL and the admin password once.
2. **Connect GitHub.** Paste a token into Settings (write-only) or pipe it to `agentsmith server github set-token`. Add repos to watch as `owner/repo`.
3. **Add a machine (one command).** Settings → Add machine shows:
   `curl -fsSL <public-url>/install.sh | AGENTSMITH_JOIN_TOKEN=asj_… sh -s -- --join <public-url>`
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

1. `GET /repos/{o}/{r}/actions/runs?per_page=100&created=>={now − 24 h}`, following `Link` pagination (cap 10 pages). On first sight of a repo the window is `backfill_hours` (default 72).
2. For every listed run whose `updated_at` or `run_attempt` differs from the stored row, and for every stored run that is not `completed` (fetched by id if it fell out of the window): upsert the run, then `GET /repos/{o}/{r}/actions/runs/{id}/jobs?filter=all&per_page=100` with pagination and upsert jobs by job id. A run gets one final jobs fetch when it reaches `completed`.
3. Every 5 cycles: `GET /repos/{o}/{r}/actions/runners?per_page=100` for runner id, name, labels, status and busy. A 403 or 404 here is recorded and ignored; job ingestion continues and labels stay unknown.

Known limit: a re-run of a run created more than 24 h ago is not picked up. Nullable job fields (`runner_id`, `runner_name`, `started_at`, `completed_at`, `head_branch`, `workflow_name`) are stored as NULL and never invented. `workflow_name`, `event`, `head_branch` and `head_sha` fall back to the parent run.

Rate limits: on 403/429 honour `Retry-After` and `x-ratelimit-reset`, set `next_retry_at`, and skip cycles until then. In-progress runs are refreshed before backfill. `GitHubStatus` exposes `last_success_at`, `next_retry_at`, `last_error`, `rate_remaining`, so stale data is visible. No ETag handling in v0.

**Which machine ran a job.** `jobs.runner_id` is matched to a runner an agent reported with the same `github_runner_id` (and a compatible scope). If the agent could not read the id, the fallback is `runner_name` when exactly one live machine reports that name. Anything else is `machine_id = NULL`. Attribution is retried for unattributed jobs of the last 72 h whenever a machine reports a runner for the first time. `ran_on` is `fleet` (attributed), `hosted` (`runner_group_name == "GitHub Actions"`), or `other` (some runner we do not see: a third-party runner service, or a machine without an agent). Showing `hosted` and `other` is deliberate: that is the work still on someone's meter.

### 3.2 Runners on a machine

Two kinds, never mixed up:

- **Observed**: found on the machine, created by someone else. Read-only. The agent never executes anything inside an observed runner's directory and never signals its processes.
- **Managed**: created by `agentsmith runner add` (or by a join token with a runner spec) under `~/.agentsmith/runners/<name>/`. The agent keeps its listener running.

**Discovery (every 10 s, no privileges needed).** Run `ps -A -ww -o pid=,ppid=,user=,args=` (works on macOS and Linux, shows other users' commands). A listener is a process whose executable path ends in `/bin/Runner.Listener`; its runner root is the parent of `bin`. A worker is a process whose executable ends in `/bin/Runner.Worker` and whose parent pid is that listener (fallback: same root). `listener` = a listener process exists for the root. `busy` = it has a worker.

The set of roots = roots seen in `ps` ∪ managed roots ∪ `observe` entries in `agent.json`. For each root, identity comes from, in order:
1. `<root>/.runner` if readable: decode only `agentId`, `agentName`, `gitHubUrl` (tolerate a UTF-8 BOM and missing fields). Never open `.credentials*`, `.env`, `.path` or `_diag`.
2. An `observe` entry (`agentsmith runner observe <root> --name NAME [--repo o/r]`), for runners owned by another OS user whose files the agent cannot read.
3. Linux only, best effort: a systemd unit named `actions.runner.<scope>.<name>.service` whose `WorkingDirectory` is the root.
4. Otherwise the runner is reported with an empty name; the UI shows "unnamed runner" with a hint to map it.

Only `root_hash` (first 12 hex of SHA-256 of the absolute root) leaves the machine, never the path.

**`agentsmith runner add --repo o/r [--labels a,b] [--no-default-labels] [--count N] [--token -]`** (refuses to run as root):
1. Registration token from stdin (`--token -`), `AGENTSMITH_RUNNER_TOKEN`, or the provision block of the enroll response. The agent's long-lived credential cannot mint tokens.
2. Resolve the latest `actions/runner` release (`api.github.com/repos/actions/runner/releases/latest`), pick `actions-runner-{osx|linux}-{x64|arm64}-<ver>.tar.gz`, download to `cache/`, verify SHA-256 against the asset's `digest`. No digest and no `--sha256` means stop.
3. Name `<hostname-slug>-<4 hex>`; create `runners/<name>/` exclusively (fail if it exists), extract.
4. `./config.sh --unattended --url https://github.com/<o>/<r> --name <name> --work _work [--labels …] [--no-default-labels]` with the token in the child's `ACTIONS_RUNNER_INPUT_TOKEN` environment variable, never in argv. No `--replace`. Output is shown with the token masked. If the runner's dependency check fails on Linux, print the `sudo ./bin/installdependencies.sh` hint.
5. Append to `agent.json` `managed`. The running agent picks it up on its next tick.

**Keeping managed runners alive.** Each tick, for each managed runner with no listener process: start `<root>/run.sh` detached (own session, output appended to `<root>/agentsmith-run.log`). At most 5 starts per hour per runner; after that it is reported `failing` until the agent restarts or `runner add/remove` touches it. The agent never stops or restarts a live listener, so an agent upgrade does not kill jobs (the agent's service unit leaves children alone, see §8).

**`agentsmith runner remove NAME [--token -]`**: managed only. Stops the listener (SIGINT, then SIGKILL after 10 s), runs `config.sh remove` with a removal token if one is given, deletes the directory, updates `agent.json`.

**`agentsmith runner list`**: local table.

Cut from v0: adopting or restarting observed runners, `svc.sh`, org-scoped registration, runner auto-update control.

### 3.3 Machine stats

Every 10 s: CPU % (all cores), load 1/5/15, memory used, swap used, disk total/used of the volume holding the agent home, plus `runners_online` and `runners_busy` from the same tick. Host facts (OS, arch, CPU model, cores, RAM, kernel, uptime, agent version) ride in every heartbeat. If a send fails, samples queue (max 60) and go with the next heartbeat.

Server keeps raw samples 7 days and buckets at query time. A janitor runs hourly.

## 4. Security model

The dashboard is for a private network (Tailscale, WireGuard or a trusted LAN). We defend against: other hosts on the network, a leaked join token or agent credential, a CI job on a runner trying to reach Agent Smith's secrets, and secrets leaking through UI, logs or API.

- **Bind and URL.** Default listen is `127.0.0.1:7878`. `server init --tailscale` asks the local `tailscale ip -4` and binds only that address. Any other address needs an explicit `--listen`. `public_url` (flag `--public-url`, stored in `server.json`) is what join commands and the installer use. Plain HTTP to a non-loopback address prints a warning at init and start: use it only over an encrypted overlay. `--tls-cert/--tls-key` turn on HTTPS.
- **Agent side of transport.** `join` and the agent refuse a plain `http://` server that is not loopback unless enrolled with `--allow-http` (the generated join command adds it when `public_url` is http). With https the certificate is always verified.
- **Dashboard login.** One admin. `server init` generates a 24-character password, prints it once, stores bcrypt (cost 12). `server passwd` resets (stdin or generated). Session: 32 random bytes in cookie `as_session` (`HttpOnly`, `SameSite=Strict`, `Path=/`, `Secure` under TLS); the server stores only its SHA-256; 14-day expiry; logout deletes it. Login: 5 failures per 5 min per client IP, then 429. Constant-time comparisons.
- **Browser boundary.** Everything under `/api/ui/` except `POST /api/ui/login` needs a session. Every state-changing request, login included, must carry an `Origin` equal to `public_url`'s origin or to `scheme://Host` of the request, and `Content-Type: application/json`; otherwise 403. Responses carry `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and a CSP of `default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:`. The UI writes all dynamic text with `textContent` and only links to `https://github.com/…` URLs. Runner, branch, workflow and job names are attacker-influenced strings.
- **Enrollment.** Join token: `asj_` + 32 random bytes (base32), stored as SHA-256 with expiry (default 1 h) and uses (default 1). Enroll is one transaction: check expiry and uses, decrement, create machine and credential. The agent credential is `asa_` + 32 random bytes, stored as SHA-256 server-side and in `agent.json` (`0600`) on the machine. The token is read from `AGENTSMITH_JOIN_TOKEN` or stdin (`-`); passing it as an argument works but is discouraged. Responses that carry tokens set `Cache-Control: no-store`.
- **Agent credential = heartbeat only.** It authenticates heartbeats for its own machine (the machine id comes from the credential, never from the body). It cannot read dashboard data and cannot mint GitHub tokens. Revoking a machine in the UI deletes the credential; the agent then gets 401 and stops sending.
- **Runner provisioning.** A registration token is minted only (a) at enroll time, when the admin created the join token with a runner spec, for exactly that repo, and (b) by the operator on their own (`--token -`). The repo must be on the watch list. The token is handed to `config.sh` through the environment and is never logged, stored or shown.
- **GitHub token.** Lives only in the server's SQLite `secrets` table (`0600` file in a `0700` dir). No API returns it; Settings shows only "configured". Recommended: a fine-grained PAT with `Actions: read` on watched repos, `Administration: read` to list runners (optional), and `Administration: write` only on repos where the server should create runners.
- **Process isolation.** Run the server under an OS account that no CI job runs as; otherwise a job can read the database. Same for the agent where possible; when the agent shares an account with its managed runners, a job can read `agent.json`, and the damage is bounded to forged heartbeats for that one machine.
- **Input bounds.** Heartbeat body ≤ 256 KiB, ≤ 120 samples, ≤ 128 runners, strings ≤ 256 bytes, sample timestamps clamped to ±5 min of receipt for liveness (liveness uses server receipt time). Samples dedupe on `(machine_id, t)`. Other JSON bodies ≤ 64 KiB.
- **Logs.** No request bodies, no `Authorization` header, no subprocess environment. A redactor masks `asj_…`, `asa_…`, `gh[pousr]_…`, `github_pat_…`. GitHub registration tokens have no recognisable prefix, so they are never passed to a logger at all.
- **Known limits (README).** A self-hosted runner executes whatever a workflow says, as the runner's OS user. Do not attach runners to public repos that run fork PRs. The served `/install.sh` and `/dl/*` are unauthenticated and trust the same channel as the dashboard.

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

`Heartbeat.runners` is a full snapshot when `runners_ok` is true; the server replaces that machine's runner set. When false (discovery failed) the server keeps what it had.

### 5.2 UI API (session cookie)

| Method | Path | Response |
|---|---|---|
| POST | `/api/ui/login` body `LoginRequest` | `Me` |
| POST | `/api/ui/logout` | 204 |
| GET | `/api/ui/me` | `Me` (401 when logged out) |
| GET | `/api/ui/overview?window=` | `Overview` |
| GET | `/api/ui/machines` | `List[Machine]` |
| GET | `/api/ui/machines/{id}?window=` | `MachineDetail` |
| PATCH | `/api/ui/machines/{id}` body `MachinePatch` | `Machine` |
| POST | `/api/ui/machines/{id}/revoke` | 204 |
| GET | `/api/ui/jobs?repo=&workflow=&name=&machine=&ran_on=&status=&conclusion=&branch=&limit=&cursor=` | `List[Job]` (newest first by `created_at`, then id) |
| GET | `/api/ui/repos?window=` | `List[RepoRollup]` (repo → workflows → jobs) |
| GET | `/api/ui/benchmarks?repo=&workflow=&window=` | `Benchmarks` (empty repo/workflow → the busiest pair) |
| GET | `/api/ui/capacity?window=` | `Capacity` |
| GET / PUT | `/api/ui/settings` | `Settings` |
| PUT / DELETE | `/api/ui/settings/github-token` body `SetTokenRequest` | 204 |
| POST | `/api/ui/join-tokens` body `JoinTokenRequest` | `JoinTokenResponse` |

### 5.3 Unauthenticated

`GET /healthz` → `ok`. `GET /install.sh` → the installer with `AGENTSMITH_BASE_URL` preset to `<public_url>/dl`. `GET /dl/{name}` → a file from `<data-dir>/dist/` whose name matches `agentsmith-(darwin|linux)-(amd64|arm64)` or `checksums.txt`. Everything else that is not `/api/` serves the embedded UI (the login page needs no session; it holds no data).

## 6. Metric definitions

- **Machine online:** a heartbeat received in the last 30 s. **Busy:** online and at least one runner busy. **Offline:** otherwise. Revoked machines are hidden from counts.
- **Runner online:** its listener process exists at the last heartbeat of an online machine.
- **Utilization % (window):** busy runner-seconds ÷ online runner-seconds, both from the same samples (`runners_busy`, `runners_online`, each sample worth the gap to the previous one, capped at 30 s). Fleet-wide and per machine. `coverage_pct` says how much of the window had samples at all.
- **Queue time:** `started_at − created_at`, only for jobs that started, both timestamps present, and not negative. It is the wait between GitHub creating the job and a runner picking it up; the UI says so. p50 and p95, overall and per label set.
- **Duration:** `completed_at − started_at` for completed jobs. Running jobs show elapsed time separately and stay out of percentiles. Skipped jobs are excluded everywhere.
- **Success %:** `success ÷ (success + failure + timed_out)`; cancelled is left out.
- **Benchmark:** for one (repo, workflow, job name): n, p50 and p90 duration and success % per machine, successful runs only, machines with n ≥ 3. `ratio` = p50 ÷ the lowest p50. The page states the caveat: different commits and cache states, so compare medians over many runs.
- **Capacity (estimate, labelled as one).** Per pool (machines grouped by OS) and fleet-wide, over the window:
  - `merges_per_day_observed` = distinct `head_sha` of `push` runs on each watched repo's default branch, per day.
  - `runner_minutes_per_merge` = fleet job minutes ÷ merges (so PR runs before the merge are counted in).
  - `runner_minutes_per_day_available` = average online runners × 1,440.
  - `load_pct` at the target merges/day (setting; default = observed) = target × minutes per merge ÷ available.
  - `headroom_merges_per_day` = merges/day at which load reaches 70%.
  - `peak_hour_utilization_pct` = the busiest hour's utilization.
  - `critical_path_p95_s` = p95 wall-clock of completed runs of the busiest PR-triggered workflow (`run_started_at` → last job `completed_at`).
  - Hints, as plain sentences, fire when: load > 70%, peak hour > 85%, queue p95 > 120 s, critical path p95 > 600 s, a pool has one machine, or hosted/other minutes > 0.
- **Estimated cloud cost:** fleet job minutes, each job rounded up to a whole minute, × a per-minute price by OS from Settings. Defaults are example list prices for the smallest GitHub-hosted runners (linux 0.006, macos 0.062, windows 0.010 USD) and the UI calls the result an estimate and links to the price table.

## 7. Dashboard

Dark, dense, numbers in a monospace face with tabular figures. Neutral greys, one accent variable, status colours as variables (pass, fail, running, queued, warn, offline); every status also has a shape or a word, never colour alone. Left nav: Overview · Machines · Jobs · Repos · Benchmarks · Capacity · Settings.

1. **Overview:** cards (machines online/busy, runners busy/online, jobs in window with success %, utilization %, queue p50/p95, estimated cloud cost, minutes still on hosted/other); busy vs online runners over time; running now; last 20 jobs; GitHub poll status.
2. **Machines:** table (name, OS/arch, status, runners busy/total, CPU, RAM, disk, load, utilization, last seen, CPU sparkline). **Machine detail:** CPU, memory, load and busy-runner charts (1 h / 24 h / 7 d), runners (name, scope, observed/managed, listener, busy, labels), recent jobs, rename, revoke.
3. **Jobs:** filterable, paginated table (job, repo, workflow, branch, ran on, queue, duration, result, started) linking to GitHub.
4. **Repos:** repo → workflow → job drill-down with runs, success %, p50/p95, minutes, queue p95, machine split.
5. **Benchmarks:** repo and workflow pickers; job × machine matrix of p50, fastest marked, ratio.
6. **Capacity:** the model in sentences and numbers, per pool, with hints.
7. **Settings:** GitHub token (write-only), watched repos, prices, merges/day target, Add machine (join token with optional runner spec; command shown once).
8. **Login.** Empty states say what to do next (no machines → the add-machine command; no token → where to paste it).

The UI also runs with `?mock=1`, which swaps the API client for in-browser generated data matching `internal/api`, so it can be developed and shown before the server exists. `agentsmith server --demo` runs the real server on an in-memory database seeded with fake machines and jobs.

## 8. CLI

```
agentsmith server init [--tailscale | --listen ADDR] [--public-url URL] [--data-dir DIR]
agentsmith server [run] [--data-dir DIR] [--listen ADDR] [--tls-cert F --tls-key F] [--demo]
agentsmith server passwd | token create [--ttl 1h] [--uses 1] [--runner-repo o/r --runner-labels a,b --runner-count N --no-default-labels]
agentsmith server github set-token            # stdin
agentsmith server watch add|remove|list [owner/repo]
agentsmith join <server-url> [<join-token>|-] [--allow-http] [--name NAME]
agentsmith agent [run]
agentsmith runner list | add … | remove NAME | observe ROOT --name NAME [--repo o/r]
agentsmith service install|uninstall|status server|agent [--user USER]
agentsmith status
agentsmith version
```

**Services.** As root: macOS LaunchDaemon `dev.agentsmith.<role>` with `UserName` (from `--user`, default `SUDO_USER`), `KeepAlive`, `AbandonProcessGroup` (so managed runners survive an agent restart); Linux systemd unit `agentsmith-<role>.service` with `User=`, `Restart=always`, `KillMode=process`. Not root: macOS LaunchAgent in `~/Library/LaunchAgents`; Linux `systemctl --user` unit plus a note about `loginctl enable-linger`. Logs go to `<home>/logs/<role>.log` on macOS and the journal on Linux.

## 9. Distribution

- **`scripts/install.sh`** (POSIX sh): detect OS/arch, download `agentsmith-<os>-<arch>` and `checksums.txt` from `AGENTSMITH_BASE_URL` (default: the GitHub release download URL; the server presets its own `/dl`), verify SHA-256, install to `/usr/local/bin` (sudo when needed) or `~/.local/bin`. With `--join URL`: run `agentsmith join` (token from `AGENTSMITH_JOIN_TOKEN`), then install the agent service (system service when `sudo -n` works or the user confirms, else user service).
- **`make dist`** cross-compiles the four binaries plus `checksums.txt` into `dist/`; copying that directory into the server's data dir is what makes `/dl` work.
- **GoReleaser** (`.goreleaser.yaml`): the same four binaries, tarballs, checksums, `.deb`/`.rpm` through nfpm, and a Homebrew formula for a tap repo (publishing switched on when the repo goes public). A release workflow runs on tags.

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

## 12. Deferred

Webhooks · whole-org watch and org-scoped runners · adopting or restarting runners we did not create · multi-user, SSO, roles · relay or tunnel access · automatic TLS · ephemeral and just-in-time runners, VM-per-job · autoscaling and provisioning · cache and artifact metrics · Windows agent · hosted apt repo and published Homebrew tap · alerts · hardware cost and amortization inputs · job log viewing · rollup tables and long retention · ETag polling · server-minted tokens for already-enrolled machines · re-runs older than 24 h.

## 13. Build plan

0. Lead: skeleton, `internal/api`, CI, license, agent rules (done before workers branch).
1. **Server:** store, auth, agent API, UI API, GitHub poller, analytics, installer endpoints, demo seed, `server` CLI.
2. **Web UI:** all pages against §5 with mock mode.
3. **Agent:** stats, discovery, heartbeat, join, runner add/remove/observe, keeper, `service`, `status`.
4. **Packaging and docs:** `install.sh`, Makefile, GoReleaser, README.
5. Security review, deploy, VM acceptance.
