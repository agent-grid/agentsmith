# How AgentSmith works

How AgentSmith works, diagrams first: one machine, many machines, storage and security. Read from the code, not from intentions.

- Sources: `cmd/`, `internal/`, `scripts/install.sh`.
- Where the code and [SPEC.md](../SPEC.md) differ, this page follows the code. Differences are listed [at the end](#where-the-code-differs-from-specmd).
- Diagrams are simplified. The code is the reference for exact limits and edge cases.

**Example fleet** (placeholders only)

| Name | What it is | Runs |
|---|---|---|
| `mac-1` | Mac mini | dashboard (`agentsmith server`), an agent with one managed runner (`mac-1-3f9a`), one existing runner (`mac-1-old`) |
| `build-1` | Linux box | an agent with two managed runners |
| `vps-1` | Linux VPS | an agent with one managed runner |
| `acme/web`, `acme/api` | watched repos | |

## 🧭&nbsp;Architecture overview

```mermaid
flowchart LR
  subgraph GH["GitHub"]
    API["REST API<br/>runs, jobs, runners,<br/>registration tokens"]
    SVC["Actions service<br/>job queue"]
  end

  subgraph DASH["mac-1: dashboard machine"]
    SRV["agentsmith server<br/>HTTP :7878<br/>JSON API + embedded UI"]
    DB[("agentsmith.db<br/>SQLite WAL")]
    POLL["GitHub poller<br/>~60 s between cycles"]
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
  SRV -- "POST registration-token: at enroll (provision token, else poll token)<br/>and per machine for Run this repo on my fleet (pasted or remembered token only)" --> API
  RUN -- "long poll for jobs<br/>(runner's own credentials)" --> SVC
```

- One binary, two roles: `agentsmith server` (one machine) and `agentsmith agent` (every CI machine).
- The agent only calls out: heartbeats to the server. No listening port.
- Job data never comes from agents. The server polls GitHub, then matches jobs to machines.
- Runners talk to GitHub themselves. AgentSmith never sits in the job path.

---

## 💻&nbsp;1. What runs on one machine

```mermaid
flowchart TB
  subgraph ACC1["OS account: agentsmith (no CI jobs run here)"]
    P1["agentsmith server run --data-dir DIR<br/>LaunchDaemon dev.agentsmith.server<br/>listens on loopback or the tailnet IPv4, port 7878"]
  end

  subgraph ACC2["OS account: runner (no sudo)"]
    P2["agentsmith agent run<br/>LaunchDaemon dev.agentsmith.agent<br/>outbound only"]
    W["~/.agentsmith/runners/mac-1-3f9a/run.sh<br/>own session, pid in agentsmith.pid"]
    L1["Runner.Listener"]
    K1["Runner.Worker<br/>(only while a job runs)"]
    W -. "via run-helper.sh" .-> L1
    L1 --> K1
  end

  subgraph ACC3["OS account: ci (existing runner, not ours)"]
    S3["LaunchAgent actions.runner.acme-web.mac-1-old<br/>(installed by svc.sh)"]
    L2["Runner.Listener"]
    K2["Runner.Worker"]
    S3 -. "via runsvc.sh" .-> L2
    L2 --> K2
  end

  P1 ~~~ P2
  P2 -- "heartbeat :7878" --> P1
  P2 -- "starts if not alive<br/>max 5 attempts per hour" --> W
  P2 -. "ps -A -ww (observe only)" .-> L2
```

**Processes and services**

| Process | macOS service (root install) | Linux service (root install) | Not root | Account |
|---|---|---|---|---|
| `agentsmith server run --data-dir DIR` | LaunchDaemon `dev.agentsmith.server` | `agentsmith-server.service` | LaunchAgent in `~/Library/LaunchAgents` / `systemctl --user` | `--user` or `SUDO_USER` |
| `agentsmith agent run` | LaunchDaemon `dev.agentsmith.agent` | `agentsmith-agent.service` | same, user scope | `--user` or `SUDO_USER`; the installer passes its own user |
| managed: `run.sh` → `run-helper.sh` → `Runner.Listener` → `Runner.Worker` | none: started by the agent | none: started by the agent | | same account as the agent |
| existing runners | whatever installed them (`svc.sh`: LaunchAgent `actions.runner.<scope>.<name>`) | `actions.runner.<scope>.<name>.service` | | their own account |

- launchd plists: `KeepAlive`, `RunAtLoad`, `AbandonProcessGroup` (managed runners survive an agent restart).
- systemd units: `Restart=always`, `RestartSec=5s`, `KillMode=process` (same reason).
- The server unit also sets `Umask 077` (`UMask=0077` on Linux).
- `runner add` refuses to run as root.
- `install.sh --join` chooses a system or user service for the agent.
- A macOS LaunchAgent runs only while that user is logged in.
- A Linux user service needs `loginctl enable-linger` to start without a login and survive logout.

**Files and ports**

| What | Where |
|---|---|
| Binary | `/usr/local/bin/agentsmith` (sudo if needed), else `~/.local/bin/agentsmith`; services run the symlink-resolved path |
| Server data dir (CLI) | `--data-dir`, else `$AGENTSMITH_HOME/server`, else `/var/lib/agentsmith` as root, else `~/.agentsmith/server` |
| Server data dir (`service install server`) | `--data-dir`, else the service account's default (`/var/lib/agentsmith` for root, else `~/.agentsmith/server`), passed explicitly |
| Agent home | `$AGENTSMITH_HOME`, else `~/.agentsmith` (for example `/home/runner/.agentsmith`) |
| Unit files | `/Library/LaunchDaemons/dev.agentsmith.<role>.plist`, `/etc/systemd/system/agentsmith-<role>.service`, or the per-user equivalents |
| Server port | TCP 7878. Default bind: IPv4 loopback. `server init --tailscale` binds the address from `tailscale ip -4` |
| Agent port | none |
| Runner port | none; runners poll GitHub over HTTPS |

---

## 📊&nbsp;2. How the agent watches CPU, RAM, disk and load

**One tick, every 10 seconds** (`internal/agent/loop.go`)

```mermaid
flowchart TB
  T(["ticker: every 10 s"]) --> R["reload agent.json<br/>if it changed"]
  R --> PS["ps -A -ww -o pid=,ppid=,user=,args="]
  PS -- ok --> SN["snapshot runners<br/>.runner, observe entries,<br/>systemd units (Linux)"]
  SN --> KP["keeper: start run.sh for<br/>dead managed runners"]
  PS -- "fails" --> NR["runners_ok = false<br/>runner counts = null<br/>keeper skipped"]
  KP --> ST["sample stats"]
  NR --> ST
  ST --> Q["append to queue<br/>(max 60, oldest dropped)"]
  Q --> RV{"revoked?"}
  RV -- "no" --> HB["POST heartbeat<br/>host + queued samples + runners"]
  RV -- "yes" --> SKIP["skip the POST"]
  HB -- "heartbeat accepted" --> CLR["clear queue"]
  HB -- "401" --> REV["mark revoked"]
  HB -- "other error" --> KEEP["keep queue for next tick"]
```

- Revoked: the agent keeps sampling and supervising managed runners, but skips the POST until `agent.json` brings a new token, machine id or server URL.

**What each number comes from**

| Field | Function (`internal/stats`) | macOS source | Linux source |
|---|---|---|---|
| `cpu_pct` | `cpu.TimesWithContext` (all cores) | `host_statistics(HOST_CPU_LOAD_INFO)` via libSystem (purego, no cgo); fallback `/usr/bin/top -l 1 -n 0` | `/proc/stat`; no fallback |
| `cpu` (read every second) | `newCPUReader()` | `host_processor_info` via libSystem (purego, no cgo) | `/proc/stat` |
| `pressure` | `readPressure()` | `sysctl kern.memorystatus_vm_pressure_level`, `host_statistics64`, thermal notification (purego, no cgo) | `/proc/pressure/{cpu,memory,io}`, `/proc/vmstat` |
| `load1/5/15` | `load.AvgWithContext` | `sysctl vm.loadavg` | `/proc/loadavg`, fallback `sysinfo(2)` |
| `mem_used` | `mem.VirtualMemoryWithContext` | `host_statistics` (VM stats) + `sysctl` | `/proc/meminfo` |
| `swap_used` | `mem.SwapMemoryWithContext` | `sysctl vm.swapusage` | `sysinfo(2)` |
| `disks` | `disk.PartitionsWithContext`, then `disk.UsageWithContext` per data disk (SPEC.md §3.3) | `getfsstat(2)`, `statfs(2)` | `/proc/1/mountinfo`, `statfs(2)` |
| `disk_total`, `disk_used` | `disk.UsageWithContext(agent home)` | `statfs(2)` on the agent home's volume | `statfs(2)` |
| `runners_online`, `runners_busy` | from the same tick's `ps` | `Runner.Listener` present / has a `Runner.Worker` | same |
| host facts (best effort) | `hostFacts()` | hostname, OS, arch, cores, CPU model, kernel, uptime | same |

- CPU % = non-idle share of CPU time between two counter reads, clamped to 0–100.
- `cpu` sums up the readings of each second: max, saturated share (95% busy or more), user/system/iowait/steal, per-core average and max, and the run queue on Linux. If they fail, only `cpu` is left out.
- If the CPU, load, memory, swap or disk read fails, that tick adds no sample; the heartbeat still goes out with the queue. A failed or slow `disks` read only leaves `disks` out.

**Heartbeat sequence** (simplified)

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
    A->>A: skip future POSTs, keep sampling and supervising
  else known
    S->>S: validate size and count limits
    S->>D: one transaction: host facts, last_seen_at (server time),<br/>new samples, runner set (if runners_ok and not older)
    opt a runner appeared or its name, scope or id changed
      S->>P: retry attribution of recent unattributed jobs
    end
    S-->>A: 200 {server_time}
  end
```

**What a heartbeat carries** (`api.Heartbeat`)

| Field | Contents |
|---|---|
| `sent_at` | agent clock; a runner snapshot older than the stored one is ignored |
| `host` | hostname, os, arch, cpu_model, cores, mem_total, swap_total, kernel, uptime_s, agent_version |
| `samples[]` | every sample since the last successful send (1 normally, up to 60) |
| `runners_ok` | false when `ps` failed, more than 128 runners, or the body would pass 256 KiB |
| `runners[]` | per runner: `root_hash`, name, scope, `github_runner_id`, listener, busy, managed, failing, version and labels (managed only), and `service_state` (`disabled` or `enabled`) for an observed runner without a listener |

- Never sent: runner paths (only `root_hash`, a short SHA-256 of the path), process args, `.credentials`, `.env`, job logs.
- Online = a heartbeat received in the last 30 s.

---

## 📦&nbsp;3. Where things are stored

```mermaid
flowchart LR
  subgraph SD["server data dir (0700)"]
    SJ["server.json (0600)<br/>listen, public_url,<br/>plain_http_ok, tls paths"]
    subgraph DBF["agentsmith.db (0600), SQLite WAL"]
      direction TB
      T1["machines · runners · samples"]
      T2["repos · runs · jobs · gh_runners"]
      T3["join_tokens · sessions<br/>(SHA-256 hashes only)"]
      T4["secrets<br/>github_token, github_provision_token,<br/>burst_azure_client_secret, burst_github_token"]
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

  AP(["agent process"]) -- "reads config<br/>and credential" --> AJ
  AP -- "heartbeat" --> T1
  T4 -- "poll token<br/>(bearer to GitHub)" --> GHA["GitHub API"]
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
| Azure client secret and GitHub token for on-demand VMs (optional; no request carries them yet) | `secrets` keys `burst_azure_client_secret`, `burst_github_token` | plain text | db file 0600 |
| Credential for the GitHub App token URL | `secrets` key `github_token_url_credential` | plain text | db file 0600 |
| GitHub App installation token | nowhere: in the server's memory only | | |
| Runner registration token | nowhere: in memory, passed to `config.sh` via `ACTIONS_RUNNER_INPUT_TOKEN` | | output is masked |
| Runner's own GitHub credentials | `runners/NAME/.credentials*` (written by GitHub's `config.sh`) | | AgentSmith never opens them |

