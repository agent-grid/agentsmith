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

**Keeping managed runners alive.** The unit of supervision is the `run.sh` wrapper, not the listener: the runner deliberately has no listener for a while during retries and self-update. The agent starts `<root>/run.sh` detached (own session, output appended to `<root>/agentsmith-run.log`) and records the wrapper's pid in `<root>/agentsmith.pid`. A managed runner is alive when that pid exists and its command is still that root's `run.sh`/`run-helper.sh`, or when a listener for the root exists. Each tick, for each managed runner that is not alive and not marked `removing`, the agent takes a per-root lock and starts one wrapper, unless it runs as root or the runner root fails the ownership check (§4). At most 5 starts per hour per runner; after that it is reported `failing` until the agent restarts or `runner add/remove` touches it. The agent never stops or restarts a live runner, so an agent upgrade does not kill jobs (the agent's service unit leaves children alone, see §8). The one exception is a drain (§3.4): the keeper then starts nothing, and the agent stops a managed runner that is idle.

**`agentsmith runner remove NAME [--token -] [--force]`**: managed only. First marks the runner `removing` in `agent.json` so the keeper leaves it alone. Refuses while the runner is busy unless `--force`; the busy check is repeated under the per-root lock just before the signal (to add with §3.4, which has the same check). Stops the wrapper's own process group (the pid it recorded; SIGINT, then SIGKILL after 10 s) and checks it is gone. Runs `config.sh remove` with a removal token if one is given; if unregistering fails the directory and the `removing` state are kept so the command can be retried. Then deletes the directory and the entry.

**`agentsmith runner list`**: local table.

Cut from v0: adopting or restarting observed runners, `svc.sh`, org-scoped registration, runner auto-update control.

### 3.3 Machine stats

Every 10 s: CPU % (all cores), load 1/5/15, memory used, swap used, disk total/used of the volume holding the agent home, plus `runners_online` and `runners_busy` from the same tick (both null when discovery failed at that tick). Host facts (OS, arch, CPU model, cores, RAM, kernel, uptime, agent version) ride in every heartbeat. If a send fails, samples queue (max 60) and go with the next heartbeat.

Server keeps raw samples 7 days and buckets at query time. A janitor runs hourly.

### 3.4 Draining a machine

Status: design for issue #78, not built yet.

Drain takes one machine out of service for a reboot, an OS upgrade or removal. The machine stops taking new jobs, running jobs finish, and the dashboard then says whether it is safe to reboot. Agent Smith's own upgrade needs no drain and must stay that way: restarting the agent never touches a runner (§3.2, §8), and nothing here changes that.

**What drain promises.** Drain is best effort, and says so everywhere:

- It never signals a runner that shows a job.
- It stops idle managed runners with one SIGINT. A job handed to a runner in the instant of that stop can be interrupted.
- It reports every stop with its time, and flags a possible interruption.
- It says "safe to reboot" only when nothing on the machine can take a job.

**What GitHub's runner does.** Read from the `actions/runner` source at the `v2.338.0` tag (commit `197ca02`); links are at the end of this section. Agent Smith installs the latest runner release (§3.2), so the canary test records the runner version it ran against.

| Event | What the runner does | Source |
|---|---|---|
| SIGINT to `Runner.Listener` | The shutdown token is set. The message loop ends, **an active job is cancelled**, the session is deleted, and the listener exits 0. | [Runner.cs L359][r-ctrlc], [L852][r-finally], [JobDispatcher.cs L206][r-shutdown], [Program.cs L129][r-exit0] |
| SIGTERM to `Runner.Listener` | The same path, through the unload handler, which then waits up to 30 s. | [Runner.cs L350][r-unload], [Constants.cs L89][r-const] |
| After the acquire, before the worker | The dispatcher marks itself busy and prints `Running job: <name>`. It then waits for the first lock renewal (up to 5 retries, 1 to 10 s apart) before it starts the worker. A shutdown in that wait ends the job as cancelled **with no worker ever started**. For a broker job the listener then reports nothing to GitHub. | [JobDispatcher.cs L357][r-prework], [L791][r-renew], [L1114][r-complete] |
| A shutdown with a worker running | The worker is told `RunnerShutdown`. It logs "The runner has received a shutdown signal…" and marks the job failed. | [JobDispatcher.cs L628][r-msg], [JobRunner.cs L125][r-jobmsg], [StepsRunner.cs L152][r-failed] |
| A signal to `Runner.Worker` | SIGINT is ignored, so the listener decides. SIGTERM fails the job the same way. | [Worker Program.cs L28][r-wctrlc], [Terminal.cs L40][r-term], [Worker.cs L221][r-wunload] |
| `run-helper.sh` and `run.sh` | `run-helper.sh` runs the listener and turns the listener's exit code into its own. Listener 0, 1, 5 or an unknown code: the helper exits 0. Listener 2: the helper sleeps 5 s and exits 2. Listener 3 or 4 (a self-update): the helper waits up to about 30 s for the update and exits 2. `run.sh` starts the helper again only when the helper exits 2; any other helper code ends the wrapper. `run.sh` traps signals only when `RUNNER_MANUALLY_TRAP_SIG` is set, which the agent does not do, so a signal to the process group reaches the listener itself. | [run-helper.sh.template L36][r-helper], [run.sh L13][r-run], [L89][r-runtrap] |
| A gap without a listener | In a retry or a self-update a runner has **no listener for 5 to about 30 s** while `run.sh` and `run-helper.sh` stay alive. The service host pauses 5 s the same way. The update script can start `run.sh` again by itself. | [run-helper.sh.template L47][r-gap], [RunnerService.js L93][r-svcrelaunch], [update.sh.template L215][r-update] |
| `svc.sh stop`, a service stop | `systemctl stop` or `launchctl unload`. `runsvc.sh` turns TERM into INT, and `RunnerService.js` sends SIGINT to the listener and SIGKILL 30 s later. So a service stop can interrupt a job. | [systemd.svc.sh.template L111][r-svcstop], [darwin.svc.sh.template L87][r-svcstopmac], [runsvc.sh L5][r-runsvc], [RunnerService.js L30][r-svcjs], [unit template L9][r-unit] |
| `run.sh --once` | Read at start. The listener takes one job, then exits 0 by itself and keeps its local configuration. A job offered meanwhile is not taken. The flag prints a deprecation warning and is still kept. | [Runner.cs L312][r-once], [L568][r-oncejob], [Constants.cs L143][r-const] |
| Ephemeral (`config.sh --ephemeral`) | Read at start. The same one-job loop. The runner deletes its local configuration after its job, and also when the acknowledge answers "job not found" or the registration is gone. | [Runner.cs L331][r-once], [L699][r-ack], [L823][r-404], [L877][r-finally] |
| Job hand-over (broker) | The listener receives a job reference, acknowledges it (best effort), acquires the job, then dispatches it. | [Runner.cs L681][r-broker] |

What follows from it:

- **No signal means "finish this job, then stop".** Every stop signal cancels an active job.
- **A running listener cannot be switched to one-job mode.**
- **A worker scan alone is not enough.** A job can be acquired, and cancelled, with no worker process ever. So the agent also reads what the listener itself printed.
- **No listener does not mean stopped.** A wrapper, a service host or an update script can start a new listener after a gap. So "safe to reboot" also needs those gone, and a quiet minute.
- **The race cannot be closed from outside the runner.** A job acquired between the agent's last check and the listener handling the signal can be interrupted.
- **Not established here:** what GitHub then shows for an interrupted job (failed, cancelled, or queued again). It depends on the phase and on the service. The same goes for the exact timing of a reboot. The canary test records both.

**The instruction.** The server may ask an agent for exactly one thing: a desired state, `serve` or `drain`.

- **Where it travels:** every heartbeat response carries `drain: {desired, rev}` (§5.1). It is the only instruction in the reply; #77's `server` object beside it is information. The agent opens no port and polls nothing else.
- **`rev`:** the Unix time in milliseconds of the write, forced to increase per machine; 0 for a machine never drained. It changes whenever `desired` changes: a drain, an undrain, a reboot return, a new drain after a local undrain. A change of `until` does not change it, because the agent never learns `until`.
- **Applying it:** the agent takes the response's instruction whenever the pair `(desired, rev)` differs from the one it holds. Heartbeats are sent one at a time, so responses cannot arrive out of order.
- **Writing it:** to `agent.json` first, then acting. The write uses the existing config lock (`flock` on `.config.lock`), a temp file created `0600` and a rename, the same as `runner add` and `runner remove`. Inside the lock the agent checks that the file still holds the machine id the heartbeat was sent for; if not, the response is dropped. So a late response cannot bring an old instruction back after `join`.
- **Anything else is ignored:** a `desired` other than `serve` or `drain` leaves the current state alone and logs one line. A response without `drain` (an older server) also leaves it alone.
- **Capability:** an agent that knows drain sends `Heartbeat.drain` in every heartbeat from its first one, with `rev` null until it holds an instruction. No `drain` object means a legacy agent.
- **At start:** the agent sends its first heartbeat before the first keeper pass. If the server answers, a drain requested while the machine was down applies before anything starts. If it does not, the agent goes by its stored state.
- **What the agent may do on `drain`:** start none of its managed runners, and send one SIGINT to a managed runner that is idle. Nothing else. The instruction names no runner, path, signal or command.
- **What the agent may do on `serve`:** let the keeper start the managed runners already in `agent.json`.

**Managed runners.** While the stored state is `drain`:

1. **Keeper off.** The keeper starts nothing. It checks the stored state at the start of each pass, and again under the per-root lock just before a start.
2. **Busy runners wait.** A managed runner that shows a job is left alone.
3. **What "idle" means.** All of these, at two ticks in a row:
   - the runner has a listener and no worker in the process list;
   - its wrapper log shows no job in flight: the last `Running job:` line is followed by a `completed with result:` line, or there is none;
   - no `Running job:` line appeared between the two ticks.
4. **Reading the log.** `agentsmith-run.log` is the wrapper output the agent itself captures. The agent reads at most the last 64 KiB, tests those two fixed patterns, and never stores or sends any text from it. A job can forge its own name, so the log can only hold a stop back; the process list still has to agree.
5. **Check again under the lock.** For an idle runner the agent takes the per-root lock and checks, fresh:
   - a new, successful process list with no worker for this runner;
   - the log, as in step 3;
   - the group, as `runner remove` does: the recorded pid and start time, its own session and group, and a `run.sh` command whose directory is exactly this root (`runners/build-1` must not match `runners/build-10`). On Linux, `/proc/<pid>/cwd` must also be the root.
6. **Reserve, then signal.** Still under the per-root lock, the agent takes the config lock: the one that `join`, `agent undrain`, `runner add` and `runner remove` write under. The order is always per-root lock first, then config lock. Inside it, in this order:
   - it reads `agent.json` again: the same machine id, state `drain` with the same `rev`, no `override`, the runner managed and not `removing`, and no reservation yet for this `rev` and runner;
   - it writes a **stop reservation**: the `rev`, the runner, the verified group (pid and start time), the time and the log size;
   - only after that write succeeded, it sends one SIGINT to that process group, with the config lock still held;
   - it marks the reservation `sent`.

   So a `join` or a local undrain lands either before the check, and nothing is signalled, or after the signal. A reservation write that fails means no signal; with no reservation left behind, the next tick may try again.
7. **One signal, no more.** Drain never sends SIGKILL. A reservation, in either state, rules out another signal for that `rev` and runner. The tick never waits on a stop; the result is read on later ticks.
   - The group is gone: `stopped`.
   - The group is still there 60 s after a `sent` reservation: `stuck`, shown as "did not stop: stop it yourself".
   - **A reservation that an agent start finds not marked `sent`** is an uncertain attempted stop: the agent died around the signal and cannot know whether it went out. It is never retried. While the group lives the runner is `uncertain`, shown as "Stop not confirmed: stop it yourself". Once the group is gone it is `stopped`, with the reservation's time.
8. **Evidence of an interruption.** After a reservation the agent looks, on each tick, at the bytes the log gained since the reserved log size and at the process list. A new `Running job:` line, or a worker under that listener, marks the runner `interrupted`. That holds for an uncertain stop too.
9. **Not verifiable, not signalled.** A listener in a managed root that the pid record does not vouch for (started by hand, say) is treated as not ours to stop.
10. **`removing`.** A runner marked `removing` belongs to `runner remove`. Drain does not signal it, and it still counts for "safe to reboot" below.
11. **`runner add`** works during a drain; the new runner starts after undrain.
12. **A root agent, or a root that fails the ownership check (§4).** The keeper already starts nothing there. Drain signals nothing there either: such a managed runner is treated as not ours to stop.

On `serve` the keeper runs as before. Its start history is kept through a drain, and starts after an undrain count toward the 5 per hour cap. A runner that was `failing` before the drain is still `failing` after it.

**Best effort, stated plainly.**

- **Window:** from the last check under the lock to the listener handling SIGINT, plus the time between the acquire and the `Running job:` line. The canary test measures it.
- **When it can hit:** only when a job reaches a runner that looked idle at three checks. A runner that shows a job is never signalled.
- **What a hit costs:** one job is interrupted near its start, and someone may have to re-run it. Agent Smith cannot undo it, and cannot tell from the machine what GitHub made of it.
- **How it is shown:** every stop is listed with its time. "Possible interruption 14:02: check 1 job" appears when the agent saw evidence (step 8), or when GitHub attributes to that runner a job that was in progress within 30 s of the signal. It is a prompt to check, never a verdict.
- **How long it is kept:** the stop reservations stay in `agent.json` across an agent restart, and on the server with the drain's history row, also after the runner itself is gone.
- **Known limit, a runner that never rests:** when the queue never empties, a persistent listener goes from one job to the next and is never idle. The drain stays `draining` and shows how many jobs started since the request. The operator waits for a lull or pauses the workflows.
- **No forced drain.** Nothing here kills a job on purpose, and there is no deadline that does. `runner remove --force`, on the machine, stays the only way.

**Runners that are not ours to stop.** Observed runners, and unverified listeners in a managed root. Never signalled, never started, nothing run in their directories. The agent reports each as:

- `job`: it shows a job;
- `listening`: idle, and can still take a job;
- `wrapper`: no listener right now, but something that can start one is alive (below);
- `stopped`: none of these.

**Wrappers and launchers.** A runner without a listener is not stopped while its wrapper, service host or update script lives (table above). So the agent also looks for them in the same process list, by command line, as it does for listeners (§3.2):

- **Counted wherever they run:** `run-helper.sh`, `runsvc.sh`, `bin/RunnerService.js` and the runner's `_update.sh`.
- **`run.sh`** is a common name, so it counts only from a known runner root, or from a directory that holds `bin/Runner.Listener`.
- **Known roots:** managed roots, `observe` entries, and every root seen with a listener or a worker since the agent started.
- **They only ever withhold "safe".** Nothing is signalled, started or opened because of a match.
- **What cannot be seen:** a supervisor that leaves no process behind, such as a unit with a restart delay or a timer. The quiet minute below catches the quick ones. The rest is out of view, and is why the list says "stop these yourself".

What the machine shows:

- **One shows a job:** the machine is `draining`, with the list "Waiting for idle: stop these yourself".
- **All idle, some still listening or with a wrapper:** the machine is `idle`, shown as "Idle now · stop 1 listening runner" or "Idle now · 1 runner's wrapper still running". That is the moment to stop their services. It is **not** "safe to reboot": such a runner can take a job the next second, or after its update.
- **All stopped, wrappers included:** they no longer hold the machine back.
- **Why wait for idle before stopping one:** stopping its service while it runs a job interrupts that job (table above).

**Persistent and ephemeral runners.**

- **Persistent (every managed runner today):** as above.
- **Ephemeral or `--once` (managed ones are deferred, §12):** a busy one finishes its only job and exits by itself, so only "keeper off" applies. An idle one would be stopped like any idle runner. An ephemeral runner may then be gone for good, so undrain does not promise to bring it back.
- **Observed ephemeral runners:** each disappears after its job. Whatever starts the next one is not ours to stop. They are listed like any other runner that is not ours.

**Safe to reboot: one rule.** `drained` is the only state shown as "safe to reboot". The same rule decides the machine page, Overview, exit 0 of `server drain --wait`, and a revoke without `force`.

**On the agent.** The agent reports `drained` only when all of these held at **every scan of the last 60 s** (the quiet minute):

- the stored state is `drain`, without `override`;
- the process list succeeded and was complete (`runners_ok`);
- visibility is established (below);
- no `Runner.Worker` runs anywhere on the machine, counted from the raw process list, so a worker without a listener counts too;
- no `Runner.Listener` runs anywhere on the machine;
- no wrapper or launcher runs anywhere on the machine (above), ours or not;
- no managed runner has a live wrapper, `removing` ones included.

A scan that fails, is incomplete, or shows any of these starts the minute again. The count lives in memory, so an agent restart starts it again too. The agent reports `idle` when nothing shows a job and every managed runner is stopped, but a listener, a wrapper, the view or the quiet minute still holds it back. It reports `draining` otherwise.

**Visibility.** A process list that succeeds can still be blind. Visibility is established only when all of these hold:

- the list shows pid 1;
- it shows at least one process of another user;
- on Linux, `/proc` is mounted without `hidepid`, read from the mount options. If they cannot be read, visibility is not established.

Otherwise the agent reports `limited_view`. The machine can reach `idle`, shown as "Idle as far as visible · cannot see other users' processes", and never `drained`.

**On the server: the ready streak.** The server keeps a ready streak on the machine row. Every heartbeat is weighed against it in the heartbeat's own transaction, so the streak and its end survive a server restart.

- **A clean scan** is a heartbeat where all of these hold:
  - its report is for the machine's current `rev` and says `drained`, without `limited_view` or `override`;
  - its runner snapshot is complete (`runners_ok`) and shows no listener, no busy runner, and no runner in a drain state other than `stopped`.
- **It extends the streak** only when its `sent_at` is strictly later than the `sent_at` of the last scan counted. The streak then stores that `sent_at` and the time the server received it.
- **A clean scan with an equal or earlier `sent_at`** is a repeat. It does not count, does not refresh the time, and does not end the streak.
- **Everything else ends the streak at once**, whatever its `sent_at`: a failed or incomplete scan, a heartbeat without a `drain` object, another `rev`, any state but `drained`, `limited_view`, `override`, or a snapshot that shows a listener, a busy runner or a runner not `stopped`.
- **A change of `rev`** ends it too.

The server shows `drained` only when all of these hold:

- the streak holds two or more scans for the current `rev`. They are distinct and ordered by the rule above;
- the last one was received at most 30 s ago;
- GitHub shows no job in progress for the machine or for its runners' GitHub ids. The poller's view can be a poll interval old, so this can only withhold "safe", never grant it.

The machine page, Overview, `server drain --wait` and revoke all read this one result. None of them looks at the stored report by itself.

Otherwise:

- **Out of view.** "Safe" covers the runners this host can see. A VM or a container in another pid namespace is not seen.
- **No runners at all:** the agent reports `drained` after its first quiet minute. The streak rule still applies.
- **Offline, a failed scan, a legacy heartbeat:** the state shown is the last one stored, marked `stale` ("last known"). It never counts as safe. A heartbeat without a `drain` object also clears the stored report.
- **"Safe" is about CI jobs only.**

**Persistence.**

- **Server:** the intent (`desired`, `until`, `rev`, who and when), the boot baseline, the agent's last report and the ready streak are columns on the machine row. A `drains` row records each drain from request to end, with its stops. Nothing lives in memory, so a server restart changes nothing.
- **Agent:** `agent.json` holds `drain`: the instruction, an `override` mark (local undrain, below) and the stop reservations.
- **Agent restart or upgrade:** the stored state is read before the first keeper pass. The idle count and the quiet minute start again. Stop reservations are read back and never repeated.
- **Server unreachable:** the agent keeps its stored state. A draining machine keeps draining, and a serving one keeps serving.
- **Restored database:** the server's intent wins, like every other setting in the backup.
- **`agentsmith join`:** a new enrollment drops the stored drain. It belonged to the old machine id.

**Reboots.** The operator says at drain time how the drain ends. `until` is required; there is no default.

- **`until: undrain`:** the machine stays drained through any number of reboots until someone undrains it. Use it for removal and for upgrades that reboot more than once.
- **`until: reboot`:** the machine returns to service at its next boot.
- **Boot id:** each drain report carries `boot`, the first 12 hex digits of the SHA-256 of the kernel's boot id (`/proc/sys/kernel/random/boot_id` on Linux, `kern.bootsessionuuid` on macOS). The id itself stays on the machine.
- **Baseline:** the server stores the `boot` of the first report for the drain's `rev`. It replaces it with the latest reported `boot` whenever `until` is changed to `reboot`.
- **The return.** The server returns the machine to service when all of these hold:
  - the intent is `drain` with `until: reboot`;
  - the agent reported this `rev`, so it had applied the drain;
  - the report's `boot` is present and differs from the baseline;
  - the server itself saw 30 s or more without a heartbeat from the machine, and that silence ended after the request and after the last change of `until` to `reboot`.
- **In one transaction:** the intent becomes `serve` with a new `rev`, the `drains` row ends with reason `reboot`, and one audit row is written. A repeated report finds the intent already `serve`, so a lost reply changes nothing.
- **On the machine:** after a boot the agent still holds `drain`, starts nothing, and waits for the answer. The keeper starts the runners on the tick after it.
- **Changed mind:** the operator can switch `until` while the machine is down. The agent asks before it serves, so the latest choice wins.
- **Server down at boot:** the machine stays drained until the server answers.
- **A reboot faster than 30 s of silence:** no automatic return. The line reads "Drained · rebooted: undrain to return".
- **No boot id:** `boot` is absent, so the drain ends only by undrain.
- **Drain requested while the machine is down:** it applies at the first heartbeat after start (above). The baseline is taken then, so the machine returns after the boot that follows.
- **Agent restart without a reboot:** same boot id, so nothing returns.

**Local undrain.** `agentsmith agent undrain`, run on the machine as the agent's account, puts that machine back in service without the server. It reads and writes `agent.json` under the ownership rule of §4, like every command that touches it. It is the way out when the server is gone, downgraded or has revoked the machine.

- **What it does:** it sets `override` on the stored instruction, under the config lock. The running agent sees the changed file on its next tick, and the keeper runs again.
- **No new privilege:** that account can already edit `agent.json` and start `run.sh`. The command is local only; nothing on the network can ask for it.
- **What the server sees:** the report says `serving` with `override` for the current `rev`. The server keeps its intent. It shows the machine as `overridden` ("Undrained locally 14:05"), ends the drain interval, and writes one audit row per `rev` (`agent`, `local_undrain`).
- **How long it lasts:** until the server sends a different `(desired, rev)`. Undrain in the dashboard settles it as `serve`; Drain issues a new `rev` and drains again.

**State machine.** `Machine.drain` is absent while serving.

```
serving ──drain──▶ pending ──agent reports this rev──▶ draining ──▶ idle ──▶ drained
   ▲                  │                                   ▲  ▲       │         │
   │                  │                                   │  └───────┴─────────┘  a runner shows a job,
   │                  │                                   │                       or a listener appears
   └──────────────────┴── undrain, a reboot return, a new drain after a local undrain ◀── overridden
```

| State | Meaning | One line in the UI |
|---|---|---|
| `pending` | Requested; the agent has not reported this `rev`. Reason `offline`, `unsupported` (a legacy agent is online) or `waiting` (a capable agent has not applied it yet). | "Drain requested: machine offline" · "Agent too old to drain" · "Waiting for agent acknowledgement" |
| `draining` | Applied. A runner shows a job, is being stopped, did not stop or has an unconfirmed stop; or GitHub still shows a job. | "Draining: 2 jobs running" · "Draining: stopping 1 runner" · "Draining: 1 runner did not stop" · "Draining: 1 stop not confirmed" · "Draining: GitHub still shows 1 job" |
| `idle` | Nothing shows a job and every managed runner is stopped, but something could still take one, or the quiet minute is not over. | "Idle now · stop 1 listening runner" · "Idle now · 1 runner's wrapper still running" · "Idle now · confirming for 60 s" · "Idle as far as visible · cannot see other users' processes" |
| `drained` | The one rule above holds. | "Drained: safe to reboot" |
| `overridden` | Undrained on the machine itself. | "Undrained locally 14:05" |

- **Stale:** any state can carry `stale: true`, shown as "· offline, last known 14:02". A stale state is never safe.
- **Undrain:** allowed from every state. Runners already stopped start again; busy ones were never touched. Until the agent reports the new `rev`, the machine shows "Returning: waiting for agent" (`Machine.returning`).
- **Removal:** revoking a machine needs `drain.state = drained`, checked again inside the revoke transaction with the 30 s freshness rule, or an explicit `force`. Revoke never stops a runner, so removing a machine that still serves leaves its runners taking jobs unseen. A machine that last reported drained and is now offline needs `force`; the dialog shows "Last known: drained 14:02". A revoked machine that was drained stays drained, because its agent gets 401 and no longer hears from the server. `agentsmith agent undrain` or a new `join` brings it back.
- **Capacity and utilization:** time inside a drain interval is left out (§6). Jobs that ran there still count as work done.

**What the UI must say.** Someone about to drain a machine in the middle of a long job must not have to guess what happens to it. One fixed line says it: **"Waits for running jobs to finish; never stops a running job"**.

- **Where:** in the Drain dialog, above the Drain button, and on the machine page beside the state while it is `draining`.
- **Why "running":** the line claims only what holds. A job that arrives in the instant an idle runner is stopped can be interrupted (best effort, above), and that case has its own line, "Possible interruption".
- **Still no prose:** it is one line in both places, never a paragraph.

**Who can drain.** The dashboard admin (session, browser-write rules) and whoever owns the server's data directory (`agentsmith server drain`, which writes the database like `server watch`). No agent can drain a machine, its own included.

**Security.**

- **The credential is not widened.** `asa_` still only authenticates heartbeats for its own machine. It cannot read or set the intent. Three heartbeat fields now have an effect, each on that machine only:
  - **The drain report** feeds the state shown. A forged `drained` could be read as "safe to reboot", so it also needs two distinct, ordered scans (the ready streak) and no job in progress on GitHub.
  - **`boot`** can end an `until: reboot` drain. The server also needs 30 s of silence it saw itself. A remote holder of a leaked credential cannot silence the real agent, which reports every 10 s. A local attacker can already edit `agent.json`. It cannot end an `until: undrain` drain or start a drain.
  - **`override`** changes what is shown and writes one audit row per `rev`. It never changes the intent, so it cannot make the real agent start anything.
- **The instruction is bounded.** `serve` or `drain`, nothing else. The worst a server, or anyone who could forge its response, can do with it:
  - keep managed runners stopped, or start the ones already configured;
  - send one SIGINT to a managed runner that looked idle at three checks. It cannot be aimed at a running job, and a job that arrives in that instant can be interrupted (best effort, above).

  It cannot send SIGKILL, name a process, run a command or touch a runner that is not ours.
- **Forged or replayed responses.** The agent talks to the server over verified TLS, or over plain HTTP only on an overlay the admin approved (§4). Whoever can forge or replay a response there can already serve a different binary through `/dl`. So the response is not signed, and the bound above is the limit of the damage.
- **Denial of service.**
  - A stolen admin session can drain every machine. Jobs then wait in GitHub's queue. `server passwd` purges every session (§4), and undrain is never refused.
  - **Only starting a drain is limited:** the dashboard may start at most 6 drains per machine per hour (429 with `Retry-After`). The count is the `drain` audit rows for that machine in the last hour, from any actor. Counting and inserting happen in one transaction, because the server and the CLI write from separate processes.
  - **Never limited:** undrain, a change of `until`, revoke, and anything from the CLI.
  - **No-op writes** (undrain while serving, the same `until` again) write no row and are never refused.
  - A job on a CI machine can already stop its sibling runners (§4), so drain gives it nothing new.
- **Audit log.** Every real transition is one row in `audit_log` and one INFO log line.
  - **Fields:** time, actor (`dashboard`, `cli` or `agent`), action (`drain`, `until_changed`, `undrain`, `reboot_return`, `local_undrain`, `revoke`), machine id.
  - **`detail_json`:** a fixed set of fields, never free text: `until`, `forced`, `state`, `prev_rev`, `rev`, the machine's display name and, for `dashboard`, the client IP. The IP is the socket peer, never a forwarded header.
  - **No token, no request body.** Rows have no cascade, so they outlive the machine.
  - **Kept:** row growth is bounded by real transitions. A page for the log and a retention rule come later; the machine page shows the latest drain line.
- **The CLI.**
  - It refuses to run when the effective user does not own the data directory, so `sudo` cannot leave root-owned database files behind. The same check goes on `server watch`.
  - It needs an initialized database and never creates one.
  - It strips control characters (C0, C1, ESC and DEL) from machine and runner names before printing; they are attacker-influenced (§4).
  - **Choosing the machine:** an exact id wins. Otherwise the name must match exactly one machine (case-insensitive). An input that is one machine's id and another machine's name is refused as ambiguous.
- **What leaves the machine:** per runner its drain state, the signal time and the `interrupted` mark; per machine the report with the 12-digit `boot` hash. No path, no boot id, no text from any log.

**Tests to write.**

- **Agent, with a fake process list, log and clock:**
  - the keeper starts nothing while draining, also right after a restart and in its locked pre-start check;
  - a runner that shows a job is never signalled: a worker, or a `Running job:` line without its `completed` line;
  - a dispatch held before the first renewal (a `Running job:` line, no worker) blocks the stop;
  - a job that ran entirely between two ticks resets the idle count;
  - an idle runner gets exactly one SIGINT, after two idle ticks and the fresh check under the lock;
  - a worker that appears between the tick and the locked check means no signal;
  - never SIGKILL;
  - `stuck` after 60 s;
  - a `Running job:` line or a worker after the signal marks `interrupted`, and nothing is claimed as confirmed.
- **Agent, ownership:**
  - an observed runner is never signalled, in any state;
  - an unverified listener in a managed root is never signalled;
  - a root agent, and a managed root that fails the ownership check, signal nothing;
  - `runners/build-1` does not match `runners/build-10`;
  - a missing or corrupt pid record, a wrapper leader that exited while a member survives, and a reused group id each mean no signal;
  - a `removing` runner is not signalled and still blocks `drained`;
  - a concurrent `runner remove` and a config update lose no write;
  - a failed reservation write means no signal, and the next tick may try again;
  - the agent dies after the reservation and before the signal: after the restart nothing is signalled, and the runner is `uncertain`;
  - the agent dies after the signal and before the `sent` mark: the same, with no second signal;
  - a `sent` reservation survives a restart with no second signal, also when the group ignored the SIGINT;
  - a `join` or an `agent undrain` that lands first means no reservation and no signal;
  - the lock order is per-root, then config, and two roots stopping at once do not deadlock;
  - heartbeats keep going with several stuck roots.
- **Agent, the instruction:**
  - it is written before acting;
  - an unknown `desired` and a missing `drain` are ignored;
  - `(desired, rev)` is compared as a pair;
  - a response for an old machine id is dropped after `join`;
  - the first heartbeat goes out before the first keeper pass;
  - `boot` is absent without a boot id;
  - nothing starts before the server answers after a reboot;
  - `agent undrain` sets `override`, survives a restart, and ends when a different instruction arrives.
- **The one rule, table-tested through all four consumers (the machine page, Overview, `server drain --wait` and revoke):**
  - no runners;
  - observed only, idle and busy;
  - an unverified listener in a managed root;
  - a live `removing` runner;
  - a worker without a listener;
  - a managed wrapper in a retry gap;
  - **an observed runner in its update gap:** no listener for 30 s while `run.sh` and `run-helper.sh` live, then a new listener. Never `drained` during the gap, and `idle` with "wrapper still running";
  - an observed service host (`runsvc.sh`, `RunnerService.js`) or `_update.sh` alone;
  - a `run.sh` outside any runner root, which does not count;
  - a sighting in the quiet minute, which starts it again, and an agent restart, which does too;
  - a failed or incomplete scan;
  - a limited view: `hidepid`, unreadable mount options, no pid 1, no process of another user;
  - offline after drained;
  - one clean scan only;
  - the same clean scan sent twice (equal `sent_at`): it counts once and does not refresh the time;
  - two clean scans, then a failed, incomplete, legacy, other-`rev` or contradicting heartbeat: not safe at once, also when its `sent_at` is older;
  - a server restart between the two scans, and one right after the streak ended;
  - a job in progress on GitHub;
  - a superseded wait.
- **Server, reports:**
  - a report without an accepted snapshot is not stored;
  - a late report for the same `rev` cannot bring `drained` back, and a rejected report leaves no usable readiness behind;
  - a legacy heartbeat after a downgrade clears the report;
  - the allowed pairs of `desired` and `state`;
  - the real legacy request and response shapes in both directions;
  - `rev` 0 at the start;
  - "Agent too old to drain" against "Waiting for agent acknowledgement";
  - lost responses.
- **Server, reboots:**
  - a return needs `until: reboot`, the applied `rev`, a new `boot` and the silence;
  - a forged `boot` without silence does nothing;
  - `until: undrain` survives a reboot;
  - switching to `until: reboot` after a reboot waits for the next one;
  - an `until` edit while offline;
  - the agent offline at the request;
  - a boot without the server;
  - a repeated report after a lost reply;
  - a server restart while pending and in mid-drain.
- **Server, writes:**
  - 401 and 403 on both writes, including a `DELETE` without `Origin` or `Content-Type: application/json`;
  - the seventh drain start from the dashboard gets 429, while undrain, `until`, revoke and the CLI are never refused;
  - a no-op writes no row;
  - the CLI and the dashboard racing each other, a reboot return and a revoke leave one interval and one audit row per real transition;
  - revoke answers 409 unless drained and fresh, or forced;
  - a heartbeat cannot set the intent;
  - a forged `override` leaves the intent alone.
- **Migration:**
  - a populated v1 database migrates, reopens, and keeps its samples, jobs and runner identities;
  - existing machines default to `serve`, `rev` 0, with no report and no streak;
  - an older binary refuses the newer schema;
  - **backup:** with the server writing and the WAL not checkpointed, a row committed just before the backup is in a `VACUUM INTO` backup and in a stop, checkpoint and copy backup. It is missing from a plain copy of `agentsmith.db`, which is the negative case;
  - **restore:** the verified backup, put back with the three live files moved aside, opens with the old server and the old CLI. They see the old schema version and that row.
- **Maths, with numeric goldens:**
  - a drain that starts and ends between two samples;
  - one that spans the whole window;
  - two drains in one bucket;
  - delayed samples;
  - a pool with every machine draining, and a mixed one;
  - a machine offline for part of the interval.

  Check both sides of coverage, the current counts, peak and available minutes, and that job totals and host charts are unchanged.
- **CLI:** each exit code; a name that matches two machines; an id against another machine's name; escapes in a name; a data directory owned by someone else; a missing database.
- **Agent upgrade mid-job (must keep passing, serving and draining):** replace the binary and restart the agent service while a job runs. The job finishes, the wrapper pid is unchanged, and a draining machine is still draining afterwards.
- **Live, on the canary VM, with the runner version recorded:**
  - the upgrade test above;
  - drain mid-job, then drained, then a reboot with `until: reboot` and the return;
  - the same with `until: undrain`, which stays drained;
  - an observed runner listed and untouched, and `idle` until it is stopped;
  - a full queue;
  - the race: dispatch jobs in a loop while draining an idle runner, then reconcile the runner's log with what GitHub shows for each job. A clean loop measures how often it hits under those conditions, nothing more.

**Considered and not chosen.**

- **`--once` with a relaunch between jobs.** It would end the never-rests limit and the race for busy runners. It restarts the listener after every job and leans on a flag marked for deprecation. Later, and only as an opt-in per runner. A planned exit 0 must then not count toward the start cap, and a crash loop must still trip it.
- **A forced drain or a deadline that kills jobs.** It would hand a stolen session, or a forged response, a remote way to kill jobs. That breaks the bound above.
- **Adopting a local undrain as the server's intent.** A forged heartbeat could then end any drain.
- **Delete the runner's registration on GitHub when idle.** It would move the busy check to GitHub's side (whether GitHub refuses to delete a busy runner was not checked). Undrain would need a new registration token for an enrolled machine, which widens what the server hands to agents (§4, §12).
- **Remove the runner's labels through the API.** It needs an administration token and a GitHub call on the drain path, and does nothing for jobs that ask only for the default labels (whether those can be removed was not checked).
- **Freeze the listener (SIGSTOP), then decide.** It barely narrows the window and can leave a frozen runner behind.

**Decided by default (revisitable before release).** The owner's coordinator took each recommended default. Each entry says what changes if the owner overrides it.

1. **Drain is best effort and stops only idle runners.**
   - **Default:** one SIGINT to a managed runner that looks idle; a runner that shows a job is never signalled.
   - **If overridden (never signal):** steps 3 to 8 of "Managed runners" go, with the stop reservations and `interrupted`. Idle managed runners are then listed under "stop these yourself", and the machine waits in `idle` until the operator stops them.
2. **A fast reboot needs a manual undrain.**
   - **Default:** a reboot with less than 30 s of silence does not return by itself; the state reads "rebooted: undrain to return".
   - **If overridden (a shorter silence, or none):** the threshold in "The return" changes, and the Security entry for `boot` has to say how far a forged return is then still held back.
3. **With no GitHub data, the agent's report decides "safe to reboot".**
   - **Default:** GitHub can only withhold "safe".
   - **If overridden (GitHub must confirm):** the server's rule gains "a successful poll newer than the report", `drained` gains a reason for "GitHub not checked", and drain needs a working token.
4. **Revoking a drained machine that is offline needs `force`.**
   - **Default:** the dialog shows "Last known: drained 14:02" and asks for the checkbox.
   - **If overridden:** revoke accepts a stale `drained`, and the freshness check in the revoke transaction applies only to machines that are online.
5. **Migrations: #77 is v2, drain is v3.**
   - **Default:** as in §10.
   - **If overridden:** only the two numbers change. Both migrations are additive and independent.

[r-run]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutroot/run.sh#L13-L30
[r-runtrap]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutroot/run.sh#L89-L93
[r-helper]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutroot/run-helper.sh.template#L36-L81
[r-gap]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutroot/run-helper.sh.template#L47-L74
[r-svcrelaunch]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutbin/RunnerService.js#L93-L141
[r-update]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutbin/update.sh.template#L215-L220
[r-ctrlc]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/Runner.cs#L359-L391
[r-unload]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/Runner.cs#L350-L357
[r-once]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/Runner.cs#L312-L331
[r-oncejob]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/Runner.cs#L568-L603
[r-broker]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/Runner.cs#L681-L769
[r-ack]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/Runner.cs#L699-L704
[r-404]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/Runner.cs#L823-L830
[r-finally]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/Runner.cs#L852-L880
[r-exit0]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/Program.cs#L129-L133
[r-shutdown]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/JobDispatcher.cs#L206-L252
[r-prework]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/JobDispatcher.cs#L357-L418
[r-renew]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/JobDispatcher.cs#L791-L820
[r-msg]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/JobDispatcher.cs#L628-L639
[r-complete]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Listener/JobDispatcher.cs#L1114-L1128
[r-jobmsg]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Worker/JobRunner.cs#L125-L134
[r-failed]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Worker/StepsRunner.cs#L152-L154
[r-wctrlc]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Worker/Program.cs#L28-L31
[r-term]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Common/Terminal.cs#L40-L44
[r-wunload]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Worker/Worker.cs#L221-L228
[r-const]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Runner.Common/Constants.cs#L89-L162
[r-svcstop]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutbin/systemd.svc.sh.template#L111-L115
[r-svcstopmac]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutbin/darwin.svc.sh.template#L87-L92
[r-runsvc]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutbin/runsvc.sh#L5
[r-svcjs]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutbin/RunnerService.js#L30-L40
[r-unit]: https://github.com/actions/runner/blob/197ca027b90de199464dee3bb9ff198a1db60967/src/Misc/layoutbin/actions.runner.service.template#L9-L11

## 4. Security model

The dashboard is for a private network (Tailscale, WireGuard or a trusted LAN). We defend against: other hosts on the network, a leaked join token or agent credential, a CI job on a runner trying to reach Agent Smith's secrets, and secrets leaking through UI, logs or API.

- **Bind and URL.** Default listen is `127.0.0.1:7878`. `server init --tailscale` asks the local `tailscale ip -4` and binds only that address. Any other address needs an explicit `--listen`. `public_url` (flag `--public-url`, stored in `server.json`) is what join commands and the installer use. Plain HTTP to a non-loopback address is only for an encrypted overlay, and the admin has to say so: `server init --tailscale` records `plain_http_ok`, any other non-loopback http URL needs `--insecure-http`. Without that approval or TLS, `server run` refuses to start on a non-loopback address (and join tokens are refused); a `--listen` override that differs from the stored address needs `run --insecure-http` again. `--tls-cert/--tls-key` turn on HTTPS.
- **Agent side of transport.** `join` and the agent refuse a plain `http://` server that is not loopback unless enrolled with `--allow-http` (the generated join command adds it when `public_url` is http). With https the certificate is always verified.
- **Dashboard login.** One admin. `server init` generates a 24-character password, prints it once, stores bcrypt (cost 12). `server passwd` resets (stdin or generated). Session: 32 random bytes in cookie `as_session` (`HttpOnly`, `SameSite=Strict`, `Path=/`, `Secure` under TLS); the server stores only its SHA-256; 14-day expiry; logout deletes it. Login: 5 failures per 5 min per client IP, then 429. Constant-time comparisons. Login runs bcrypt outside any write transaction, then inserts the session in one transaction that first re-reads the stored hash and inserts only if it is still the hash that was checked. A reset writes a new hash (fresh salt, even for the same password) and purges sessions in one transaction, so a login that overlaps a reset either fails with 401 or has its session purged; it never keeps a session for the old password. That purge is also how a stolen session is ended (§3.4).
- **Browser boundary.** Everything under `/api/ui/` except `POST /api/ui/login` needs a session. Every state-changing request, login included, must carry an `Origin` equal to `public_url`'s origin or to `scheme://Host` of the request, and `Content-Type: application/json`; otherwise 403. Responses carry `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and a CSP of `default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:`. The UI writes all dynamic text with `textContent` and only links to `https://github.com/…` URLs. Runner, branch, workflow and job names are attacker-influenced strings.
- **Enrollment.** Join token: `asj_` + 32 random bytes (base32), stored as SHA-256 with expiry (default 1 h) and uses (default 1). Enroll is one transaction: check expiry and uses, decrement, create machine and credential. The agent credential is `asa_` + 32 random bytes, stored as SHA-256 server-side and in `agent.json` (`0600`) on the machine. The token is read from `AGENTSMITH_JOIN_TOKEN` or stdin (`-`); passing it as an argument works but is discouraged. The pasted one-line command puts a single-use, one-hour token in shell history; the installer also accepts no token and then prompts for it on the terminal without echo. Responses that carry tokens set `Cache-Control: no-store`. A join token with a runner spec is single-use and lasts at most 1 hour: creating one with other uses or TTL is refused with 400, and enroll refuses a stored one that exceeds those limits with 403.
- **Agent credential = heartbeat only.** It authenticates heartbeats for its own machine (the machine id comes from the credential, never from the body). It cannot read dashboard data and cannot mint GitHub tokens. Revoking a machine in the UI deletes the credential; the agent then gets 401 and stops sending.
- **The only instruction to an agent.** A heartbeat reply holds the time, `server` (information, never an instruction; #77, §9.1) and `drain` (the one instruction: `serve` or `drain`, §3.4). Both are optional on the wire: a server that predates either leaves it out. Nothing in any reply makes an agent download, replace or run anything. `drain` names no runner, path or command. The agent can act on it only by not starting its managed runners and by sending one SIGINT to one that is idle, never SIGKILL. That stop is best effort (§3.4). The credential gains no new call, and §3.4 lists what its heartbeats can now affect.
- **Runner provisioning.** A registration token is minted only (a) at enroll time, when the admin created the join token with a runner spec, for exactly that repo, and (b) by the operator on their own (`--token -`). The repo must be on the watch list. The token is handed to `config.sh` through the environment and is never logged, stored or shown.
- **GitHub token.** Lives only in the server's SQLite `secrets` table (`0600` file in a `0700` dir). No API returns it; Settings shows only "configured". A fine-grained PAT has one repository selection and one permission set, so least privilege needs two tokens: the poll token (`Actions: read` on the watched repos, plus `Administration: read` if you want runner labels) and an optional provision token (`Administration: write` on only the repos where the server may register runners). Registration tokens are minted with the provision token, falling back to the poll token.
- **Connect GitHub (device flow).** See §4.1. The app connection is read-only; the provision PAT stays the only way to register runners, and the pasted poll PAT stays as a fallback.
- **Process isolation.** Run the server under an OS account that no CI job runs as; otherwise a job can read the database. The agent and its managed runners share an account, so treat them as one trust domain: a job there can read and rewrite `agent.json`, replace runner files and interfere with sibling runners on that account. What it gains from Agent Smith is bounded to forged heartbeats for that one machine. Keep that account without sudo, and keep the server's credentials, binary and service files unwritable by any account that runs jobs.
- **Agent state ownership.** `agent run` refuses to start, with a one-line error naming the path, unless the agent home is trusted. A path is trusted when it is walked as the kernel resolves it, one component at a time from `/`, and every directory passed through (including those reached only by following a symlink) and the final file are owned by the agent's effective UID or root, are not group- or world-writable, and carry no ACL entry granting write to another account. Shared sticky directories such as `/tmp` are world-writable, so they do not qualify. Each symlink on the way must itself be owned by the effective UID or root, and the walk continues on its target; the root-owned macOS links `/var`, `/tmp`, `/etc` → `/private/…` pass on that basis. ACLs: on macOS any *allow* entry for someone other than the owner or root granting `write`, `append`, `add_file`, `add_subdirectory`, `delete_child`, `delete`, `writeattr`, `writeextattr`, `writesecurity` or `chown` makes the path untrusted; deny-only entries (the default home's `group:everyone deny delete`) are fine. Without cgo the ACL is read by running `/bin/ls -ldeq` with a fixed environment, and output it cannot parse fails closed. On Linux a `system.posix_acl_access` named user (other than the owner or root) or named group entry with write makes it untrusted. Once every traversed directory is trusted no other account can rename, replace or redirect anything on the path, so opening or executing it by path afterwards reaches what was checked. `agent.json` must also be owned by the effective UID or root with no foreign ACL grant, for every command that reads it. Before creating its lock or starting a managed runner the keeper checks the runner root, and before exec it checks `run.sh` the same way; otherwise the runner is reported `failing` and the refusal is logged once. Observed runners are only read, so their ownership is not checked.
- **Root agent is observe-only.** Under effective UID 0 the keeper never starts managed runners: their files belong to the runner account, and running them as root would cross that account boundary. Managed runners are still discovered and reported. The agent logs one warning the first time it skips them. `runner add` and `runner remove` already refuse root. Run the agent as the runner account (`service install agent --user USER`).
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
// Sent in every response; a machine never drained gets "serve", rev 0.
type DrainOrder struct {
	Desired string `json:"desired"` // "serve" | "drain"; anything else is ignored
	Rev     int64  `json:"rev"`     // Unix ms of the write; changes when desired changes
}

// Heartbeat.Drain: sent in every heartbeat by an agent that knows drain.
type DrainReport struct {
	Rev         *int64 `json:"rev"`                    // the instruction held; null before the first one
	State       string `json:"state"`                  // "serving" | "draining" | "idle" | "drained"
	Override    bool   `json:"override,omitempty"`     // serving by a local undrain, against this rev
	Boot        string `json:"boot,omitempty"`         // first 12 hex of sha256(kernel boot id)
	LimitedView bool   `json:"limited_view,omitempty"` // cannot see other users' processes
}
```

- `HeartbeatResponse` gains `drain *DrainOrder`; `server_time` stays, and so does #77's informational `server`. `Heartbeat` gains `drain *DrainReport`.
- `RunnerState` gains three fields, set only while the agent holds `drain`:
  - `drain`: `job` (shows a job), `stopping` (managed, idle, signalled or about to be), `stuck` (signalled, did not stop), `uncertain` (a stop was reserved and its outcome is unknown), `stopped`, `listening` (not ours to stop, idle, can still take a job) or `wrapper` (not ours, no listener now, but a wrapper or launcher lives);
  - `signalled_at`: the time of the stop reservation;
  - `interrupted`: evidence of a job around that stop.
- **What the server stores.** A report is stored, for display, only when all of these hold; otherwise it is not stored:
  - its `rev` equals the machine's current `rev`;
  - the same heartbeat's runner snapshot was accepted (`runners_ok`, and `sent_at` not older than the stored one);
  - `state` fits the instruction: `serving` for `serve`; `draining`, `idle` or `drained` for `drain`; `serving` for `drain` only with `override`.
- **What decides `drained`.** Never the stored report by itself. Every heartbeat, stored or not, goes through the ready streak of §3.4, which is stricter: `sent_at` must be strictly later, and a failed, incomplete or contradicting heartbeat ends the streak in the same transaction.
- **A heartbeat without `drain`** comes from a legacy agent and clears the stored report. The rest of every heartbeat is handled as today.
- **A server that predates drain** ignores the report and sends no instruction. Both directions are additive: no existing field changes.
- **#77:** if its `protocol_version` lands first, drain does not raise it. The report's presence is the capability signal.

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
| POST | `/api/ui/machines/{id}/revoke` body `MachineRevoke` (`force`) | 204; 409 `conflict` unless the machine is `drained` by the rule of §3.4 at that moment, or `force` is true. Never rate-limited |
| PUT | `/api/ui/machines/{id}/drain` body `DrainRequest` (`until`: `reboot` or `undrain`) | `Machine`. Starts a drain, changes `until` of the current one, or issues a new `rev` after a local undrain. 400 without a valid `until`. Only a drain start is limited: 429 with `Retry-After` past 6 per machine per hour. The same `until` again changes nothing and is never refused |
| DELETE | `/api/ui/machines/{id}/drain` | `Machine`. Undrain. Never rate-limited; a serving machine answers 200 unchanged. It has no body and still needs `Origin` and `Content-Type: application/json` |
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
	State            string        `json:"state"`                 // "pending" | "draining" | "idle" | "drained" | "overridden"
	Reason           string        `json:"reason,omitempty"`      // see the list below
	Until            string        `json:"until"`                 // "reboot" | "undrain"
	RequestedAt      time.Time     `json:"requested_at"`
	RequestedBy      string        `json:"requested_by"`          // "dashboard" | "cli"
	ReportedAt       *time.Time    `json:"reported_at,omitempty"` // the report this state rests on
	DrainedAt        *time.Time    `json:"drained_at,omitempty"`  // when it last became drained
	Stale            bool          `json:"stale,omitempty"`       // last known; never safe
	Runners          []DrainRunner `json:"runners"`               // every runner of the machine, and every stop of this drain
	JobsStartedSince int           `json:"jobs_started_since"`    // jobs GitHub shows starting here after the request
}

type DrainRunner struct {
	RootHash    string     `json:"root_hash"`
	Name        string     `json:"name,omitempty"`
	Managed     bool       `json:"managed"`
	State       string     `json:"state"`                  // "job" | "stopping" | "stuck" | "uncertain" | "stopped" | "listening" | "wrapper"
	SignalledAt *time.Time `json:"signalled_at,omitempty"` // the time of the stop reservation
	Interrupted bool       `json:"interrupted,omitempty"`  // possible interruption: check Jobs
	Jobs        []Job      `json:"jobs,omitempty"`         // GitHub's jobs for this runner: in progress now, or within 30 s of SignalledAt
}

// Overview.Draining: one entry per machine with a drain, by name.
type DrainSummary struct {
	MachineID   string     `json:"machine_id"`
	MachineName string     `json:"machine_name"`
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"`
	Until       string     `json:"until"`
	Stale       bool       `json:"stale,omitempty"`
	ReportedAt  *time.Time `json:"reported_at,omitempty"`
	Waiting     int        `json:"waiting"`   // runners in state job, stopping, stuck or uncertain
	Listening   int        `json:"listening"` // runners in state listening or wrapper
}
```

- **`reason`:**
  - `pending`: `offline`, `unsupported` or `waiting`;
  - `draining`: `github_job` when only GitHub's view holds it back;
  - `idle`: `listening`, `wrapper`, `quiet` (the quiet minute is not over) or `limited_view`;
  - `drained`: `rebooted` when a new boot was reported without the 30 s of silence.
- **`interrupted`** is true when the agent reported it, or when `jobs` holds a job that was in progress within 30 s of `signalled_at`.
- **Stops outlive runners:** a stop is kept with the drain's history row, so `runners` still lists it after the runner is gone.
- `Machine` gains `drain *MachineDrain` and `returning` (an undrain the agent has not reported yet). `Overview` gains `draining []DrainSummary`. `CapacityPool` gains `machines_draining`.
- `Counts` gains `draining`: machines with a drain, or runners on such machines. They are left out of `online`, `busy` and `offline`, so `total = online + offline + draining`.
- `Machine.status` keeps its three values; drain is a second fact beside it.

`Machine` sparklines: `spark_t` lists the start of each clock hour in the last 24 h that has samples, oldest first; `cpu_spark`, `mem_spark` and `disk_spark` hold that hour's average CPU %, memory % (of `host.mem_total`) and disk % (used ÷ total per sample), index for index. Hours without samples are left out of all four arrays, so the series have no nulls; the UI places points by `spark_t` and leaves gaps. They are built in one pass over the machine's samples. `mem_spark` is `[]` when `host.mem_total` is unknown, and `disk_spark` is `[]` when any sample in the window lacks a disk total.

### 5.3 Unauthenticated

`GET /healthz` → `ok`. `GET /install.sh` → the installer with `AGENTSMITH_BASE_URL` preset to `<public_url>/dl`. `GET /dl/{name}` → a file from `<data-dir>/dist/` whose name matches `agentsmith-(darwin|linux)-(amd64|arm64)`, `checksums.txt` or `install.sh` (the raw installer, so `checksums.txt` and the files it lists can be verified from one place). Files must be regular files inside `dist/`; symlinks are refused. Everything else that is not `/api/` serves the embedded UI (the login page needs no session; it holds no data).

## 6. Metric definitions

- **Machine online:** a heartbeat received in the last 30 s. **Busy:** online and at least one runner busy. **Offline:** otherwise. Revoked machines are hidden from counts.
- **Draining (§3.4):**
  - **Counts** use the present intent. A machine with a drain, in any state, and its runners are counted as `draining` and nowhere else. A pool's machine count and its one-machine hint leave those machines out. A pool whose machines are all draining stays listed, with 0.
  - **Drain interval:** half-open, from the request to the end (undrain, reboot return, local undrain or revoke). It is open while the drain lasts.
  - **Clipping:** a sample stands for the span from the previous sample to itself (capped at 30 s; 10 s for the first). The part of that span inside one of the machine's drain intervals is dropped, by time, before weighting. Samples carry their own time, so late ones clip the same way.
  - **Applies to:** utilization (fleet, pool and machine), `runners_online_avg`, available runner-minutes, the peak hour and the Overview runner series.
  - **Coverage:** the denominator is, per machine, the window minus the union of that machine's drain intervals, whether or not it sent samples then. The numerator is clipped the same way. Two machines over 60 s, one of them drained for 30 s, give 90 machine-seconds.
  - **Nothing eligible:** when no eligible time is left, the value is null and the UI shows "No data", never 0.
  - **Kept whole:** job minutes, and the CPU, memory and disk charts and series.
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

1. **Overview:** cards (machines online/busy, runners busy/online, jobs in window with success %, utilization %, queue p50/p95, job minutes that ran outside the fleet on hosted/other runners); busy vs online runners over time; running now; last 20 jobs; GitHub poll status. With a drain anywhere (§3.4): the machines card adds "1 draining", and a Draining row lists each such machine with its one-line state, marked "last known" when stale.
2. **Machines:** table (name, OS/arch, status with "last seen" for offline machines, busy of online runners, CPU, RAM and disk each as a 24 h sparkline on a shared 0–100% scale plus the current %, 24 h utilization). Hovering or focusing a sparkline shows the hour and its value; an hour-less series draws only the baseline. Offline rows show last-known values muted and no current runner counts. **Machine detail:** H1 with status; tiles for CPU, memory, disk and busy runners ("Now", or one timestamped "Last reported" snapshot when offline); CPU, memory, load and average-busy-runner charts with their latest value (1 h / 24 h / 7 d; one empty row when the window has no samples); runners (name, status, managed or read-only, labels; scope, GitHub status, version and directory id behind an info button); recent jobs. A Manage menu holds Rename, Host details and Disconnect (revoke, confirmed in a dialog with Cancel). **Drain (§3.4, not built yet):**
   - **Table:** the status cell adds a drain chip with the one-line state from §3.4, a shape and a word, never colour alone.
   - **Manage menu:** Drain, or Undrain while a drain exists.
   - **Drain dialog:** two choices, "Until the next reboot" and "Until I undrain", neither preselected. Above the button, one line: "Waits for running jobs to finish; never stops a running job". Drain stays disabled until a choice is picked. Cancel.
   - **Machine detail:** the drain line sits under the H1, with "Requested 14:02 · dashboard". A Drain panel lists every runner, one line each: name, managed or read-only, and its state ("job running" with the job link when known, "stopping", "did not stop", "stop not confirmed", "stopped 14:02", "still listening" or "wrapper still running"). Runners that are not ours sit under the heading "Waiting for idle: stop these yourself". A stop that may have caught a job reads "Possible interruption 14:02: check 1 job". A runner that keeps taking jobs shows "3 jobs started since the request".
   - **While `draining`:** the same line, "Waits for running jobs to finish; never stops a running job", sits beside the state.
   - **Only `drained` says "safe to reboot".** `idle` reads "Idle now · stop 1 listening runner".
   - **Disconnect dialog:** enabled when drained. Otherwise it shows the state, for example "Last known: drained 14:02", and a checkbox "Disconnect without draining" enables it and sends `force`.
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
agentsmith server drain <machine> --until reboot|undrain [--wait] [--timeout 30m] [--data-dir DIR]
agentsmith server undrain <machine> [--data-dir DIR]
agentsmith join <server-url> [<join-token>|-] [--allow-http] [--name NAME]
agentsmith agent [run]
agentsmith agent undrain                                  # on the CI machine: back in service without the server
agentsmith runner list | add … | remove NAME | observe ROOT --name NAME [--repo o/r] [--id N]
agentsmith service install|uninstall|status server|agent [--user USER]
agentsmith status
agentsmith version
```

