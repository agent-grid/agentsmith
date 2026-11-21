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

**Keeping managed runners alive.** The unit of supervision is the `run.sh` wrapper, not the listener: the runner deliberately has no listener for a while during retries and self-update. The agent starts `<root>/run.sh` detached (own session, output appended to `<root>/agentsmith-run.log`) and records the wrapper's pid in `<root>/agentsmith.pid`. A managed runner is alive when that pid exists and its command is still that root's `run.sh`/`run-helper.sh`, or when a listener for the root exists. Each tick, for each managed runner that is not alive and not marked `removing`, the agent takes a per-root lock and starts one wrapper. At most 5 starts per hour per runner; after that it is reported `failing` until the agent restarts or `runner add/remove` touches it. The agent never stops or restarts a live runner, so an agent upgrade does not kill jobs (the agent's service unit leaves children alone, see §8). The one exception is a drain (§3.4): the keeper then starts nothing, and the agent stops a managed runner that is idle.

**`agentsmith runner remove NAME [--token -] [--force]`**: managed only. First marks the runner `removing` in `agent.json` so the keeper leaves it alone. Refuses while the runner is busy unless `--force`. Stops the wrapper's own process group (the pid it recorded; SIGINT, then SIGKILL after 10 s) and checks it is gone. Runs `config.sh remove` with a removal token if one is given; if unregistering fails the directory and the `removing` state are kept so the command can be retried. Then deletes the directory and the entry.

**`agentsmith runner list`**: local table.

Cut from v0: adopting or restarting observed runners, `svc.sh`, org-scoped registration, runner auto-update control.

### 3.3 Machine stats

Every 10 s: CPU % (all cores), load 1/5/15, memory used, swap used, disk total/used of the volume holding the agent home, plus `runners_online` and `runners_busy` from the same tick (both null when discovery failed at that tick). Host facts (OS, arch, CPU model, cores, RAM, kernel, uptime, agent version) ride in every heartbeat. If a send fails, samples queue (max 60) and go with the next heartbeat.

Server keeps raw samples 7 days and buckets at query time. A janitor runs hourly.

### 3.4 Draining a machine

Status: design for issue #78, not built yet.

Drain takes one machine out of service for a reboot, an OS upgrade or removal. The machine takes no new jobs, running jobs finish, and the dashboard then says it is safe to reboot. Agent Smith's own upgrade needs no drain and must stay that way: restarting the agent never touches a runner (§3.2, §8), and nothing here changes that.

**What GitHub's runner does.** Read from the `actions/runner` source at commit `7e211dc` (v2.338.0); links are at the end of this section.

| Event | What happens | Source |
|---|---|---|
| SIGINT to `Runner.Listener` | The shutdown token is set. The message loop ends, **a running job is cancelled**, the session is deleted, and the listener exits 0. | [Runner.cs L359][r-ctrlc], [L871][r-finally], [JobDispatcher.cs L206][r-shutdown], [Program.cs L129][r-exit0] |
| SIGTERM to `Runner.Listener` | The same path, through the unload handler, which then waits up to 30 s. | [Runner.cs L350][r-unload], [Constants.cs L89][r-const] |
| A job caught by a shutdown | The worker is told `RunnerShutdown`. The job ends **failed** with "The runner has received a shutdown signal…". The runner does not put it back in the queue. | [JobDispatcher.cs L628][r-msg], [JobRunner.cs L125][r-jobmsg], [StepsRunner.cs L152][r-failed] |
| A signal to `Runner.Worker` | SIGINT is ignored, so the listener decides. SIGTERM fails the job the same way. | [Worker Program.cs L28][r-wctrlc], [Terminal.cs L40][r-term], [Worker.cs L221][r-wunload] |
| `run.sh` | It loops `run-helper.sh`, which runs the listener. Listener exit 0, 1 or 5 ends the wrapper; 2, 3 and 4 start the listener again. It traps signals only when `RUNNER_MANUALLY_TRAP_SIG` is set, which the agent does not do, so a signal to the process group reaches the listener itself. | [run.sh L13][r-run], [run-helper.sh.template L36][r-helper] |
| `svc.sh stop`, a service stop, a reboot | `systemctl stop` or `launchctl unload` sends SIGTERM. `runsvc.sh` turns it into SIGINT, and `RunnerService.js` sends SIGINT to the listener and SIGKILL 30 s later. So stopping the service also kills a running job. | [systemd.svc.sh.template L111][r-svcstop], [darwin.svc.sh.template L87][r-svcstopmac], [runsvc.sh L5][r-runsvc], [RunnerService.js L30][r-svcjs], [unit template L9][r-unit] |
| `run.sh --once` | The listener takes one job, then exits 0 by itself and keeps its local configuration. A job offered meanwhile is not taken. The flag prints a deprecation warning and is still kept. | [Runner.cs L312][r-once], [L586][r-oncejob], [Constants.cs L143][r-const] |
| Ephemeral (`config.sh --ephemeral`) | The same one-job loop. Afterwards the runner also deletes its local configuration. | [Runner.cs L331][r-once], [L895][r-finally] |
| Job hand-over | The listener receives a job reference, acknowledges it, acquires the job, then starts the worker. Between acquire and worker start no process shows the job. | [Runner.cs L699][r-broker] |

What follows from it:

- **No signal means "finish this job, then stop".** Every stop signal cancels the running job. So the agent only ever stops a listener that is idle.
- **A running listener cannot be switched to one-job mode.** `--once` and ephemeral are read when the listener starts.
- **The race cannot be closed from outside the runner.** A job acquired after the agent's last look and before the listener handles the signal is cancelled. The design keeps that window small and reports a hit.
- **Not read from the source:** what GitHub does with a job whose runner stops between the offer and the acquire. The canary test measures it (see Tests).

**The instruction.** The server may ask an agent for exactly one thing: a desired state, `serve` or `drain`.

- **Where it travels:** every heartbeat response carries `drain: {desired, rev}` (§5.1). The agent opens no port and polls nothing else.
- **`rev`:** the Unix time in milliseconds of the write, forced to increase per machine; 0 for a machine never drained. It names the instruction, so the agent's report says which one it applied.
- **Applying it:** the agent takes the response's instruction whenever `rev` differs from the one it holds. It writes it to `agent.json` first, then acts. Heartbeats are sent one at a time, so responses cannot arrive out of order.
- **Anything else is ignored:** a `desired` other than `serve` or `drain` leaves the current state alone and logs one line. A response without `drain` (an older server) also leaves it alone.
- **What the agent may do on `drain`:** stop starting its managed runners, and stop a managed runner that is idle. Nothing else. The instruction names no runner, path, signal or command.
- **What the agent may do on `serve`:** let the keeper start the managed runners already in `agent.json`.

**Managed runners.** While the stored state is `drain`, on every tick:

1. **Keeper off.** The keeper starts nothing. This is checked at the start of each pass, from `agent.json`, so it holds across an agent restart or upgrade.
2. **Busy runners wait.** A managed runner with a worker is left alone, whatever happens.
3. **Idle runners settle.** A managed runner counts as idle when it has a listener and no worker at two scans in a row (10 s apart). The pause keeps the agent out of the gap right after a job ends, when a full queue hands the listener its next job almost at once.
4. **Stop under the lock.** For a settled runner the agent takes the per-root lock, reloads `agent.json`, and lists processes once more. If there is still no worker, it sends SIGINT to the wrapper's verified process group. These are the same checks as `runner remove`: the recorded pid and start time, own session and group, and the `run.sh` command.
5. **Follow up.** The agent looks again 0.5 s, 1 s and 2 s after the signal, then on each tick.
   - No worker and the group is gone: the runner is `stopped`.
   - A worker appeared: the stop caught a job. The agent marks the runner `cut_off`, never sends SIGKILL, and waits for the worker to end.
   - No worker and the group is still there after 30 s: SIGKILL to the verified group, as `runner remove` does.
6. **Not verifiable, not signalled.** A listener in a managed root that the pid record does not vouch for (started by hand, say) is treated as an observed runner.
7. **Other states.** A runner marked `removing` belongs to `runner remove` and is skipped. `runner add` works during a drain; the new runner starts after undrain.

On `serve` the keeper runs as before. Starts after an undrain count toward the 5 per hour cap.

**The race, stated plainly.**

- **Window:** from the last process list under the lock to the listener handling SIGINT, plus the time between acquire and worker start. It is expected to be well under a second; the canary test measures it.
- **When it can hit:** only when a new job reaches a runner that sat idle for 10 s or more. A busy runner is never signalled.
- **What a hit costs:** one job fails in its first second, and someone re-runs it. Agent Smith cannot undo it.
- **How it is shown:** the runner reports `cut_off`, and the machine shows "1 job cut off: re-run it" with the job from GitHub when the poller has it.
- **Known limit, a runner that never rests:** when the queue never empties, a persistent listener goes from one job to the next and never settles. The drain then stays `draining` and shows how many jobs started since the request. The operator waits for a lull or pauses the workflows. There is no forced drain; `runner remove --force` stays the only way to kill a job.

**Observed runners.** Never signalled, never started, nothing run in their directories. During a drain the agent reports each one as `job` (a worker is running), `listening` (idle, can still take a job) or `stopped` (no listener).

- **Busy:** the machine stays `draining` and lists them under "Waiting for idle: stop these yourself".
- **Idle:** they do not hold the machine back. It reaches `drained`, and lists those still listening.
- **Back to busy:** if one takes a job, the machine goes back to `draining`.
- **Why idle is enough:** stopping an observed runner's service by hand has the same race as rebooting. So "idle now" is the best signal there is, and the list says which runners can still take a job.

**Persistent and ephemeral runners.**

- **Persistent (every managed runner today):** as above.
- **Ephemeral or `--once` (managed ones are deferred, §12):** a busy one finishes its only job and exits by itself, so only "keeper off" applies and there is no race. An idle one is stopped like a persistent idle runner. It deletes its local configuration only after a finished job ([Runner.cs L895][r-finally]), so it can start again on undrain.
- **Observed ephemeral runners:** each disappears after its job. Whatever starts the next one is not ours to stop. They are listed like any observed runner.

**Safe to reboot.** The agent reports `drained` only when all of these hold at the same tick:

- the stored state is `drain`;
- the process list succeeded (an unknown state is never safe);
- no `Runner.Worker` runs anywhere on the machine, under any root;
- every managed runner that is not `removing` has no live wrapper and no listener.

A machine with no runners is drained at once. "Safe" is about CI jobs only.

**Persistence.**

- **Server:** the intent (`desired`, `until`, `rev`, who and when) and the agent's last report are columns on the machine row. A `drains` row records each drain from request to end. Nothing lives in memory, so a server restart changes nothing.
- **Agent:** `agent.json` holds `drain: {desired, rev, boot}`. `boot` is the kernel's boot id (`/proc/sys/kernel/random/boot_id` on Linux, `kern.bootsessionuuid` on macOS) read when the instruction was first applied. It never leaves the machine.
- **Agent restart or upgrade:** the stored state is read before the first keeper pass. The settle count starts again, which adds at most two ticks.
- **Server unreachable:** the agent keeps its stored state. A draining machine keeps draining, and a serving one keeps serving.
- **Restored database:** the server's intent wins, like every other setting in the backup.
- **`agentsmith join`:** a new enrollment drops the stored drain. It belonged to the old machine id.

**Reboots.** The operator says at drain time how the drain ends. `until` is required; there is no default.

- **`until: reboot`:** the machine returns to service at its next boot. After a boot the agent sees a boot id different from the stored one and reports `rebooted`. It starts nothing yet. The server, if the intent is still that same `rev` with `until: reboot`, sets the intent to `serve`, ends the `drains` row with reason `reboot`, and answers `serve`. The keeper starts the runners on the next tick.
- **`until: undrain`:** the machine stays drained through any number of reboots until someone undrains it. Use it for removal and for upgrades that reboot more than once.
- **Changed mind:** the operator can switch `until` while the machine is down. The agent asks before it serves, so the latest choice wins.
- **Server down at boot:** the machine stays drained until the server answers.
- **No boot id:** the agent never reports `rebooted`, so the drain ends only by undrain.
- **Drain requested while offline:** it applies when the agent next reports. The boot id is taken then, so the machine drains and returns after the boot that follows.
- **Agent restart without a reboot:** same boot id, so nothing resumes.

**State machine.** `Machine.drain` is absent while serving.

```
serving ──drain──▶ pending ──agent reports this rev──▶ draining ──nothing runs──▶ drained
   ▲                  │                                   │  ▲                      │
   │                  │                                   │  └──a runner takes a job┘
   └──────────────────┴───── undrain, or a reboot with until: reboot ───────────────┘
```

| State | Meaning | One line in the UI |
|---|---|---|
| `pending` | Requested; the agent has not reported this `rev`. Reason `offline`, or `unsupported` when the machine is online and two heartbeats after the request still carry no report (an agent that predates drain). | "Drain requested: machine offline" · "Drain requested: upgrade the agent" |
| `draining` | The agent applied it. Something runs a job or is being stopped. | "Draining: 2 jobs running" · "Draining: stopping 1 runner" |
| `drained` | The agent reports safe to reboot. | "Drained: safe to reboot" · "Drained: safe to reboot · 1 runner still listening" |

- **Offline while draining or drained:** the state is kept with `stale: true`. The UI adds "· offline, last report 14:02".
- **Undrain:** allowed from every state. Runners already stopped start again; busy ones were never touched.
- **Removal:** revoking a machine needs `drain.state = drained`, or an explicit `force`. Revoke never stops a runner, so removing a machine that still serves leaves its runners taking jobs unseen. A revoked machine that was drained stays drained: its agent gets 401 and no longer hears from the server.
- **Capacity and utilization:** samples of a machine inside one of its drain intervals (request to end) are left out (§6). Jobs that ran there still count as work done.

**Who can drain.** The dashboard admin (session, browser-write rules) and anyone who can open the server's data directory (`agentsmith drain`, which writes the database like `server watch`). No agent can drain another machine.

**Security.**

- **The credential is not widened.** `asa_` still only authenticates heartbeats for its own machine. It cannot read or set the intent. Two heartbeat fields now have an effect on the server:
  - the drain report, which feeds what the dashboard shows for that machine, like every other reported field;
  - `rebooted`, which ends an `until: reboot` drain of that same machine. A forged heartbeat can therefore end such a drain early. It cannot touch an `until: undrain` drain, another machine, or start a drain.
- **The instruction is bounded.** `serve` or `drain`, nothing else. The worst a server (or anyone who could forge its response) can do with it is stop idle managed runners and keep them stopped, or start the managed runners already configured. It cannot kill a job, name a process, run a command or touch an observed runner.
- **Forged or replayed responses.** The agent talks to the server over verified TLS, or over plain HTTP only on an overlay the admin approved (§4). Whoever can forge or replay a response there can already serve a different binary through `/dl`. So the response is not signed, and the bound above is the limit of the damage.
- **Denial of service.**
  - A stolen admin session can drain every machine. Jobs then wait in GitHub's queue; none is killed, and undrain restores service within two ticks.
  - Each drain can cut off at most the jobs that arrive in the race window.
  - Drain and undrain writes are limited to 6 per machine per hour (429 with `Retry-After`). The limit counts `audit_log` rows, so it covers the dashboard and the CLI alike. That bounds churn and stays under the keeper's start cap.
  - A job on a CI machine can already stop its sibling runners (§4), so drain gives it nothing new.
- **Audit log.** Every write is one row in `audit_log` and one INFO log line: time, actor (`dashboard` with the client IP, `cli`, or `agent` for a reboot return), action (`drain`, `until_changed`, `undrain`, `reboot_return`, `revoke` with `forced` and the drain state at that moment), machine id and `rev`. No token and no request body. Rows are kept; the machine page shows the latest drain line. A page for the log is not part of this change.
- **What leaves the machine:** per runner the drain state and `cut_off`, per machine the report. No path, no boot id, no job content.

**Tests to write.**

- **Agent, with a fake process list and clock:**
  - the keeper starts nothing while draining, also right after an agent restart;
  - a busy managed runner is never signalled;
  - an idle one is signalled only after two idle scans and the check under the lock;
  - race, before the signal: a worker appears between the scan and the locked check, and no signal is sent;
  - race, after the signal: a worker appears, the runner is `cut_off`, and no SIGKILL follows;
  - SIGKILL after 30 s only without a worker;
  - an observed runner is never signalled, in any state;
  - an unverified listener in a managed root is never signalled;
  - a `removing` runner is skipped;
  - a failed process list is never `drained`;
  - a stray worker blocks `drained`;
  - undrain starts the runners again and counts toward the cap.
- **Agent, the instruction:**
  - it is written to `agent.json` before acting;
  - an unknown `desired` and a missing `drain` are ignored;
  - `rebooted` is reported only with a different boot id;
  - nothing starts before the server answers after a reboot;
  - `join` clears the stored drain.
- **Server:**
  - intent and report survive a restart;
  - `rev` increases;
  - every response carries the instruction;
  - `pending` with `offline` and with `unsupported`;
  - `rebooted` returns the machine only with `until: reboot` and a matching `rev`;
  - a forged `rebooted` cannot end an `until: undrain` drain;
  - a heartbeat cannot set the intent;
  - revoke answers 409 unless drained or forced;
  - 401, 403 and 429 on the new writes;
  - one audit row per write.
- **Maths:** samples inside a drain interval are left out of utilization, available minutes, peak hour, the Overview series and coverage. `Counts.draining` is right. Job minutes stay.
- **CLI:** each exit code; a name that matches two machines.
- **Contract:** an old agent ignores the response field; a new agent works against a server that never sends it.
- **Integration:** server plus agent loop with fake runner processes, from drain to `drained` to undrain.
- **Agent upgrade mid-job (must keep passing, with or without a drain):** replace the binary and restart the agent service while a job runs. The job finishes, the wrapper pid is unchanged, and a draining machine is still draining afterwards.
- **Live, on the canary VM with a real job:**
  - the upgrade test above;
  - drain mid-job, then `drained`, then a reboot with `until: reboot` and a return to service;
  - the same with `until: undrain`, which stays drained;
  - an observed runner is listed and untouched;
  - the race: dispatch jobs in a loop while draining an idle runner, count cut-off jobs, and record what GitHub does with a job stopped before and after the acquire.

**Considered and not chosen.**

- **Run managed runners with `--once`, relaunching between jobs.** It ends the race for busy runners and the never-rests limit. It also restarts the listener after every job, leans on a flag marked for deprecation, and changes how every managed runner runs all the time. It stays an open question for fleets that are always full.
- **Delete the runner's registration on GitHub when idle.** It would move the busy check to GitHub's side (whether GitHub refuses to delete a busy runner was not checked). But undrain would need a new registration token for an enrolled machine, which widens what the server hands to agents (§4, §12).
- **Remove the runner's labels through the API.** It needs an administration token and a GitHub call on the drain path, and it does nothing for jobs that ask only for the default labels (whether those can be removed was not checked).
- **Freeze the listener (SIGSTOP), then decide.** It barely narrows the window and can leave a frozen runner behind.

[r-run]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Misc/layoutroot/run.sh#L13-L30
[r-helper]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Misc/layoutroot/run-helper.sh.template#L36-L81
[r-ctrlc]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Listener/Runner.cs#L359-L391
[r-unload]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Listener/Runner.cs#L350-L357
[r-once]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Listener/Runner.cs#L312-L331
[r-oncejob]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Listener/Runner.cs#L586-L621
[r-broker]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Listener/Runner.cs#L699-L787
[r-finally]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Listener/Runner.cs#L871-L898
[r-exit0]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Listener/Program.cs#L129-L133
[r-shutdown]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Listener/JobDispatcher.cs#L206-L252
[r-msg]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Listener/JobDispatcher.cs#L628-L639
[r-jobmsg]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Worker/JobRunner.cs#L125-L134
[r-failed]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Worker/StepsRunner.cs#L152-L154
[r-wctrlc]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Worker/Program.cs#L28-L31
[r-term]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Common/Terminal.cs#L40-L44
[r-wunload]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Worker/Worker.cs#L221-L228
[r-const]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Runner.Common/Constants.cs#L89-L162
[r-svcstop]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Misc/layoutbin/systemd.svc.sh.template#L111-L115
[r-svcstopmac]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Misc/layoutbin/darwin.svc.sh.template#L87-L92
[r-runsvc]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Misc/layoutbin/runsvc.sh#L5
[r-svcjs]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Misc/layoutbin/RunnerService.js#L30-L40
[r-unit]: https://github.com/actions/runner/blob/7e211dc69c347b78fc398e630e74facb11a13235/src/Misc/layoutbin/actions.runner.service.template#L9-L11

## 4. Security model

The dashboard is for a private network (Tailscale, WireGuard or a trusted LAN). We defend against: other hosts on the network, a leaked join token or agent credential, a CI job on a runner trying to reach Agent Smith's secrets, and secrets leaking through UI, logs or API.

- **Bind and URL.** Default listen is `127.0.0.1:7878`. `server init --tailscale` asks the local `tailscale ip -4` and binds only that address. Any other address needs an explicit `--listen`. `public_url` (flag `--public-url`, stored in `server.json`) is what join commands and the installer use. Plain HTTP to a non-loopback address is only for an encrypted overlay, and the admin has to say so: `server init --tailscale` records `plain_http_ok`, any other non-loopback http URL needs `--insecure-http`. Without that approval or TLS, `server run` refuses to start on a non-loopback address (and join tokens are refused); a `--listen` override that differs from the stored address needs `run --insecure-http` again. `--tls-cert/--tls-key` turn on HTTPS.
- **Agent side of transport.** `join` and the agent refuse a plain `http://` server that is not loopback unless enrolled with `--allow-http` (the generated join command adds it when `public_url` is http). With https the certificate is always verified.
- **Dashboard login.** One admin. `server init` generates a 24-character password, prints it once, stores bcrypt (cost 12). `server passwd` resets (stdin or generated). Session: 32 random bytes in cookie `as_session` (`HttpOnly`, `SameSite=Strict`, `Path=/`, `Secure` under TLS); the server stores only its SHA-256; 14-day expiry; logout deletes it. Login: 5 failures per 5 min per client IP, then 429. Constant-time comparisons.
- **Browser boundary.** Everything under `/api/ui/` except `POST /api/ui/login` needs a session. Every state-changing request, login included, must carry an `Origin` equal to `public_url`'s origin or to `scheme://Host` of the request, and `Content-Type: application/json`; otherwise 403. Responses carry `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and a CSP of `default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:`. The UI writes all dynamic text with `textContent` and only links to `https://github.com/…` URLs. Runner, branch, workflow and job names are attacker-influenced strings.
- **Enrollment.** Join token: `asj_` + 32 random bytes (base32), stored as SHA-256 with expiry (default 1 h) and uses (default 1). Enroll is one transaction: check expiry and uses, decrement, create machine and credential. The agent credential is `asa_` + 32 random bytes, stored as SHA-256 server-side and in `agent.json` (`0600`) on the machine. The token is read from `AGENTSMITH_JOIN_TOKEN` or stdin (`-`); passing it as an argument works but is discouraged. The pasted one-line command puts a single-use, one-hour token in shell history; the installer also accepts no token and then prompts for it on the terminal without echo. Responses that carry tokens set `Cache-Control: no-store`. A join token with a runner spec is single-use and lasts at most 1 hour: creating one with other uses or TTL is refused with 400, and enroll refuses a stored one that exceeds those limits with 403.
- **Agent credential = heartbeat only.** It authenticates heartbeats for its own machine (the machine id comes from the credential, never from the body). It cannot read dashboard data and cannot mint GitHub tokens. Revoking a machine in the UI deletes the credential; the agent then gets 401 and stops sending.
- **The only instruction to an agent.** A heartbeat response may carry one thing besides the time: the drain instruction, `serve` or `drain` (§3.4). It names no runner, path or command. The agent can act on it only by not starting its managed runners and by stopping an idle one. The credential gains no new call, and §3.4 lists what its heartbeats can now affect.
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
- Errors are `{ "error": { "code": "snake_case", "message": "human text" } }` with a fitting status (400 `bad_request`, 401 `unauthorized`, 403 `forbidden`, 404 `not_found`, 409 `conflict`, 429 `rate_limited`, 500 `internal`).
- `window` query values: `1h`, `24h`, `7d`, `14d`, `30d`.

### 5.1 Agent API

| Method | Path | Auth | Request → Response |
|---|---|---|---|
| POST | `/api/agent/v1/enroll` | join token in body | `EnrollRequest` → `EnrollResponse` |
| POST | `/api/agent/v1/heartbeat` | `Authorization: Bearer asa_…` | `Heartbeat` → `HeartbeatResponse` |

Enroll answers 502 `bad_gateway` with a fixed message when a runner spec is attached and GitHub refuses to mint the registration token; the join token is not consumed, so the agent can retry.

`Heartbeat.runners` is a full snapshot when `runners_ok` is true; the server replaces that machine's runner set. When false (discovery failed) the server keeps what it had.

**Drain (§3.4, not built yet).** Types to add to `internal/api`:

```go
// HeartbeatResponse.Drain: the only instruction a server gives an agent.
// Sent in every response; rev is 0 and desired "serve" for a machine never drained.
type DrainOrder struct {
	Desired string `json:"desired"` // "serve" | "drain"; anything else is ignored
	Rev     int64  `json:"rev"`     // Unix ms of the write, increasing per machine
}

// Heartbeat.Drain: what the agent applied. Absent until it holds an instruction.
type DrainReport struct {
	Rev      int64  `json:"rev"`                // the instruction this report is for
	State    string `json:"state"`              // "serving" | "draining" | "drained"
	Rebooted bool   `json:"rebooted,omitempty"` // booted since it first applied this rev
}
```

- `HeartbeatResponse` gains `drain *DrainOrder`. `Heartbeat` gains `drain *DrainReport`.
- `RunnerState` gains two fields, set only while the agent's state is `drain`:
  - `drain`: `job` (a worker runs), `stopping` (managed, idle, being stopped), `stopped`, or `listening` (not ours to stop, idle, can still take a job);
  - `cut_off`: the stop caught a job.
- The server stores the report only when its `rev` equals the machine's current `rev`. A report with a `state` outside the three values is dropped; the rest of the heartbeat is kept.
- An agent that predates drain ignores `drain` in the response and sends no report. A server that predates drain ignores the report and sends no instruction.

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
| POST | `/api/ui/machines/{id}/revoke` body `MachineRevoke` (`force`) | 204; 409 `conflict` unless `drain.state` is `drained` or `force` is true (§3.4) |
| PUT | `/api/ui/machines/{id}/drain` body `DrainRequest` (`until`: `reboot` or `undrain`) | `Machine`. Starts a drain, or changes `until` of the current one. 400 without a valid `until`; 429 with `Retry-After` past 6 drain writes per machine per hour |
| DELETE | `/api/ui/machines/{id}/drain` | `Machine`. Undrain; a machine that is serving answers 200 unchanged. Same 429 |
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

**Drain in the UI API (§3.4, not built yet).** Both writes need a session (401) and the browser-write rules (403), like every other admin write.

```go
type DrainRequest struct {
	Until string `json:"until"` // "reboot" | "undrain"; required
}

type MachineRevoke struct {
	Force bool `json:"force,omitempty"` // revoke a machine that is not drained
}

// Machine.Drain; absent while the machine serves.
type MachineDrain struct {
	State            string        `json:"state"`                // "pending" | "draining" | "drained"
	Reason           string        `json:"reason,omitempty"`     // pending only: "offline" | "unsupported"
	Until            string        `json:"until"`                // "reboot" | "undrain"
	RequestedAt      time.Time     `json:"requested_at"`
	RequestedBy      string        `json:"requested_by"`         // "dashboard" | "cli"
	DrainedAt        *time.Time    `json:"drained_at,omitempty"` // when it last became drained
	Stale            bool          `json:"stale,omitempty"`      // machine offline: the state is its last report
	Runners          []DrainRunner `json:"runners"`              // runners not stopped yet; empty when pending
	JobsStartedSince int           `json:"jobs_started_since"`   // jobs GitHub shows starting here after the request
}

type DrainRunner struct {
	RootHash string `json:"root_hash"`
	Name     string `json:"name,omitempty"`
	Managed  bool   `json:"managed"`
	Wait     string `json:"wait"`              // "job" | "stopping" | "listening"
	CutOff   bool   `json:"cut_off,omitempty"` // the stop caught a job
	Job      *Job   `json:"job,omitempty"`     // the in-progress job GitHub attributes to this runner, when known
}

// Overview.Draining: one entry per machine with a drain, by name.
type DrainSummary struct {
	MachineID   string `json:"machine_id"`
	MachineName string `json:"machine_name"`
	State       string `json:"state"`
	Reason      string `json:"reason,omitempty"`
	Until       string `json:"until"`
	Waiting     int    `json:"waiting"` // runners with wait "job" or "stopping"
}
```

- `Machine` gains `drain *MachineDrain`. `Overview` gains `draining []DrainSummary`. `CapacityPool` gains `machines_draining`.
- `Counts` gains `draining`: machines with a drain, or runners on such machines. They are left out of `online`, `busy` and `offline`, so `total = online + offline + draining`.
- `Machine.status` keeps its three values; drain is a second fact beside it.

`Machine` sparklines: `spark_t` lists the start of each clock hour in the last 24 h that has samples, oldest first; `cpu_spark`, `mem_spark` and `disk_spark` hold that hour's average CPU %, memory % (of `host.mem_total`) and disk % (used ÷ total per sample), index for index. Hours without samples are left out of all four arrays, so the series have no nulls; the UI places points by `spark_t` and leaves gaps. They are built in one pass over the machine's samples. `mem_spark` is `[]` when `host.mem_total` is unknown, and `disk_spark` is `[]` when any sample in the window lacks a disk total.

### 5.3 Unauthenticated

`GET /healthz` → `ok`. `GET /install.sh` → the installer with `AGENTSMITH_BASE_URL` preset to `<public_url>/dl`. `GET /dl/{name}` → a file from `<data-dir>/dist/` whose name matches `agentsmith-(darwin|linux)-(amd64|arm64)`, `checksums.txt` or `install.sh` (the raw installer, so `checksums.txt` and the files it lists can be verified from one place). Files must be regular files inside `dist/`; symlinks are refused. Everything else that is not `/api/` serves the embedded UI (the login page needs no session; it holds no data).

## 6. Metric definitions

- **Machine online:** a heartbeat received in the last 30 s. **Busy:** online and at least one runner busy. **Offline:** otherwise. Revoked machines are hidden from counts.
- **Draining (§3.4):** a machine with a drain, in any of its states, and its runners, are counted as `draining` and nowhere else. A drain interval runs from the request to the undrain, the reboot return or the revoke. Samples of a machine inside one of its drain intervals are left out of utilization, `runners_online_avg`, available runner-minutes, the peak hour, the Overview runner series and both sides of `coverage_pct`. CPU, memory and disk charts keep every sample. A pool's machine count, and its one-machine hint, leave out machines draining now. Job minutes keep every job, wherever it ran.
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

1. **Overview:** cards (machines online/busy, runners busy/online, jobs in window with success %, utilization %, queue p50/p95, job minutes that ran outside the fleet on hosted/other runners); busy vs online runners over time; running now; last 20 jobs; GitHub poll status. With a drain anywhere (§3.4): the machines card adds "1 draining", and a Draining row lists each such machine with its one-line state.
2. **Machines:** table (name, OS/arch, status with "last seen" for offline machines, busy of online runners, CPU, RAM and disk each as a 24 h sparkline on a shared 0–100% scale plus the current %, 24 h utilization). Hovering or focusing a sparkline shows the hour and its value; an hour-less series draws only the baseline. Offline rows show last-known values muted and no current runner counts. **Machine detail:** H1 with status; tiles for CPU, memory, disk and busy runners ("Now", or one timestamped "Last reported" snapshot when offline); CPU, memory, load and average-busy-runner charts with their latest value (1 h / 24 h / 7 d; one empty row when the window has no samples); runners (name, status, managed or read-only, labels; scope, GitHub status, version and directory id behind an info button); recent jobs. A Manage menu holds Rename, Host details and Disconnect (revoke, confirmed in a dialog with Cancel). **Drain (§3.4, not built yet):**
   - **Table:** the status cell adds a drain chip with the one-line state from §3.4, a shape and a word, never colour alone.
   - **Manage menu:** Drain, or Undrain while a drain exists.
   - **Drain dialog:** two choices, "Until the next reboot" and "Until I undrain", neither preselected. Drain stays disabled until one is picked. Cancel.
   - **Machine detail:** the drain line sits under the H1, with "Requested 14:02 · dashboard". A Drain panel lists the runners not stopped yet, one line each: name, managed or read-only, and "job running" (with the job link when known), "stopping" or "still listening". Read-only runners sit under the heading "Waiting for idle: stop these yourself". A cut-off job shows "1 job cut off: re-run it". A runner that keeps taking jobs shows "3 jobs started since the request".
   - **Disconnect dialog:** enabled when drained. Otherwise a checkbox "Disconnect without draining" enables it and sends `force`.
   - **No prose:** every drain state is one line; there is no explanatory paragraph.
3. **Jobs:** filterable, paginated table (job, repo, workflow, branch, ran on, queue, duration, result, started) linking to GitHub.
4. **Repos:** repo → workflow → job drill-down with runs, success %, p50/p95, minutes, queue p95, machine split.
5. **Benchmarks:** repo and workflow pickers; job × machine matrix of p50, fastest marked, ratio.
6. **Capacity:** the model in sentences and numbers, per pool, with hints.
7. **Settings:** GitHub panel (Connect GitHub, the device code panel, confirm account, connected-as, effective sources, repo checklist, Disconnect with the revoke and uninstall links; the write-only tokens under "Use a token instead"), watched repos, merges/day target, Add machine (join token with optional runner spec; command shown once).
8. **Login.** Empty states say what to do next (no machines → the add-machine command; no token → where to paste it).

The UI also runs with `?mock=1`, which swaps the API client for in-browser generated data matching `internal/api`, so it can be developed and shown before the server exists. `agentsmith server --demo` runs the real server on an in-memory database seeded with fake machines and jobs.

## 8. CLI

```
agentsmith server init [--tailscale | --listen ADDR] [--public-url URL] [--tls-cert F --tls-key F] [--insecure-http] [--github-app-client-id ID --github-app-slug SLUG] [--force] [--data-dir DIR]
agentsmith server [run] [--data-dir DIR] [--listen ADDR] [--tls-cert F --tls-key F] [--insecure-http] [--demo]
agentsmith server passwd | token create [--ttl 1h] [--uses 1] [--runner-repo o/r --runner-labels a,b --runner-count N --no-default-labels]
agentsmith server github set-token [--provision]   # stdin
agentsmith server watch add|remove|list [owner/repo]
agentsmith drain <machine> --until reboot|undrain [--wait] [--timeout 30m] [--data-dir DIR]   # on the dashboard machine
agentsmith undrain <machine> [--data-dir DIR]                                               # on the dashboard machine
agentsmith join <server-url> [<join-token>|-] [--allow-http] [--name NAME]
agentsmith agent [run]
agentsmith runner list | add … | remove NAME | observe ROOT --name NAME [--repo o/r] [--id N]
agentsmith service install|uninstall|status server|agent [--user USER]
agentsmith status
agentsmith version
```

**Drain and undrain (§3.4, not built yet).** Both run on the dashboard machine and write the server's database, like `server watch`; the running server picks the change up at the machine's next heartbeat. `<machine>` is a machine id or a display name (exact, case-insensitive).

- `drain` records the request and prints the state on one line, for example `draining: 2 jobs running`.
- `--wait` returns once the machine is drained, or at `--timeout` (default 30m; `0` checks once).
- `drain` on a machine already draining only changes `until`. `undrain` on a serving machine does nothing and exits 0.

| Exit | Meaning |
|---|---|
| 0 | Recorded. With `--wait`: drained, safe to reboot. |
| 1 | Failed: unknown machine, a name that matches several machines (their ids are listed), the write limit, or a database error. |
| 2 | Usage error. |
| 3 | `--wait` timed out while still draining. The runners still waited for are listed. |
| 4 | `--wait` timed out with the request still pending: the machine is offline, or its agent predates drain. |

**Services.** As root: macOS LaunchDaemon `dev.agentsmith.<role>` with `UserName` (from `--user`, default `SUDO_USER`), `KeepAlive`, `AbandonProcessGroup` (so managed runners survive an agent restart); Linux systemd unit `agentsmith-<role>.service` with `User=`, `Restart=always`, `KillMode=process`. Not root: macOS LaunchAgent in `~/Library/LaunchAgents`; Linux `systemctl --user` unit plus a note about `loginctl enable-linger`. Logs go to `<home>/logs/<role>.log` on macOS and the journal on Linux.

## 9. Distribution

- **`scripts/install.sh`** (POSIX sh): detect OS/arch, download `agentsmith-<os>-<arch>` and `checksums.txt` from `AGENTSMITH_BASE_URL` (default: the GitHub release download URL; the server presets its own `/dl`), verify SHA-256, install to `/usr/local/bin` (sudo when needed) or `~/.local/bin`. With `--join URL`: run `agentsmith join` (token from `AGENTSMITH_JOIN_TOKEN`), then install the agent service (system service when `sudo -n true` works, else a user service). Managed runners refuse to run as root, so on a machine where you are root, join as an ordinary user or create one first.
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

Drain (§3.4, not built yet) adds: columns on `machines` for the intent (`drain_desired`, `drain_until`, `drain_rev`, `drain_requested_at`, `drain_requested_by`) and the agent's last report (`drain_reported_rev`, `drain_reported_state`, `drain_reported_at`, `drained_at`); `drain` and `cut_off` on `runners`; a `drains` table (machine, requested_at, until, drained_at, ended_at, end_reason) for the intervals of §6; and an `audit_log` table (at, actor, action, machine_id, detail_json). The schema is frozen for v0, so this is one migration to agree with the lead.

Tables: `machines`, `runners` (unique on machine + root_hash), `samples` (PK machine + t), `repos`, `runs`, `jobs` (indexes on repo/workflow/name, machine/started_at, created_at), `gh_runners`, `join_tokens`, `sessions`, `secrets`, `settings`, `schema_migrations`.

## 11. Testing

- Unit: store, analytics maths, redaction, `ps` and `.runner` parsing (fake fixtures), auth (session, origin check, rate limit, token hashing, enroll atomicity), poller against an `httptest` GitHub fake covering a re-run, a queued job with no runner, and a matrix that spans two pages.
- Integration: start the server on a random port, enroll, heartbeat with a fake runner, assert UI API responses.
- CI under 3 min: gofmt, vet, `go test -race`, four-target build, gitleaks.
- Drain: the list in §3.4, including the stop race and an agent upgrade in the middle of a job.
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