**Retention**

| Data | Kept for | Removed by |
|---|---|---|
| `samples`, `queue_samples` | 7 days | hourly cleanup saves runner and waiting counts before deleting the readings |
| `runner_hours`, `queue_hours` | 90 days including the raw week | hourly cleanup |
| `sessions` | 14 days | janitor (expired), logout, `server passwd`, `server init --force` |
| `join_tokens` | until expired or used up | janitor |
| `runs`, `jobs`, `repos` | forever (no cleanup in the code) | |
| `gh_runners` | until the next runner-list refresh | replaced on refresh |
| `machines` | forever; revoke sets `revoked_at`, clears `token_hash`, deletes its `runners` rows | |
| agent sample queue | in memory, up to 60 samples | dropped oldest first |
| `agentsmith-run.log` | until `runner remove` deletes the runner dir; no rotation | |
| `agent.log`, `server.log` | no rotation in the code | |

**What stays on the machine**

- Runner paths (only `root_hash`), process command lines, users of other runners' processes.
- `.credentials*`, `.env`, `.path`, `_diag` of any runner: never opened.
- Job logs and job contents: the agent never reads them.
- GitHub tokens: sent only to GitHub, as a bearer token; no UI or API response returns them (Settings shows only "configured").
- Logs: the server logger masks `asj_`, `asa_`, `gh[pousr]_`, `github_pat_`; registration tokens are never passed to a logger.

