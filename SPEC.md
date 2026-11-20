# Agent Smith — v0 spec

Status: draft v0.1 (review round 1 of 2) · Owner: team lead · Target: working deploy on a real fleet the same day.

## 1. Problem and goal

Cloud CI is billed per minute. When AI agents open and merge PRs all day, CI minutes grow with merges, not with headcount — teams have seen monthly CI bills go from under $100 to over $1,000 in a week. CI does not need five nines or low latency. It needs cheap CPU and RAM, and capacity that keeps up with the merge rate.

A month is 43,800 minutes. A $10/month VPS, a Hetzner box or a Mac mini you already own runs CI for every one of them at a fixed cost. GitHub already supports self-hosted runners; what is missing is the boring part: installing and supervising runners on many machines for many repos, and seeing whether the fleet is healthy, busy, saturated or wasted.

**Agent Smith v0** is one static binary, `agentsmith`, with two roles:

- `agentsmith agent` runs on every CI machine. It installs, adopts and supervises GitHub Actions self-hosted runners (several repos/orgs per machine) and reports machine stats and runner activity to the server.
- `agentsmith server` runs on one primary machine. It hosts the dashboard: fleet health, jobs, utilization, queue time, per-machine benchmarks and capacity hints.

Success for v0: the dashboard runs on a real Mac mini, the Mac mini and at least one Linux box report into it, real jobs from a real org appear with their machine, duration and queue time, and a fresh VM can be joined with two commands and take a job.