**Drain and undrain (§3.4, not built yet).**

- **`server drain` and `server undrain`** run on the dashboard machine and write the server's database, like `server watch`. The running server picks the change up at the machine's next heartbeat. The CLI rules of §3.4 apply: the data directory's owner, an existing database, how the machine is chosen, and names stripped of control characters.
- **Output:** `server drain` records the request and prints the state on one line, for example `draining: 2 jobs running`.
- **`--wait`** returns once the machine is drained, or at `--timeout` (default 30m; `0` checks once).
- **Repeats:** `server drain` on a machine already draining only changes `until`. `server undrain` always works: it is never rate-limited, and on a serving machine it does nothing and exits 0.
- **`agent undrain`** runs on the CI machine, as the agent's account (§3.4). It exits 0 when the machine now serves or already did, 1 when it is not enrolled or `agent.json` cannot be written, and 2 for a usage error.

| Exit | `server drain` |
|---|---|
| 0 | Recorded. With `--wait`: drained, safe to reboot. |
| 1 | Failed: unknown or ambiguous machine (the ids are listed), a data directory rule, or a database error. |
| 2 | Usage error. |
| 3 | `--wait` timed out while still draining. The runners still waited for are listed. |
| 4 | `--wait` timed out pending or stale: the machine is offline, its agent is too old, or it stopped reporting. |
| 5 | `--wait` timed out idle: nothing shows a job, but a runner still listens, a wrapper still runs, or the view is limited. Not safe to reboot. |
| 6 | `--wait` gave up: the drain was ended, replaced or overridden on the machine, or the machine was revoked. |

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