---

## 🧰&nbsp;4. Multiple machines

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
  SRV -- "poll ~60 s" --> GH["GitHub API"]
  R1 -- "HTTPS long poll" --> GHS["GitHub Actions service"]
  R2 --> GHS
  R3 --> GHS
```

**Joining a machine** (simplified)

```mermaid
sequenceDiagram
  autonumber
  actor Ad as admin
  participant UI as dashboard UI
  participant S as server
  participant GH as GitHub API
  participant N as new machine (vps-1)

  Ad->>UI: Machines → Add machine<br/>(optional runner spec: repo, labels, count)
  UI->>S: POST /api/ui/join-tokens
  S->>S: store sha256(asj_…), expiry, uses<br/>runner spec forces 1 use, ≤ 1 h
  S-->>UI: install command, shown once
  Ad->>N: run the command copied from Machines → Add machine
  N->>S: GET /install.sh (AGENTSMITH_BASE_URL preset to PUBLIC_URL/dl)
  N->>S: GET /dl/agentsmith-linux-amd64, /dl/checksums.txt
  N->>N: verify SHA-256, install binary
  N->>S: agentsmith join (one-shot), token on stdin<br/>POST /api/agent/v1/enroll {join_token, host}
  S->>S: validate join token
  opt token has a runner spec
    S->>S: check runner spec, repo still watched
    S->>GH: POST /repos/acme/web/actions/runners/registration-token
    GH-->>S: registration token (short-lived)
  end
  S->>S: one transaction: recheck and decrement uses,<br/>create machine m_…, store sha256(asa_…)
  S-->>N: {machine_id, agent_token asa_…, server_time, provision?}
  N->>N: write agent.json (0600)
  opt provision present (still inside agentsmith join)
    N->>GH: download actions/runner, verify digest
    N->>N: create runners/NAME, extract, config.sh (token via env),<br/>add to agent.json
  end
  N->>N: agentsmith service install agent
  N->>S: first heartbeat once the service starts
