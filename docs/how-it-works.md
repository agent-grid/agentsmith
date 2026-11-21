# How Agent Smith works

Diagrams first. Everything below is read from the code (`cmd/`, `internal/`, `scripts/install.sh`), not from intentions.
Where the code and [SPEC.md](../SPEC.md) differ, this page follows the code; the differences are listed [at the end](#where-the-code-differs-from-specmd).

Example fleet used throughout (placeholders only):

| Name | What it is | Runs |
|---|---|---|
| `mac-1` | Mac mini | dashboard (`agentsmith server`), an agent, one existing GitHub runner |
| `build-1` | Linux box | an agent with two managed runners |
| `vps-1` | Linux VPS | an agent with one managed runner |
| `acme/web`, `acme/api` | watched repos | |

**Contents**

1. [Architecture overview](#architecture-overview)
2. [What runs on one machine](#1-what-runs-on-one-machine)
3. [How the agent watches CPU, RAM, disk and load](#2-how-the-agent-watches-cpu-ram-disk-and-load)
4. [Where things are stored](#3-where-things-are-stored)
5. [Multiple machines](#4-multiple-machines)
6. [Security model in one picture](#5-security-model-in-one-picture)
7. [Where the code differs from SPEC.md](#where-the-code-differs-from-specmd)

---

## Architecture overview

```mermaid
flowchart LR
  subgraph GH["GitHub"]
    API["REST API<br/>runs, jobs, runners,<br/>registration tokens"]
    SVC["Actions service<br/>job queue"]
  end

  subgraph DASH["mac-1: dashboard machine"]
    SRV["agentsmith server<br/>HTTP :7878<br/>JSON API + embedded UI"]
    DB[("agentsmith.db<br/>SQLite WAL")]
    POLL["GitHub poller<br/>every 60 s"]
    JAN["janitor<br/>hourly"]
    SRV --- DB
    POLL --- DB
    JAN --- DB
  end

  subgraph HOST["each CI machine"]
    AG["agentsmith agent<br/>10 s tick"]
    RUN["GitHub runners<br/>Runner.Listener / Worker"]
    AG -. "ps, .runner<br/>(read only)" .-> RUN
    AG -- "starts run.sh<br/>(managed only)" --> RUN
  end

  BR["Browser<br/>admin"] -- "session cookie<br/>/api/ui/*" --> SRV
  AG -- "POST /api/agent/v1/heartbeat<br/>Bearer asa_…" --> SRV
  POLL -- "GET runs / jobs / runners<br/>poll token" --> API
  SRV -- "POST registration-token<br/>provision token (enroll only)" --> API
  RUN -- "long poll for jobs<br/>(runner's own credentials)" --> SVC
```

- One binary, two roles: `agentsmith server` (one machine) and `agentsmith agent` (every CI machine).
- The agent only makes outbound calls: heartbeats to the server. It has no listening port.
- Job data never comes from agents. The server polls GitHub for it, then matches jobs to machines.
- Runners talk to GitHub themselves; Agent Smith never sits in the job path.

---

## 1. What runs on one machine

Example: `mac-1` runs the dashboard, an agent with one managed runner, and an older runner that someone installed by hand with `svc.sh`.

```mermaid
flowchart TB
  subgraph LD["launchd (system domain, /Library/LaunchDaemons)"]
    direction TB
    S1["dev.agentsmith.server<br/>UserName: agentsmith"]
    S2["dev.agentsmith.agent<br/>UserName: runner"]
  end
  subgraph LA["launchd (user domain of ci, ~/Library/LaunchAgents)"]
    S3["actions.runner.acme-web.mac-1-old<br/>(installed by svc.sh, not ours)"]
  end

  subgraph ACC1["OS account: agentsmith (no CI jobs run here)"]
    P1["agentsmith server run --data-dir DIR<br/>listens 127.0.0.1:7878 or tailnet IPv4:7878"]
  end

  subgraph ACC2["OS account: runner (no sudo)"]
    P2["agentsmith agent run<br/>outbound only"]
    W["~/.agentsmith/runners/mac-1-3f9a/run.sh<br/>own session, pid in agentsmith.pid"]
    L1["Runner.Listener"]
    K1["Runner.Worker<br/>(only while a job runs)"]
    W --> L1 --> K1
  end

  subgraph ACC3["OS account: ci (existing runner)"]
    L2["Runner.Listener"]
    K2["Runner.Worker"]
    L2 --> K2
  end

  S1 --> P1
  S2 --> P2
  S3 --> L2
  P2 -- "starts if not alive<br/>max 5 per hour" --> W
  P2 -. "ps -A -ww (observe only)" .-> L2
  P2 -- "heartbeat :7878" --> P1
```

**Processes and services**

| Process | macOS service (root install) | Linux service (root install) | Not root | Account |
|---|---|---|---|---|
| `agentsmith server run --data-dir DIR` | LaunchDaemon `dev.agentsmith.server` | `agentsmith-server.service` | LaunchAgent in `~/Library/LaunchAgents` / `systemctl --user` | `--user` or `SUDO_USER` |
| `agentsmith agent run` | LaunchDaemon `dev.agentsmith.agent` | `agentsmith-agent.service` | same, user scope | the user who ran the installer |
| `run.sh` → `Runner.Listener` → `Runner.Worker` (managed) | none: child of the agent | none: child of the agent | | same account as the agent |
| existing runners | whatever installed them (`actions.runner.<scope>.<name>`) | same | | their own account |

- launchd plists: `KeepAlive`, `RunAtLoad`, `AbandonProcessGroup` (managed runners survive an agent restart).
- systemd units: `Restart=always`, `RestartSec=5s`, `KillMode=process` (same reason).
- The server unit also sets `Umask 077` (`UMask=0077` on Linux).
- Managed runners refuse to run as root (`runner add` checks `geteuid`).
- `install.sh --join` picks the agent service type: system service when `sudo -n` works and root owns the binary, else a user service.
- A macOS LaunchAgent only runs while that user is logged in; a Linux user service needs `loginctl enable-linger`.

**Files and ports**

| What | Where |
|---|---|
| Binary | `/usr/local/bin/agentsmith` (sudo if needed), else `~/.local/bin/agentsmith`; services run the symlink-resolved path |
| Server data dir | `--data-dir`, else `$AGENTSMITH_HOME/server`, else `/var/lib/agentsmith` as root, else `~/.agentsmith/server` |
| Agent home | `$AGENTSMITH_HOME`, else `~/.agentsmith` (for example `/home/runner/.agentsmith`) |
| Unit files | `/Library/LaunchDaemons/dev.agentsmith.<role>.plist`, `/etc/systemd/system/agentsmith-<role>.service`, or the per-user equivalents |
| Server port | TCP 7878. Default bind `127.0.0.1:7878`. `server init --tailscale` binds the address from `tailscale ip -4`, port 7878 |
| Agent port | none |
| Runner port | none; runners poll GitHub over HTTPS |

---

## 2. How the agent watches CPU, RAM, disk and load

**One tick, every 10 seconds** (`internal/agent/loop.go`)

```mermaid
flowchart TB
  T(["ticker: every 10 s"]) --> R["reload agent.json<br/>if mtime or inode changed"]
  R --> PS["ps -A -ww -o pid=,ppid=,user=,args=<br/>(5 s timeout)"]
  PS -- ok --> SN["snapshot runners<br/>.runner, observe entries,<br/>systemd units (Linux)"]
  SN --> KP["keeper: start run.sh for<br/>dead managed runners"]
  PS -- "fails" --> NR["runners_ok = false<br/>runner counts = null<br/>keeper skipped"]
  KP --> ST["sample stats"]
  NR --> ST
  ST --> Q["append to queue<br/>(max 60, oldest dropped)"]
  Q --> HB["POST heartbeat<br/>host + queued samples + runners"]
  HB -- "2xx" --> CLR["clear queue"]
  HB -- "401" --> REV["mark revoked:<br/>stop sending until<br/>agent.json changes"]
  HB -- "other error" --> KEEP["keep queue for next tick"]
```

**What each number comes from**

| Field | Function (`internal/stats`) | macOS source | Linux source |
|---|---|---|---|
| `cpu_pct` | `cpu.TimesWithContext` (all cores), delta since the previous tick | `host_statistics(HOST_CPU_LOAD_INFO)` via libSystem (purego, no cgo); fallback `/usr/bin/top -l 1 -n 0` "% idle" | `/proc/stat`; no fallback |
| `load1/5/15` | `load.AvgWithContext` | `sysctl vm.loadavg` | `/proc/loadavg`, fallback `sysinfo(2)` |
| `mem_used` | `mem.VirtualMemoryWithContext` | `host_statistics` (VM stats) + `sysctl` | `/proc/meminfo` |
| `swap_used` | `mem.SwapMemoryWithContext` | `sysctl vm.swapusage` | `/proc/meminfo`, `/proc/vmstat` |
| `disk_total`, `disk_used` | `disk.UsageWithContext(agent home)` | `statfs(2)` on the agent home's volume | `statfs(2)` |
| `runners_online`, `runners_busy` | from the same tick's `ps` | `Runner.Listener` present / has a `Runner.Worker` child | same |
| host facts | `hostFacts()` | `os.Hostname`, `runtime.GOOS/GOARCH`, `cpu.Counts`, `sysctl machdep.cpu.brand_string`, kernel version, uptime | same functions, `/proc` |

- CPU % = `100 × (1 − Δidle ÷ Δtotal)` over the 10 s since the last tick, where idle includes iowait.
- On the first tick the counters may not have moved; the sampler waits 100 ms and reads again.
- If any stat read fails, that tick has no sample; the heartbeat still goes out with the queue.

**Heartbeat sequence**

```mermaid
sequenceDiagram
  autonumber
  participant A as agent (mac-1)
  participant S as server :7878
  participant D as agentsmith.db
  participant P as attribution

  A->>A: tick: ps, snapshot, keeper, sample
  A->>S: POST /api/agent/v1/heartbeat<br/>Authorization: Bearer asa_…
  S->>D: machine_id = lookup sha256(asa_…)
  alt unknown or revoked
    S-->>A: 401
    A->>A: stop sending (keeps ticking)
  else known
    S->>S: validate: body ≤ 256 KiB, ≤ 120 samples,<br/>≤ 128 runners, strings ≤ 256 B
    S->>D: UPDATE machines: host facts,<br/>last_seen_at = server receipt time
    S->>D: INSERT OR IGNORE samples<br/>(keep t within now−7 d … now+5 min)
    opt runners_ok and sent_at ≥ stored runners_sent_at
      S->>D: replace this machine's runners rows
    end
    opt a runner appeared or its name, scope or id changed
      S->>P: retry attribution of jobs from the last 72 h
    end
    S-->>A: 200 {server_time}
  end
```

**What a heartbeat carries** (`api.Heartbeat`)

| Field | Contents |
|---|---|
| `sent_at` | agent clock; a runner snapshot older than the stored one is ignored |
| `host` | hostname, os, arch, cpu_model, cores, mem_total, kernel, uptime_s, agent_version |
| `samples[]` | every sample since the last successful send (1 normally, up to 60) |
| `runners_ok` | false when `ps` failed, more than 128 runners, or the body would pass 256 KiB |
| `runners[]` | per runner: `root_hash`, name, scope, `github_runner_id`, listener, busy, managed, failing, version and labels (managed only) |

- Never sent: runner paths (only `root_hash` = first 12 hex of SHA-256 of the path), process args, `.credentials`, `.env`, job logs.
- Online = a heartbeat received in the last 30 s (`store.OnlineAfter`).

---

## 3. Where things are stored

```mermaid
flowchart LR
  subgraph SD["server data dir (0700)"]
    SJ["server.json (0600)<br/>listen, public_url,<br/>plain_http_ok, tls paths"]
    subgraph DBF["agentsmith.db (0600), SQLite WAL"]
      direction TB
      T1["machines · runners · samples"]
      T2["repos · runs · jobs · gh_runners"]
      T3["join_tokens · sessions<br/>(SHA-256 hashes only)"]
      T4["secrets<br/>github_token, github_provision_token"]
      T5["settings<br/>watch list, poll interval,<br/>merges target, admin bcrypt"]
      T6["state<br/>poll status, request budget,<br/>listing cursors"]
      T7["schema_migrations"]
    end
    DIST["dist/ (optional)<br/>binaries, checksums.txt, install.sh"]
  end

  subgraph AH["agent home ~/.agentsmith (0700)"]
    AJ["agent.json (0600)<br/>server_url, machine_id,<br/>agent_token asa_…, managed, observe"]
    RD["runners/NAME/<br/>GitHub runner files,<br/>agentsmith.pid, agentsmith-run.log"]
    CA["cache/<br/>runner tarball, deleted after install"]
    LG["logs/agent.log (macOS)"]
    LK[".agent.lock · .config.lock · .join.lock"]
  end

  subgraph SL["server logs"]
    SLG["macOS: ~/.agentsmith/logs/server.log<br/>of the service account<br/>Linux: journal"]
  end

  AJ -- "heartbeat" --> T1
  T4 -- "poll token" --> GHA["GitHub API"]
  GHA --> T2
```

**Credentials and tokens**

| Credential | Stored where | Form | Permissions |
|---|---|---|---|
| Admin password | `settings` row `admin_password_bcrypt` | bcrypt, cost 12 | db file 0600, dir 0700 |
| Session id (`as_session` cookie) | `sessions.hash` | SHA-256 hex | |
| Join token `asj_…` | `join_tokens.hash` | SHA-256 hex, `expires_at`, `uses_left`, optional runner spec | |
| Agent credential `asa_…` | server: `machines.token_hash` (SHA-256)<br/>machine: `agent.json` `agent_token` (plain) | | `agent.json` 0600 in a 0700 dir; the agent refuses to load any other mode |
| GitHub poll token | `secrets` key `github_token` | plain text | db file 0600 |
| GitHub provision token | `secrets` key `github_provision_token` | plain text | db file 0600 |
| Runner registration token | nowhere: in memory, passed to `config.sh` via `ACTIONS_RUNNER_INPUT_TOKEN` | | output is masked |
| Runner's own GitHub credentials | `runners/NAME/.credentials*` (written by GitHub's `config.sh`) | | Agent Smith never opens them |

**Retention**

| Data | Kept for | Removed by |
|---|---|---|
| `samples` | 7 days | hourly janitor, plus heartbeats drop older samples |
| `sessions` | 14 days | janitor (expired), logout, `server passwd` |
| `join_tokens` | until expired or used up (TTL default 1 h, max 7 days) | janitor |
| `runs`, `jobs`, `gh_runners`, `repos` | forever (no cleanup in the code) | |
| `machines` | forever; revoke sets `revoked_at`, clears `token_hash`, deletes its `runners` rows | |
| agent sample queue | in memory, 60 samples (10 min) | dropped oldest first |
| `agentsmith-run.log`, `agent.log`, `server.log` | no rotation in the code | |

**Never leaves the machine**

- Runner paths (only `root_hash`), process command lines, users of other runners' processes.
- `.credentials*`, `.env`, `.path`, `_diag` of any runner: never opened.
- Job logs and job contents: the agent never reads them.
- The GitHub tokens: no API returns them; Settings shows only "configured".
- Logs: the server logger masks `asj_`, `asa_`, `gh[pousr]_`, `github_pat_`; registration tokens are never passed to a logger.

---

## 4. Multiple machines

**Topology**

```mermaid
flowchart TB
  subgraph NET["encrypted overlay: Tailscale or WireGuard<br/>(a plain LAN needs TLS)"]
    subgraph M1["mac-1 (macOS)"]
      SRV["agentsmith server :7878"]
      A1["agent"]
      R1["mac-1-3f9a (managed)<br/>mac-1-old (observed)"]
      A1 --- R1
    end
    subgraph M2["build-1 (Linux)"]
      A2["agent"]
      R2["build-1-0c4e, build-1-77d1<br/>(managed)"]
      A2 --- R2
    end
    subgraph M3["vps-1 (Linux)"]
      A3["agent"]
      R3["vps-1-a2b0 (managed)"]
      A3 --- R3
    end
    A1 -- "heartbeat 10 s" --> SRV
    A2 -- "heartbeat 10 s" --> SRV
    A3 -- "heartbeat 10 s" --> SRV
    BR["admin browser"] --> SRV
  end
  SRV -- "poll 60 s" --> GH["GitHub API"]
  R1 -- "HTTPS long poll" --> GHS["GitHub Actions service"]
  R2 --> GHS
  R3 --> GHS
```

**Joining a machine**

```mermaid
sequenceDiagram
  autonumber
  actor Ad as admin
  participant UI as dashboard UI
  participant S as server
  participant GH as GitHub API
  participant N as new machine (vps-1)

  Ad->>UI: Settings → Add machine<br/>(optional runner spec: repo, labels, count)
  UI->>S: POST /api/ui/join-tokens
  S->>S: store sha256(asj_…), expiry, uses<br/>runner spec forces 1 use, ≤ 1 h
  S-->>UI: one-line command, shown once
  Ad->>N: curl PUBLIC_URL/install.sh | AGENTSMITH_JOIN_TOKEN=asj_… sh -s -- --join PUBLIC_URL
  N->>S: GET /install.sh (AGENTSMITH_BASE_URL preset to PUBLIC_URL/dl)
  N->>S: GET /dl/agentsmith-linux-amd64, /dl/checksums.txt
  N->>N: verify SHA-256, install binary
  N->>S: agentsmith join, token on stdin<br/>POST /api/agent/v1/enroll {join_token, host}
  opt token has a runner spec
    S->>GH: POST /repos/acme/web/actions/runners/registration-token
    GH-->>S: registration token (short-lived)
  end
  S->>S: one transaction: check and decrement uses,<br/>create machine m_…, store sha256(asa_…)
  S-->>N: {machine_id, agent_token asa_…, provision?}
  N->>N: write agent.json (0600)
  opt provision present
    N->>GH: download actions/runner, verify digest
    N->>GH: config.sh (token via env), creates runners/NAME
  end
  N->>N: agentsmith service install agent
  N->>S: first heartbeat within 10 s
```

- A GitHub refusal to mint the registration token answers 502 and does not consume the join token.
- If enroll succeeds but the runner fails, `install.sh` still installs the agent service and prints the `runner add` command.

**A job, end to end**

```mermaid
sequenceDiagram
  autonumber
  participant GH as GitHub Actions
  participant L as Runner.Listener (build-1)
  participant A as agent (build-1)
  participant S as server
  participant P as poller
  participant D as agentsmith.db
  participant B as browser

  GH->>GH: workflow run created, job queued<br/>runs-on: [self-hosted, linux, x64]
  L->>GH: long poll picks the job
  L->>L: spawns Runner.Worker
  A->>A: next tick: worker child seen → busy
  A->>S: heartbeat: runner busy, runners_busy = 1
  loop every poll_interval_s (default 60 s)
    P->>GH: GET /repos/acme/web/actions/runs?created=FROM..TO&per_page=100
    P->>GH: GET /actions/runs/ID/jobs?filter=all&per_page=100 (changed runs)
    P->>D: upsert runs, jobs (runner_id, runner_name, runner_group_name)
    P->>D: attribute jobs of that run to a machine
  end
  B->>S: GET /api/ui/overview, /jobs (every 10–30 s)
  S->>D: read jobs, machines, samples
  S-->>B: job with machine, queue time, duration
```

**Attribution: which machine ran a job** (`store.resolveJobs`)

```mermaid
flowchart TB
  J["job from GitHub<br/>runner_id, runner_name, runner_group_name"] --> C{"agent-reported runner with<br/>scope = job's repo or its owner<br/>on a non-revoked machine"}
  C -- "same github_runner_id<br/>on exactly 1 machine" --> F["machine_id = it<br/>ran_on = fleet"]
  C -- "no id match; same runner_name,<br/>one ID side unknown,<br/>exactly 1 machine seen in last 72 h" --> F
  C -- "no match or conflict" --> G{"runner fields"}
  G -- "all empty" --> E["ran_on = '' (not picked up yet)"]
  G -- "group = GitHub Actions" --> H["ran_on = hosted"]
  G -- "anything else" --> O["ran_on = other"]
```

- Runs on every jobs sync, inside the same transaction.
- Re-run for unattributed jobs from the last 72 h whenever a heartbeat changes a machine's runner set.
- If GitHub later reports a different runner for a job, its attribution is cleared and redone.

**What the server polls from GitHub** (`internal/server/poller.go`)

| Call | When |
|---|---|
| `GET /repos/{o}/{r}/actions/runs?created=FROM..TO&per_page=100` | every cycle; window = last 24 h; split in half while a slice hits GitHub's 1,000-result cap |
| same, older window | first sight of a repo: `backfill_hours` (default 72, max 168) back, listed slowly, ≤ 8 requests per cycle |
| `GET …/actions/runs/{id}` | stored runs not completed that fell out of the 24 h window |
| `GET …/actions/runs/{id}/jobs?filter=all&per_page=100` | each run whose `updated_at` or `run_attempt` changed since its last full jobs sync |
| `GET /repos/{o}/{r}` | default branch, once a day |
| `GET …/actions/runners?per_page=100` | cycles 1, 6, 11, … (every 5th); 403/404 is recorded and ignored |
| `POST …/actions/runners/registration-token` | only at enroll with a runner spec |

- Cycle interval: `poll_interval_s`, default 60, allowed 30–3600; saving settings or a token wakes the poller at once.
- Own cap: 1,200 requests per token per rolling hour. Pauses when GitHub's `x-ratelimit-remaining` ≤ 1,000.
- `Retry-After` or `remaining: 0` sets `next_retry_at`; secondary limits back off 1, 2, 4 … 15 min.
- A run whose jobs sync failed retries after 1 min, 5 min, 15 min, then hourly.
- Status (`last_success_at`, `next_retry_at`, `last_error`, `rate_remaining`) is shown on Overview.

**When something goes offline**

| Event | What happens |
|---|---|
| Agent cannot reach the server | samples queue in memory (60 = 10 min), oldest dropped; runners keep running; keeper keeps restarting managed runners |
| Machine powered off or partitioned | after 30 s without a heartbeat it shows offline; its last runner rows stay; jobs keep id-based attribution, name-based only within 72 h of last contact |
| Server down | agents log "heartbeat failed" and retry every 10 s; jobs still run on GitHub; on restart the poller lists the last 24 h and refetches stored unfinished runs |
| Server down more than 24 h | re-runs of runs created more than 24 h ago are not picked up |
| GitHub rate limit or outage | poller pauses until the reset; status shows `next_retry_at` and `last_error` |
| `ps` fails on a machine | `runners_ok: false`; server keeps the previous runner set; counts null; keeper idle |
| Managed runner keeps dying | at most 5 starts per hour, then `failing` until the agent restarts or `runner add/remove` touches it |
| Machine revoked | credential hash cleared, runner rows deleted; agent gets 401 and stops sending (process keeps running, so do its managed runners) |

---

## 5. Security model in one picture

```mermaid
flowchart LR
  subgraph CL["clients"]
    AD(["admin browser"])
    NM(["new machine<br/>install.sh + join"])
  end
  subgraph M["CI machine: one OS account, no sudo"]
    AG(["agent<br/>agent.json holds asa_"])
    RN(["managed runner"])
    JOB(["CI job"])
    AG -- "registration token<br/>env to config.sh" --> RN
    RN --> JOB
    JOB -. "can read and rewrite agent.json,<br/>tamper with sibling runners" .-> AG
  end
  subgraph S["agentsmith server: its own OS account"]
    UI["/api/ui/*<br/>session required"]
    DB[("agentsmith.db<br/>secrets: GitHub tokens")]
    EN["/api/agent/v1/enroll"]
    PUB["/healthz, /install.sh, /dl/*<br/>no auth"]
    HB["/api/agent/v1/heartbeat"]
    UI -- "tokens write-only" --> DB
    HB -- "machine id from<br/>sha256 of asa_" --> DB
  end
  subgraph G["GitHub"]
    GHA["REST API"]
    GHS["Actions service"]
  end
  AD -- "as_session cookie<br/>14 days" --> UI
  NM -- "asj_ join token<br/>asa_ returned once" --> EN
  NM -- "no credential" --> PUB
  AG -- "Bearer asa_<br/>own machine only" --> HB
  DB -- "poll token<br/>Actions read" --> GHA
  DB -- "provision token<br/>Administration write" --> GHA
  RN -- "runner credentials" --> GHS
```

| Credential | Format | Who holds it | Can | Cannot | Lifetime |
|---|---|---|---|---|---|
| Admin password | 24 chars, printed once by `server init` | the admin | log in to the UI | | until `server passwd` |
| Admin session | 32 random bytes in `as_session` | the browser | everything under `/api/ui/*`: settings, GitHub tokens (write-only), join tokens, rename, revoke | read GitHub tokens back | 14 days, or logout |
| Join token | `asj_` + 32 random bytes | the pasted command | enroll one machine; with a runner spec, also get one registration token for that repo | send heartbeats, read anything | default 1 use and 1 h; up to 50 uses / 7 days without a runner spec |
| Agent credential | `asa_` + 32 random bytes | `agent.json` on one machine | heartbeats for its own machine (machine id comes from the credential) | read dashboard data, mint GitHub tokens, act as another machine | until revoked |
| GitHub poll token | PAT | `secrets.github_token` | list runs, jobs, runners of watched repos; fallback for registration tokens | | until replaced or deleted |
| GitHub provision token | PAT, optional | `secrets.github_provision_token` | mint runner registration tokens | | until replaced or deleted |
| Registration token | from GitHub | memory of `agentsmith join` / `runner add` | register one runner with `config.sh` | | about 1 h (GitHub) |

**Browser boundary**

- `/api/ui/*` needs a session, except `POST /api/ui/login`.
- State-changing requests need `Content-Type: application/json` and an `Origin` equal to `public_url` or the request's own `scheme://Host`; otherwise 403.
- Login: 5 failures per 5 min per client IP, then 429.
- Tokens are compared by looking up their SHA-256 hash; a missing password hash still costs one bcrypt compare.
- Headers: `nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, CSP `default-src 'self'`.

**Transport**

- Plain HTTP only over an encrypted overlay (Tailscale, WireGuard). A plain LAN, even a trusted one, needs TLS (`--tls-cert`, `--tls-key`).
- `server init` and `server run` refuse a non-loopback plain-HTTP address unless `--tailscale` or `--insecure-http` approved it; join tokens are refused the same way.
- Agents refuse plain HTTP to a non-loopback server unless enrolled with `--allow-http`; HTTPS certificates are always verified.
- Plain-HTTP agent requests bypass any configured proxy.

**Trust domains**

- A self-hosted runner executes whatever a workflow says, as the runner's OS user.
- Never attach runners to public repos that run workflows on fork PRs.
- Server account: holds the database. No CI job should run as it. Keep the server binary, data dir and service files unwritable by any account that runs jobs.
- Agent account = runner account = one trust domain. A job there can read and rewrite `agent.json`, replace runner files and interfere with sibling managed runners on that account, including their credentials and later jobs.
- Sibling runners can serve different repos, so put runners for different repos (or different trust levels) under different OS accounts or machines.
- What a job gains from Agent Smith itself stops at forged heartbeats for that one machine. Keep this account without sudo.
- `/install.sh` and `/dl/*` are unauthenticated and trust the same network path as the dashboard.

---

## Where the code differs from SPEC.md

| Topic | SPEC.md says | Code does |
|---|---|---|
| Server data dir default | `~/.agentsmith/server`, or `/var/lib/agentsmith` when root | `$AGENTSMITH_HOME/server` first, then those (`cli_config.go`) |
| Tables | lists 12 tables | also a `state` table: poll status, request budget per token, listing cursors, branch refresh times (`schema.go`) |
| Admin password | "stores bcrypt" | stored in the `settings` table as `admin_password_bcrypt` |
| Run listing query | `created=>={now − 24 h}` | `created=FROM..TO` slices, persisted between cycles |
| Backfill | first sight lists `backfill_hours` | live 24 h window each cycle; older history listed separately with at most 8 requests per cycle |
| Request budget | "one request budget per token" | 1,200 requests per token per rolling hour, plus a pause when GitHub reports ≤ 1,000 remaining |
| Failed jobs sync | retried next cycle | retried after 1 min, 5 min, 15 min, then hourly |
| Attribution retry | when a machine reports a runner for the first time | whenever a heartbeat adds a runner or changes a runner's name, scope or id |
| Attribution by name | one machine reports that name with a compatible scope | also only machines seen in the last 72 h, and only when one side lacks a runner id |
| Stats fallbacks | gopsutil, shell fallbacks otherwise | one fallback only: macOS CPU via `top -l 1 -n 0`; Linux has none |
| `runners_ok: false` | when `ps` fails | also when more than 128 runners or the heartbeat would exceed 256 KiB |
| Revoke | agent gets 401 and stops sending | agent process keeps running and keeps managed runners alive; it resumes if `agent.json` changes |
| Logs redaction | a redactor masks tokens | only the server logger uses `internal/redact`; the agent uses `log.Print` with fixed messages and never logs tokens |
| Retention | raw samples 7 days | samples 7 days; runs, jobs, machines and logs are never cleaned up |
| Constant-time comparisons | "Constant-time comparisons" | no `crypto/subtle`; session, join and agent tokens are matched by SHA-256 hash lookup in SQLite, and the password by bcrypt |