**Drain (§3.4, not built yet)** adds one additive migration:

- **`machines`:**
  - the intent: `drain_desired` (default `serve`), `drain_until`, `drain_rev` (default 0), `drain_requested_at`, `drain_requested_by`, `drain_until_changed_at`;
  - the reboot guard: `drain_boot`, `drain_silence_at`;
  - the agent's last report, NULL until one arrives: `drain_reported_rev`, `drain_reported_state`, `drain_reported_at`, `drain_reported_flags`, `drained_at`;
  - the ready streak (§3.4): `drain_ready_rev`, `drain_ready_scans` (default 0), `drain_ready_sent_at` (the agent's `sent_at` of the last scan counted) and `drain_ready_at` (when the server received it). The heartbeat transaction writes them, so the streak and its end are durable.
- **`runners`:** `drain`, `signalled_at`, `interrupted`.
- **`drains`** (id, machine_id, rev, requested_at, until, drained_at, ended_at, end_reason): at most one open row per machine, by a partial unique index, plus an index on machine and time.
- **`drain_stops`** (drain_id, root_hash, name, github_runner_id, signalled_at, uncertain, interrupted): a stop outlives its runner row.
- **`audit_log`** (id, at, actor, action, machine_id, detail_json): indexed on machine and time, no cascade.
- **Units:** times are Unix seconds like everywhere else. `rev` is its own integer, in milliseconds.
- **One transaction:** intent, history and audit rows change together, from the CLI and from HTTP alike.
- **Numbering, shared with #77 (PR #100):** each design adds exactly one migration on top of v1, and neither touches the other's columns. #77 takes v2 and drain takes v3. A number is a place in the list, so if the builds land the other way round, the second one renumbers before it merges. A database that ran an unmerged build is not reused; canary runs use a throwaway data directory.
- **Backup before migrating.** The database runs in WAL mode, so committed rows can still sit in `agentsmith.db-wal`. A plain copy of `agentsmith.db` is not a backup. Use one of:
  - a consistent SQLite backup while the server runs: `VACUUM INTO` a new file, or the online backup API (`sqlite3 agentsmith.db ".backup FILE"`);
  - or stop every writer (the server service and any running CLI), checkpoint with `PRAGMA wal_checkpoint(TRUNCATE)`, and copy `agentsmith.db` only once the `-wal` file is empty or gone.
- **Verify the backup:** it opens, `PRAGMA integrity_check` answers `ok`, and `schema_migrations` holds the old version. Keep it `0600` in a `0700` directory; it holds the GitHub tokens.
- **Migrating:** opening the database with a newer binary migrates it, the CLI included, and an older binary then refuses it. So the server and the CLI are upgraded together.
- **Rolling back:**
  - stop the server and every CLI;
  - move `agentsmith.db`, `agentsmith.db-wal` and `agentsmith.db-shm` aside, all three;
  - put the verified backup in place as `agentsmith.db`;
  - start the old server binary, and use only the old CLI. A newer CLI would migrate the file again.
- **What a rollback loses:** every write made after the backup. A machine that was draining keeps its stored drain, because the old server sends no instruction; `agentsmith agent undrain` on the machine returns it.

Tables: `machines`, `runners` (unique on machine + root_hash), `samples` (PK machine + t), `repos`, `runs`, `jobs` (indexes on repo/workflow/name, machine/started_at, created_at), `gh_runners`, `join_tokens`, `sessions`, `secrets`, `settings`, `schema_migrations`.

## 11. Testing

- Unit: store, analytics maths, redaction, `ps` and `.runner` parsing (fake fixtures), auth (session, origin check, rate limit, token hashing, enroll atomicity), poller against an `httptest` GitHub fake covering a re-run, a queued job with no runner, and a matrix that spans two pages.
- Integration: start the server on a random port, enroll, heartbeat with a fake runner, assert UI API responses.
- CI under 3 min: gofmt, vet, `go test -race`, four-target build, gitleaks.
- Drain: the list in §3.4, including the stop race, a death on each side of the stop signal, and an agent upgrade in the middle of a job. The one "safe to reboot" rule is tested through all four consumers: the machine page, Overview, `server drain --wait` and revoke, each reading the same ready streak. The migration test covers the WAL-safe backup and a restore with the old server and CLI.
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