```

The server generates the install command. Copy it from Machines → Add machine; do not retype it.

| Form | Command | Notes |
|---|---|---|
| Short join link (default) | `curl -fsS --connect-timeout 10 [-x ''] <server-url>/join/<code> \| sh` | The code is a single-use join token, valid 15 minutes. The served script is `install.sh` with the dashboard URL and the code baked into line 2. Fetching it spends nothing. |
| Long form | shown instead for a token with several uses or a lifetime over an hour, and when the server's `dist/install.sh` is older | Fetches the whole script into a variable and runs it only after a final HTTP 200, with `-L --max-redirs 0` and, over HTTPS, `--proto '=https'`. For a short link, `agentsmith server token create --short` prints it on line 3. |

- Over plain HTTP the link bypasses proxies (`-x ''`).
- Every form fails within 10 seconds when the dashboard cannot be reached (`--connect-timeout 10`). No form follows a redirect.
- Run as root, the installer creates the system account `agentsmith` and runs the agent as it, so managed runners can run.
- On a machine already enrolled with that dashboard, the same command upgrades the agent in place and sends no token (see Version drift).
- If GitHub refuses to mint the registration token, the server answers 502 and the join token is not consumed.
- If enroll succeeds but the runner fails, `install.sh` still installs the agent service, prints the `runner add` command and exits non-zero.

**A job, end to end** (simplified)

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
  A->>A: next tick: worker seen → busy
  A->>S: heartbeat: runner busy, runners_busy = 1
  loop each poll cycle (default 60 s apart)
    P->>GH: GET /repos/acme/web/actions/runs?created=FROM..TO
    P->>GH: GET /repos/acme/web/actions/runs/ID/jobs (changed or unfinished runs)
    P->>D: upsert runs, jobs (runner_id, runner_name, runner_group_name)
    P->>D: attribute jobs of that run to a machine
  end
  B->>S: Overview page: GET /api/ui/overview<br/>Jobs page: GET /api/ui/jobs
  S->>D: read jobs, machines, samples
  S-->>B: jobs with machine, queue time, duration (when known)
```