Non-goals for v0: running jobs ourselves (GitHub's runner does that), autoscaling or VM provisioning, ephemeral VM isolation, a hosted SaaS, billing.

## 2. Users and core flows

1. **Set up the dashboard (2 min).** `curl -fsSL <install-url> | sh`, then `agentsmith server init` (creates data dir, admin password, prints the dashboard URL and a join command), then `agentsmith service install server`.
2. **Connect GitHub.** Paste a GitHub token in Settings (or `agentsmith server github set-token`, reads stdin) and list the orgs/repos to watch. The server polls GitHub for runs and jobs.
3. **Add a machine (1 min).** On the new machine: install the binary, `agentsmith join <server-url> <join-token>`, `agentsmith service install agent`. The machine appears in the fleet within 15 s.
4. **Add runners.** `agentsmith runner add --repo owner/name` or `--org org`, `--labels l1,l2`, `--count N`. The agent asks the server for a short-lived registration token; the machine never holds the GitHub token.
5. **Adopt existing runners.** The agent scans runner roots for existing `actions-runner` installs and reports them, read-only. Nothing about an existing runner changes unless the operator runs `agentsmith runner adopt`.
6. **Use it in a workflow.** Replace `runs-on: ubuntu-latest` with `runs-on: [self-hosted, linux, x64]` or a custom label such as `runs-on: [self-hosted, agentsmith, linux]`.

## 3. Architecture

```
          GitHub API (poll: runs, jobs, runners; mint registration tokens)
                 ▲
                 │ HTTPS, server-held token
┌────────────────┴─────────────────┐        ┌─────────────────────────┐
│ agentsmith server                │◀──────▶│ browser (dashboard, auth)│
│  HTTP API + embedded web UI      │        └─────────────────────────┘
│  SQLite (WAL)                    │
│  GitHub poller                   │◀───── heartbeats (every 10 s) ─────┐
└──────────────────────────────────┘                                    │
                                          ┌─────────────────────────────┴┐
                                          │ agentsmith agent (each host)  │
                                          │  stats sampler (gopsutil)     │
                                          │  runner discovery + supervisor│
                                          │  job detection (runner _diag) │
                                          └───────────────────────────────┘
```

- **Language:** Go, single static binary, `CGO_ENABLED=0`. SQLite via `modernc.org/sqlite` (pure Go). Stats via `github.com/shirou/gopsutil/v4`. No other heavy deps; standard `net/http` with Go 1.22+ routing patterns.
- **UI:** static HTML + CSS + vanilla JS (ES modules) embedded with `embed.FS`, no build step. Charts are hand-drawn inline SVG (sparklines, bars, stacked utilization). The UI calls the JSON API below.
- **Data dir:** server `~/.agentsmith/server/` (macOS/Linux user install) or `/var/lib/agentsmith` (root install); agent config `~/.agentsmith/agent.json`. Files `0600`, dirs `0700`. Override with `--data-dir` / `AGENTSMITH_HOME`.
- **Default port:** `7878`.

### 3.1 Where job data comes from

Two sources, merged on the server:

1. **GitHub API (primary, needs a token).** The poller lists workflow runs per watched repo (`GET /repos/{o}/{r}/actions/runs?per_page=100`, newest first, stop at last-seen `updated_at`; plus a re-check of every run still `queued`/`in_progress`), then jobs per run (`GET .../runs/{id}/jobs?filter=all`, includes attempts). Each job carries `created_at`, `started_at`, `completed_at`, `status`, `conclusion`, `runner_name`, `labels`, `workflow_name`, `head_branch`, `run_attempt`, `html_url`. Queue time = `started_at - created_at`. Org repos are listed via `GET /orgs/{org}/repos` when a whole org is watched. Default poll interval 60 s, honouring `ETag`/`If-None-Match` and the rate-limit headers (back off when `x-ratelimit-remaining < 200`). Backfill on first connect: last 7 days.
2. **Agent (secondary, no token).** For each runner the agent reports `busy` (a `Runner.Worker` child process exists for that runner root) and, when parsable, the current job from the newest `_diag/Worker_*.log` (job display name, repo, run id). This gives live busy state between polls and attributes jobs on machines whose repos aren't watched yet.

Job → machine attribution: GitHub's `runner_name` is matched to the runner names agents report (`.runner` file `agentName`). Unmatched runner names (GitHub-hosted runners, or machines without an agent) are shown as "GitHub-hosted" (when `runner_name` starts with `GitHub Actions`) or "unknown machine". Including GitHub-hosted jobs is deliberate: the dashboard shows what is still running on paid minutes.

### 3.2 Runner supervision

- **Discovery:** scan runner roots (default: `~/actions-runner*`, `~/actions-runners/*`, `~/runners/*`, `/opt/actions-runner*`, `/opt/actions-runners/*`, `/home/*/actions-runner*` when root, plus any `runner_roots` in agent config). A directory is a runner if it has `.runner` (JSON: `agentName`, `gitHubUrl`, `poolName`, `workFolder`) and `run.sh`/`config.sh`. Never read or report `.credentials*`, `.runner` secrets fields, or `.env` values.
- **State per runner:** `name`, `scope` (repo or org URL from `gitHubUrl`, sent as `owner/repo` or `org`), labels (from GitHub runners API when the server has a token; otherwise unknown), `service` (installed/running/stopped/none — launchd `actions.runner.*` label via `launchctl print`/`launchctl list`, systemd `actions.runner.*.service` via `systemctl is-active`), `listener` (Runner.Listener process with cwd/argv under the root), `busy`, `managed` (true only if created or adopted by agentsmith), `version` (from `bin/Runner.Listener --version` cached, or `.runner` metadata if present).
- **Managed runners** live in `~/.agentsmith/runners/<scope-slug>-<n>/`. `runner add`:
  1. resolve latest `actions/runner` release for this OS/arch (GitHub releases API; checksum verified against the release body's SHA-256 list),
  2. ask the server `POST /api/agent/v1/registration-token {scope}`; the server calls `POST /repos/{o}/{r}/actions/runners/registration-token` or `/orgs/{org}/...` with its token and returns `{token, expires_at}` (token is never logged or stored),
  3. run `config.sh --unattended --url ... --token <reg token: config.sh only accepts it as an argument, so it is passed to the child process directly and never logged> --name <host>-<scope-slug>-<n> --labels self-hosted,agentsmith,<os>,<arch>,<extra> --work _work --replace`,
  4. install the service with the runner's own `svc.sh install && svc.sh start` (launchd on macOS, systemd on Linux; `sudo` needed on Linux),
  5. record it in agent config as managed.
- **Supervision loop (managed runners only):** if the service is installed but stopped for > 60 s, `svc.sh start` it; max 5 restarts/hour per runner, then mark `failing` and stop trying. Adopted-but-unmanaged runners are observe-only — the agent never restarts, reconfigures or removes them.
- `runner remove <name>`: `svc.sh stop && svc.sh uninstall`, then `config.sh remove --token <removal token from server>`, then delete the dir. Managed runners only.
- `runner adopt <path>`: marks an existing runner as managed (enables auto-restart). Explicit only.
- `runner list`: local table of discovered runners and their state.

Multiple repos/orgs per machine are supported naturally: each runner root is bound to one scope; a machine can have any number of roots. `--count N` creates N runners for one scope (parallel jobs on one machine). The capacity guidance in the README: one runner per ~2 vCPU + 4 GB RAM for typical Node/Go builds; Mac mini users usually run 2–4.

### 3.3 Machine stats

Agent samples every 10 s: CPU % (total), cores, load1/5/15, RAM total/used, swap used, disk total/used for `/` and the runner work volume, uptime, OS, arch, kernel, CPU model, agent version. Sent in every heartbeat (latest sample + the samples since the last successful send, max 60). Server stores raw samples for 48 h and 1-minute rollups (avg/max) for 30 days; a janitor deletes older rows hourly.

## 4. Security model

Threat model: the dashboard sits on a private network (Tailscale or LAN). Attackers we defend against: other hosts on the LAN, a stolen/leaked agent credential, a malicious PR running on a runner (it can read the runner's user files — see "known limits"), and leaking secrets via UI, logs or API.

- **Bind address (safe default).** `server init` writes `listen` as: the machine's Tailscale IPv4 (first address in `100.64.0.0/10` on a `utun*`/`tailscale*` interface) if present, else `127.0.0.1`. Binding `0.0.0.0` or a LAN IP requires an explicit `--listen` and prints a warning that traffic is plain HTTP unless `--tls-cert/--tls-key` are set. TLS is supported via those flags (operator-provided cert, e.g. `tailscale cert`).
- **Dashboard auth.** One admin user in v0. `server init` generates a random 20-char password, prints it once, stores a bcrypt (cost 12) hash; `server passwd` resets it (reads stdin). Login creates a session: 32 random bytes, cookie `as_session` (`HttpOnly`, `SameSite=Strict`, `Secure` when TLS, `Path=/`), server stores SHA-256 of the session id, 14-day expiry, logout deletes it. Login is rate-limited (5 failures / 5 min per IP, then 429). All `/api/ui/*` routes require a session; all state-changing UI requests also require `Origin`/`Referer` to match the host (CSRF) and `Content-Type: application/json`.
- **Agent enrollment.** `server token create [--ttl 24h] [--uses 1]` (or the UI "Add machine" button) creates a join token: `asj_` + 32 random bytes base32; server stores only SHA-256, with expiry and remaining uses. `agentsmith join <url> <token>` calls `POST /api/agent/v1/enroll {join_token, hostname, os, arch}` and receives a per-agent credential `asa_` + 32 random bytes; server stores SHA-256 only; the agent writes it to `agent.json` with mode `0600`. Join tokens can also be given via `AGENTSMITH_JOIN_TOKEN` env or stdin (`-`) so they don't land in shell history. Every agent request sends `Authorization: Bearer asa_...`. Agents can be revoked in the UI (machine page → Revoke), which deletes the credential hash; subsequent requests get 401 and the agent logs "revoked, run join again".
- **Agent credential scope.** An agent credential can only: post heartbeats for its own machine id, and request registration/removal tokens for scopes in the server's allowlist (the watched orgs/repos). It cannot read dashboard data.
- **GitHub token.** Held only by the server, stored in the SQLite `secrets` table and never returned by any API (the UI only shows "configured · last used · scopes/expiry if known"). The DB file is `0600`. Recommended token: fine-grained PAT with Actions: read (+ Administration: read/write for repo runners, or org Self-hosted runners: read/write for org runners). Registration tokens (valid 1 h) are passed to the agent once and to `config.sh` as a child-process argument; they are never logged, stored or shown.
- **Logging.** A redacting log helper masks anything matching `asj_*`, `asa_*`, `gh[pousr]_*`, `github_pat_*` and the `Authorization` header. No request bodies are logged.
- **API outputs.** No secrets, no environment variables, no runner `.env` contents, no file contents beyond the `.runner` fields listed above.
- **Known limits (documented in README).** Self-hosted runners run untrusted PR code with the runner user's permissions. Do not attach self-hosted runners to public repos that accept fork PRs. Run runners as a dedicated user where possible. The agent runs as that same user, so a job could read `agent.json`; the agent credential's limited scope bounds that damage. Plain HTTP on a LAN is sniffable — use Tailscale or TLS.

## 5. API (contract between agent, server and UI)

All JSON. Times are RFC 3339 UTC. IDs are strings.

### 5.1 Agent API (`Authorization: Bearer asa_...`, except enroll)

| Method | Path | Body → Response |
|---|---|---|
| POST | `/api/agent/v1/enroll` | `{join_token, hostname, os, arch, cpu_model, cores, mem_total}` → `{machine_id, agent_token, server_time}` |
| POST | `/api/agent/v1/heartbeat` | `Heartbeat` → `{server_time, desired: {}}` |
| POST | `/api/agent/v1/registration-token` | `{scope}` → `{token, expires_at}` (403 if scope not allowlisted) |
| POST | `/api/agent/v1/removal-token` | `{scope}` → `{token, expires_at}` |

```jsonc
// Heartbeat
{
  "agent_version": "0.1.0",
  "hostname": "build-1",            // display name, editable in UI
  "os": "darwin", "arch": "arm64", "cpu_model": "...", "cores": 10, "mem_total": 17179869184,
  "samples": [{ "t": "...", "cpu_pct": 41.2, "load1": 3.1, "load5": 2.4, "load15": 2.0,
                "mem_used": 9e9, "swap_used": 0, "disk_total": 5e11, "disk_used": 2e11 }],
  "runners": [{ "name": "build-1-acme-web-1", "scope": "acme/web", "root_hash": "sha256-prefix",
                "service": "running", "listener": true, "busy": true, "managed": false,
                "version": "2.330.0",
                "current_job": { "name": "test (ubuntu)", "repo": "acme/web", "run_id": 123, "started_at": "..." } }]
}
```

### 5.2 UI API (session cookie)

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/ui/login` `{password}` · `/api/ui/logout` | session |
| GET | `/api/ui/overview?window=24h` | fleet + jobs summary cards |
| GET | `/api/ui/machines` | list with status, current stats, runner counts |
| GET | `/api/ui/machines/{id}?window=24h` | detail: stats series, runners, recent jobs, utilization |
| PATCH | `/api/ui/machines/{id}` `{display_name}` · POST `/api/ui/machines/{id}/revoke` | manage |
| GET | `/api/ui/jobs?repo=&workflow=&machine=&status=&branch=&limit=&before=` | job list (paginated by `before` cursor) |
| GET | `/api/ui/repos?window=7d` | per-repo rollup → workflows → jobs (drill-down) |
| GET | `/api/ui/benchmarks?repo=&workflow=&window=14d` | per job name × machine: n, p50, p90 duration, success % |
| GET | `/api/ui/capacity?window=7d` | capacity model (below) |
| GET/PUT | `/api/ui/settings` | watched orgs/repos, poll interval, per-minute price table, merges/day target |
| PUT | `/api/ui/settings/github-token` `{token}` | write-only; response never includes it |
| POST | `/api/ui/join-tokens` `{ttl, uses}` → `{token, command}` | shown once |

Overview response shape:
```jsonc
{ "machines": {"total": 3, "online": 3, "busy": 1, "offline": 0},
  "runners": {"total": 9, "online": 8, "busy": 3},
  "jobs": {"window": "24h", "count": 412, "success_pct": 91.3, "minutes": 3810,
           "queue_p50_s": 8, "queue_p95_s": 95, "duration_p50_s": 210, "duration_p95_s": 640},
  "utilization_pct": 37.5,
  "est_cloud_cost_usd": 61.20,                // what these minutes would cost on GitHub-hosted
  "hosted_minutes": 120,                      // jobs that still ran on GitHub-hosted runners
  "timeseries": [{ "t": "...", "jobs": 12, "busy_runners": 2, "online_runners": 8, "cpu_pct": 33 }] }
```

## 6. Metrics definitions

- **Machine online:** heartbeat within the last 30 s. **Busy:** any runner busy.
- **Runner online:** service running and listener process present (agent view). GitHub's runner API `status`/`busy` overrides when available and fresher.
- **Utilization % (window):** Σ job run time on self-hosted runners (from completed + in-progress jobs, clipped to the window) ÷ Σ runner-online time in the window (from heartbeats: runners online × seconds). Shown fleet-wide and per machine.
- **Queue time:** `started_at − created_at` per job, p50/p95, split by label set (so a starved label like `macos` stands out).
- **Benchmark:** for jobs with identical (repo, workflow, job name), duration p50/p90 and success % grouped by machine, only `conclusion=success` for duration; highlight the fastest machine and show each machine's ratio to it.
- **Capacity hint:** from the last 7 days: `runs_per_day` of each workflow, `runner_minutes_per_run` (Σ job durations per run), fleet `runner_minutes_per_day_available` (online runners × 1440). Required = target merges/day (setting, default = observed) × runner-minutes per merge (the workflows triggered by a push/PR, average). Show: current load %, headroom ("~N more merges/day before saturation"), and a warning when p95 queue time > 2 min or utilization > 70%, or when the critical path (p95 run wall-clock) > 10 min.
- **Est. cloud cost:** self-hosted job minutes × configurable GitHub price per minute by OS (defaults: Linux 2-core $0.008, macOS $0.08, Windows $0.016), rounded up per job to the minute like GitHub bills.

## 7. Dashboard pages (v0)

Dark, dense, readable, mono numerals. Left nav: Overview · Machines · Jobs · Repos · Benchmarks · Capacity · Settings.

1. **Overview:** cards — machines online/busy, runners busy/total, jobs (24 h) with success %, utilization %, queue p50/p95, est. cloud cost saved; chart of busy vs online runners over 24 h; "Running now" list; last 20 jobs.
2. **Machines:** table — name, OS/arch, status dot, runners busy/total, CPU %, RAM %, disk %, load, last seen, 24 h CPU sparkline. **Machine detail:** CPU/RAM/load charts (1 h / 24 h / 7 d), runner table (scope, service, busy, managed, version), recent jobs, utilization %.
3. **Jobs:** filterable table (repo, workflow, machine, status, branch) — job name, repo, workflow, branch, machine, queued, duration, result, started; link to GitHub.
4. **Repos:** repo → workflows (runs, success %, p50/p95 duration, minutes) → jobs (same plus machine split). Breadcrumb drill-down.
5. **Benchmarks:** pick repo + workflow; matrix of job name × machine with p50 duration, fastest highlighted, ratio.
6. **Capacity:** the capacity model as plain sentences plus numbers; per-label queue p95.
7. **Settings:** GitHub token (write-only), watched orgs/repos, price table, merges/day target, "Add machine" (creates join token, shows the one-line command once), revoke machines.
8. **Login** page.

## 8. CLI

```
agentsmith server init [--listen ADDR] [--data-dir DIR]     # creates DB, admin password, prints URL + join cmd
agentsmith server [run] [--listen ADDR] [--tls-cert F --tls-key F]
agentsmith server passwd                                    # reads new password from stdin or generates
agentsmith server token create [--ttl 24h] [--uses 1]
agentsmith server github set-token                          # reads stdin
agentsmith join <server-url> <join-token|->                 # enroll this machine
agentsmith agent [run]                                      # foreground agent loop
agentsmith runner list | add --repo o/r|--org o [--labels a,b] [--count N] | remove NAME | adopt PATH
agentsmith service install|uninstall|status server|agent   # launchd (macOS) / systemd (Linux)
agentsmith status                                           # agent: config, server reachability, runners
agentsmith version
```

Services: macOS user install uses a LaunchAgent `~/Library/LaunchAgents/dev.agentsmith.<role>.plist` (KeepAlive, logs to `~/.agentsmith/logs/`); with `sudo`, a LaunchDaemon in `/Library/LaunchDaemons` running as the invoking user (`UserName`) so it survives logout. Linux uses a systemd unit `agentsmith-<role>.service` (system unit with `User=` when root, else `systemctl --user` + a note about `loginctl enable-linger`).

## 9. Distribution

- **GoReleaser** builds `darwin/{arm64,amd64}`, `linux/{amd64,arm64}` tarballs, `checksums.txt`, and `.deb`/`.rpm` via nfpm, on tag push.
- **install.sh** (`curl -fsSL .../install.sh | sh`): detects OS/arch, downloads the latest release tarball, verifies SHA-256 against `checksums.txt`, installs to `/usr/local/bin` (sudo if needed) or `~/.local/bin`. Env overrides: `AGENTSMITH_VERSION`, `AGENTSMITH_INSTALL_DIR`, `GITHUB_TOKEN` (needed while the repo is private). Never pipes anything else to a shell.
- **Homebrew:** GoReleaser `brews` section targeting a tap repo `agent-grid/homebrew-tap`, enabled when the repo goes public. A formula template is committed now.
- **apt:** `.deb` attached to releases now (`dpkg -i`); a hosted apt repo is deferred.

## 10. Repo layout

```
cmd/agentsmith/main.go          # CLI dispatch (std flag package, subcommands)
internal/api/                   # shared JSON types (Heartbeat, Overview, ...) — the contract
internal/server/                # http server, routes, auth, sessions, settings
internal/store/                 # SQLite schema, migrations, queries, rollups
internal/github/                # GitHub API client + poller (runs, jobs, runners, reg tokens)
internal/analytics/             # utilization, queue, benchmark, capacity computations
internal/agent/                 # agent loop, heartbeat client, enrollment, config
internal/runner/                # discovery, state, add/remove/adopt, supervision, _diag parsing
internal/stats/                 # gopsutil sampler
internal/service/               # launchd/systemd install
internal/redact/                # secret redaction for logs
web/                            # embedded UI: index.html, app.js, pages/*.js, style.css
scripts/install.sh
packaging/                      # goreleaser, nfpm, brew formula template
.github/workflows/ci.yml        # go vet, go test -race, gofmt check, gitleaks, build matrix
```

### 10.1 Storage schema (SQLite, WAL)

`machines(id, display_name, hostname, os, arch, cpu_model, cores, mem_total, agent_version, token_hash, created_at, last_seen_at, revoked_at)`
`runners(id, machine_id, name, scope, service, listener, busy, managed, version, labels_json, last_seen_at)` — unique (machine_id, name)
`samples(machine_id, t, cpu_pct, load1, load5, load15, mem_used, swap_used, disk_total, disk_used)` — PK (machine_id, t)
`samples_1m(...)` avg/max rollups · `runner_online_1m(machine_id, minute, online_runners, busy_runners)` for utilization
`repos(full_name, watched, last_polled_at, etag)` · `runs(id, repo, workflow_name, workflow_id, event, head_branch, head_sha, status, conclusion, run_attempt, created_at, updated_at, html_url, actor)`
`jobs(id, run_id, repo, workflow_name, name, status, conclusion, created_at, started_at, completed_at, runner_name, runner_id, labels_json, run_attempt, html_url, machine_id NULL)` — indexes on (repo, workflow_name, name), (machine_id, started_at), (completed_at)
`join_tokens(hash, expires_at, uses_left, created_at)` · `sessions(hash, expires_at)` · `secrets(key, value)` · `settings(key, value_json)` · `schema_migrations(version)`

## 11. Testing

- Unit: store queries, analytics math (utilization clipping, percentiles, capacity), redaction, `.runner`/`_diag` parsing (fixtures with fake names), auth (session, CSRF, rate limit, token hashing), GitHub poller against an `httptest` fake.
- Integration: `go test` spins up the server on a random port, enrolls an agent with a fake runner root, sends heartbeats, asserts the UI API.
- CI: `go vet`, `gofmt -l`, `go test -race ./...`, `go build` for all four targets, gitleaks. Target < 3 min.
- Manual/E2E: dashboard on the Mac mini, agents on the Mac mini and a Linux box, fresh VM join + `runner add` + a test workflow job lands on it.

## 12. Cut for v0 (deferred)

Webhook ingestion (needs a public URL) · multi-user / SSO / RBAC · Cloudflare/relay remote access · auto TLS · ephemeral/JIT runners and VM-per-job isolation · autoscaling and cloud provisioning (Hetzner API) · cache server / artifact cache metrics · Windows agent · hosted apt repo · Homebrew tap publishing (until public) · alerting (Slack/email) · cost tracking of the hardware itself (amortization inputs) beyond the cloud-cost estimate · log streaming from jobs · runner auto-update management · per-team quotas · `runs-on` migration tooling.

## 13. Build plan (parallel)

0. Lead: repo skeleton — `go.mod`, `cmd/agentsmith` dispatch stubs, `internal/api` types from §5, CI, LICENSE (Apache-2.0), CLAUDE.md/AGENTS.md. Merged first so workers branch from it.
1. **Server core:** store + migrations, auth/sessions/join tokens, agent API, UI API, GitHub poller, analytics.
2. **Web UI:** all pages in §7 against the API in §5 (develop against a `-demo` seed flag that fills the DB with fake data).
3. **Agent:** stats, discovery, `_diag` parsing, heartbeat, join, runner add/remove/adopt, supervision, service install.
4. **Packaging + docs:** GoReleaser, install.sh, nfpm, brew template, README.
5. **Security review** of 1–4, then deploy and VM verification.