**Attribution: which machine ran a job** (simplified; `store.resolveJobs`)

```mermaid
flowchart TB
  J["job from GitHub, no machine yet<br/>runner_id, runner_name, runner_group_name"] --> C{"agent-reported runner with<br/>scope = job's repo or its owner<br/>on a non-revoked machine"}
  C -- "same github_runner_id<br/>on exactly 1 machine" --> F["machine_id = it<br/>ran_on = fleet"]
  C -- "no exact id match;<br/>eligible, unambiguous name match<br/>(machine seen in last 72 h)" --> F
  C -- "no match or conflict" --> G{"runner fields"}
  G -- "all empty" --> E["ran_on = '' (unknown)"]
  G -- "group = GitHub Actions" --> H["ran_on = hosted"]
  G -- "anything else" --> O["ran_on = other"]
```

- Runs on every jobs sync, inside the same transaction; only jobs without a machine are resolved.
- When jobs are read, `other` is split: a self-hosted runner with a name that matches no known service is `own-no-agent` ("Your runners without an agent"), the rest stays `other` (`internal/provider`).
- A job keeps its machine when that machine goes offline; it is cleared and redone only if GitHub reports a different runner.
- Retried for recent (72 h) unattributed jobs when a heartbeat adds or changes a runner.

**What the server polls from GitHub** (`internal/server/poller.go`)

| Call | When |
|---|---|
| `GET /repos/{o}/{r}/actions/runs?created=FROM..TO&per_page=100` | every cycle, rolling 24 h window, resumed from a saved cursor; large windows are split |
| same, older window | first sight of a repo: back to `backfill_hours` (default 72, max 168), listed slowly in the background |
| `GET /repos/{o}/{r}/actions/runs/{id}` | stored unfinished runs missing from the listing |
| `GET /repos/{o}/{r}/actions/runs/{id}/jobs?filter=all&per_page=100` | runs whose `updated_at` or `run_attempt` changed, and unfinished runs |
| `GET /repos/{o}/{r}` | default branch, once a day |
| `GET /repos/{o}/{r}/actions/runners?per_page=100` | every 5th cycle; a permission error (403/404) is recorded, not fatal |
| `GET /repos/{o}/{r}` and `…/actions/permissions/fork-pr-workflows-private-repos` | hourly, for repos where AgentSmith's orders created runners: still private, no fork-PR workflows; a failed read or an answer without that policy counts as unknown |
| `POST /repos/{o}/{r}/actions/runners/registration-token` | not by the poller: at enroll with a runner spec, and once per chosen machine when the admin runs a repo on the fleet (with the token pasted for that request, or the remembered provision token; never the poll token) |

- Cycle gap: `poll_interval_s`, default 60, allowed 30–3600; at least 120 on a GitHub user's login (an app connection or a personal token). Saving settings or a token wakes the poller at once.
- Each token has a request cap, `github_requests_per_hour` (Settings; default 400 on a user's login, else 1,200). As GitHub's remaining count falls below 2,500 the poller drops optional work and spaces cycles out (the dashboard says "Sync slowed"); at 1,000 it pauses, so a person's other tools keep the rest. A credential with its own quota goes on, live work only, to 200. Rate limits (secondary ones included) pause it until GitHub's reset or retry time. Meanwhile the dashboard shows open jobs as of the last sync, marked so.
- With a [GitHub App token source](github-app.md) the App's installation has a budget and a cap of its own, `github_app_requests_per_hour` (default 4,000), and none of a user login's limits. Its token is renewed 5 minutes before it expires; when that fails the login takes over once it has expired, with a warning.
- A run whose jobs sync failed is retried later, with growing back-off.
- Older re-runs can be missed outside the rolling listing window.
- Status (`last_success_at`, `next_retry_at`, `last_error`, `rate_remaining`) is shown on Overview. So are the requests that AgentSmith's syncs and queue reads made in the last hour, next to their caps (`requests_used`). If a login's limit runs low and these are small, look at what else uses that login: other tools, or a separate provision token of the same person.

**When something goes offline**

| Event | What happens |
|---|---|
| Agent cannot reach the server | samples queue in memory (up to 60), oldest dropped; runners keep running; keeper keeps restarting managed runners |
| Machine powered off or partitioned | after 30 s without a heartbeat it shows offline; its last runner rows stay; jobs already attributed keep their machine |
| Server down | agents log "heartbeat failed" and retry each tick; jobs still run on GitHub; on restart the poller resumes its listing and refetches stored unfinished runs |
| GitHub rate limit | poller pauses until the reset; status shows `next_retry_at` |
| GitHub error or outage | error recorded in status; normal schedule continues, failed runs back off |
| `ps` fails on a machine | `runners_ok: false`; server keeps the previous runner set; counts null; keeper idle |
| Managed runner keeps dying | at most 5 start attempts per hour; then `failing` and no more starts until the agent restarts or the runner leaves its managed list |
| Machine revoked | credential hash cleared, runner rows deleted; agent gets 401 and skips POSTs, but keeps sampling and supervising its managed runners |

**Version drift**

What the code does, per [SPEC.md §9.1](../SPEC.md#91-version-drift-and-agent-upgrade) ([#77](https://github.com/agent-grid/agentsmith/issues/77)).

> [!NOTE]
> The four live canary tests of §9.1 have not been run yet: an upgrade mid-job on a LaunchDaemon, a LaunchAgent, a systemd system unit and a user unit. CI covers the same with a fake runner and a fake service manager.

| Topic | Behaviour |
|---|---|
| Compatibility check | `protocol_version` (integer) in enroll and heartbeat; this server is protocol 2 and accepts 2 and 1 |
| Agents without `protocol_version` | legacy, counted as protocol 1: accepted by a protocol-2 server, refused from protocol 3 |
| Outside the window | 426 `upgrade_required` with the reason, the server's version and its window; the join token is not consumed and no registration token is minted |
| While refused | runners keep running untouched; the machine counts as offline at once; the server stores only the agent's version, protocol and the reason; the agent logs once and retries every 5 minutes |
| Agent version on the dashboard | on Machines and the machine page, with a "behind server" or "ahead of server" marker, and "Upgrade required" for a refused machine; the summary line above the table carries the upgrade command |
| Unknown JSON fields | ignored, on both the server and the agent |
| Missing JSON fields | zero or null: a heartbeat without `runners_ok` counts as a failed runner scan, so its runner list is ignored; missing runner counts are stored as null |
| Upgrade command | `agentsmith upgrade`: the server's own build from `/dl/manifest.json` and `/dl`, SHA-256 checked, replaced in journaled phases with `agentsmith.prev` kept, then a graceful restart of the agent service only; the old binary is put back if the new agent does not start; `--rollback` swaps back offline |
| Interrupted upgrade or rollback | the next run reconciles the journal by digest first; no step discards the only copy of a binary |
| Machine identity on upgrade | kept: `agent.json` is not written |
| Runners during an agent upgrade | untouched; no drain needed; a forced stop cannot start a second wrapper, because the next agent recognises an unpublished `run.sh` in `ps` |
| A draining machine | every agent start under the upgrader needs a binary that lists `drain` in `version --features`, or `--force` |
| Install one-liner on an enrolled machine | upgrades in place when the machine is enrolled with that server and a read-only check finds its credential live; the join token is not sent |
| Agent credential | heartbeats for its own machine, and one read-only check of itself (`GET /api/agent/v1/credential`) that writes nothing |
| Order | server first, then agents |

**Draining a machine**

What the code does, per [SPEC.md §3.4](../SPEC.md#34-draining-a-machine) ([#78](https://github.com/agent-grid/agentsmith/issues/78)). The live canary tests of §3.4 have not been run yet.

| Topic | Behaviour |
|---|---|
| Start | Manage → Drain on the machine page, or `agentsmith server drain <machine> --until reboot\|undrain [--wait]` on the dashboard host |
| What it promises | waits for running jobs to finish; never stops a running job; best effort for a job that arrives in the instant an idle runner is stopped |
| Managed runners | the keeper starts nothing; an idle runner gets one SIGINT after two idle ticks and a fresh check under its lock; never SIGKILL |
| Runners not ours | observed runners, and listeners the pid record does not vouch for, are never signalled; they are listed under "stop these yourself" |
| Safe to reboot | only `drained`: two ordered clean scans for the current drain, the last at most 30 s old, and no job in progress on GitHub |
| End | Undrain on the dashboard, `agentsmith server undrain`, the next reboot with `--until reboot`, or `agentsmith agent undrain` on the machine |
| Capacity | time inside a drain is left out of utilization, available minutes and coverage; job minutes still count |

**Windows machines**

- Add machine's Windows tab gives a PowerShell line for the same invitation as the macOS/Linux one.
- `/join/<code>.ps1` serves `install.ps1` with the same single-use code, expiry and Revoke.
- It fetches without redirects and runs only a complete HTTP 200 body. On failure it prints one fixed line that never repeats the command.
- An invitation that also creates a runner has no Windows command.

See [Install from Add machine](setup.md#install-from-add-machine).

---

## 🔒&nbsp;5. Security model in one picture

```mermaid
flowchart LR
  subgraph CL["clients"]
    AD(["admin browser"])
    NM(["new machine<br/>install.sh + join"])
  end
  subgraph M["CI machine: one OS account, no sudo"]
    CLI(["join / runner add<br/>(one-shot CLI)"])
    AG(["agent daemon<br/>agent.json holds asa_"])
    RN(["managed runner"])
    JOB(["CI job"])
    CLI -- "registration token<br/>env to config.sh" --> RN
    RN --> JOB
    JOB -. "can read and rewrite agent.json,<br/>tamper with sibling runners" .-> AG
  end
  subgraph S["agentsmith server: its own OS account"]
    LOGIN["POST /api/ui/login<br/>no session needed"]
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
  AD -- "password" --> LOGIN
  AD -- "as_session cookie" --> UI
  NM -- "asj_ join token<br/>asa_ returned once" --> EN
  NM -- "no credential" --> PUB
  AG -- "Bearer asa_<br/>own machine only" --> HB
  DB -- "poll token: Actions read<br/>(+ Administration read for runners)" --> GHA
  DB -- "registration at enroll: provision token,<br/>else poll token; fleet flow: pasted or<br/>remembered token only (Administration write)" --> GHA
  RN -- "runner credentials" --> GHS
```

| Credential | Format | Who holds it | Can | Cannot | Lifetime |
|---|---|---|---|---|---|
| Admin password | 24 chars, printed once by `server init` | the admin | log in to the UI | | until `server passwd` or `server init --force` |
| Admin session | 32 random bytes in `as_session` (HttpOnly, SameSite=Strict, Secure under TLS) | the browser | everything under `/api/ui/*`: settings, GitHub tokens (write-only), join tokens, rename, revoke | read GitHub tokens back | 14 days; ends on logout, `server passwd` or `server init --force` |
| Join token | `asj_` + 32 random bytes | the pasted command | enroll one machine per use; with a runner spec (single use, ≤ 1 h), also get one registration token for that repo | send heartbeats, read anything | default 1 use and 1 h |
| Agent credential | `asa_` + 32 random bytes | `agent.json` on one machine | heartbeats for its own machine (machine id comes from the credential) | read dashboard data, mint GitHub tokens, act as another machine | until revoked |
| GitHub poll token | PAT | `secrets.github_token`; sent only to GitHub | list runs and jobs (Actions read); list runners (needs Administration read); mint registration tokens at enroll when no provision token is set (needs Administration write); never for Run this repo on my fleet | | server keeps it until replaced or deleted; GitHub expiry applies |
| GitHub provision token | PAT, optional | `secrets.github_provision_token`; sent only to GitHub | mint runner registration tokens (Administration write) | | same |
| GitHub App installation token | `ghs_…`, from the token command or URL in `server.json`, optional | the server's memory; sent only to GitHub | poll in place of the login: runs, jobs, runner list (what the App may read) | register runners | 1 h (GitHub); renewed 5 min before |
| Registration token | from GitHub | memory of `agentsmith join` / `runner add` | register runners for one repo with `config.sh`; one token covers the requested count | | about 1 h (GitHub) |

**Browser boundary** (`/api/ui/*` only; enroll uses the join token in the request body, heartbeat the bearer credential)

- `/api/ui/*` needs a session, except `POST /api/ui/login`; without one, 401.
- State-changing UI requests, login included, need `Content-Type: application/json` and an `Origin` equal to `public_url`'s origin or the request's own origin; otherwise 403.
- Login: 5 failures per 5 min per client IP, then 429.
- Tokens are compared by looking up their SHA-256 hash; a missing password hash still costs one bcrypt compare.
- Headers: `nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, CSP `default-src 'self'`.

**Transport**

> [!IMPORTANT]
> Plain HTTP only over an encrypted overlay (Tailscale, WireGuard). A plain LAN, even a trusted one, needs TLS (`--tls-cert`, `--tls-key`).

- `server init` and `server run` refuse a non-loopback plain-HTTP address unless `--tailscale` or `--insecure-http` approved it; join tokens are refused the same way.
- Agents refuse plain HTTP to a non-loopback server unless enrolled with `--allow-http`; HTTPS certificates are always verified.
- Plain-HTTP agent requests bypass any configured proxy.

**Trust domains**

> [!WARNING]
> A self-hosted runner executes whatever a workflow says, as the runner's OS user. Never attach runners to public repos that run workflows on fork PRs.

- **Server account** holds the database. No CI job should run as it. Keep the server binary, data dir and service files unwritable by any account that runs jobs.
- **Agent account = runner account = one trust domain.** A job there can read and rewrite `agent.json`, replace runner files and interfere with sibling managed runners on that account, including their credentials and later jobs.
- Sibling runners can serve different repos. Put runners for different repos (or different trust levels) under different OS accounts or machines.
- What a job gains from AgentSmith itself stops at forged heartbeats for that one machine. Keep this account without sudo.
- `/install.sh` and `/dl/*` are unauthenticated and trust the same network path as the dashboard.

---

## 🔧&nbsp;Where the code differs from SPEC.md

| Topic | SPEC.md says | Code does |
|---|---|---|
| Server data dir default | `~/.agentsmith/server`, or `/var/lib/agentsmith` when root | `$AGENTSMITH_HOME/server` first, then those (`cli_config.go`) |
| Tables | lists 12 tables | also a `state` table: poll status, request budget per token, listing cursors, branch refresh times (`schema.go`) |
| Admin password | "stores bcrypt" | stored in the `settings` table as `admin_password_bcrypt` |
| Run listing query | `created=>={now − 24 h}` | `created=FROM..TO` slices, persisted between cycles |
| Backfill | first sight lists `backfill_hours` | rolling 24 h window each cycle; older history listed separately, a few requests per cycle |
| Request budget | "one request budget per token" | `github_requests_per_hour` per token (default 400 or 1,200), less work as GitHub's remaining count falls, a pause at 1,000 (200 for a credential with its own quota) |
| Failed jobs sync | retried next cycle | retried with back-off (from 1 min up to hourly) |
| Attribution retry | when a machine reports a runner for the first time | whenever a heartbeat adds a runner or changes a runner's name, scope or id |
| Attribution by name | one machine reports that name with a compatible scope | also only machines seen in the last 72 h, and only for an eligible, unambiguous name match |
| Stats fallbacks | gopsutil, shell fallbacks otherwise | one fallback only: macOS CPU via `top -l 1 -n 0`; Linux has none |
| `runners_ok: false` | when `ps` fails | also when more than 128 runners or the heartbeat would exceed 256 KiB |
| Revoke | agent gets 401 and stops sending | agent keeps sampling and supervising managed runners and skips the POST; it resumes only when `agent.json` brings a new token, machine id or server URL |
| Logs redaction | a redactor masks tokens | only the server logger uses `internal/redact`; the agent logs short messages and error text with `log.Print`, and no token is passed to it |
| Retention | raw samples 7 days, hourly runner and waiting counts 90 days | hourly cleanup keeps these windows. Runs, jobs, repos and machine rows are never cleaned up. Logs are never rotated |
| Constant-time comparisons | "Constant-time comparisons" | no `crypto/subtle`; session, join and agent tokens are matched by SHA-256 hash lookup in SQLite, and the password by bcrypt |
| Version drift and agent upgrade | §5.4 and §9.1: protocol window, 426 `upgrade_required`, `agentsmith upgrade`, in-place installer upgrade | built (#77); the four live canary tests have not been run yet; see [Version drift](#4-multiple-machines) |
