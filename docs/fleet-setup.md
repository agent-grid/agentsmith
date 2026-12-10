# Set up your runner fleet

How to lay out self-hosted runners so jobs start quickly, machines stay busy and the setup stays easy to secure. These are the lessons from running Agent Smith's own fleet.

Placeholders: machines `build-1` to `build-3`, repositories `acme/web` and `acme/api`.

1. [Recommended: one fleet](#1-recommended-one-fleet)
2. [Labels](#2-labels)
3. [When you need more than one lane](#3-when-you-need-more-than-one-lane)
4. [Lessons learned](#4-lessons-learned)

New to runners? Read [Self-hosted runners in 5 minutes](self-hosted-runners-in-5-minutes.md) first.

---

## 1. Recommended: one fleet

Put every CI runner in one pool and keep the runners identical.

- **One pool.**
  - For an organization: one runner group in GitHub's organization settings, shared by the repos that run CI.
  - For one repository: one role label on every runner.
- **Identical runners.** Same toolchain image, same caches, same labels. Within a pool, only the OS and arch labels differ.
- **Any job fits any idle runner.**

Why:

- **Simplest scheduling.** GitHub gives a job to any idle runner whose labels match. With one pool, nothing has to choose.
- **Best use of the machines.** A pool absorbs a burst from one repo while another repo is quiet. Split pools leave one side queued while the other sits idle.
- **One place to secure.** One set of admission rules, one image to patch, one list of who may run jobs.
- **Capacity data stays meaningful.** The Capacity page groups machines by OS and shows demand (jobs per hour, jobs running at once) fleet-wide. With one pool, those numbers describe it, so "add a machine" is a clear answer.

Agent Smith can filter Overview, Machines and Capacity by organization runner group. Reading groups needs your own GitHub App (or a poll token) with the organization permission **Self-hosted runners: read**; the shared app can't read them (SPEC §7.3). Runners Agent Smith creates are registered to one repository. Org-level registration is not built yet (SPEC §12), so for an org-wide group, register those runners yourself and let Agent Smith observe them.

## 2. Labels

Every runner Agent Smith creates gets:

- `self-hosted`,
- its OS: `Linux`, `macOS` or `Windows`,
- its arch: `X64` or `ARM64`,
- **exactly one role label**: `ci` unless you choose another.

A job runs on a runner that has **all** of the job's `runs-on` labels:

```yaml
runs-on: [self-hosted, Linux, X64, ci]
```

**Always include the role.**

- Without it, `runs-on: [self-hosted, Linux]` matches every Linux runner the repo can use, a release runner included.
- With it, the job can only land on runners that carry that role.
- The role protects in one direction only: a job that asks for fewer labels still lands on your CI runners. Check what every workflow asks for. Before you create runners, **Run this repo on my fleet** (on Repos) lists the jobs that could land on them.

Role rules (checked by the dashboard, the server and the agent):

- 2–32 characters: a lower-case letter, then lower-case letters, digits or `-`.
- Not a default label (`self-hosted`, an OS or an arch).
- Not `agentsmith` and not `as-…`: Agent Smith sets those itself.
- Not a machine name, a watched repository's owner or name, or a label a reserved runner uses (the server checks these).
- No release-lane word: release, sign, deploy, publish, ship, prod, upload, promote, notarize. This keeps release lanes from carrying a CI role. It doesn't keep a release job off CI runners: only the job's own `runs-on` does.
- For runners ordered from the dashboard, each machine accepts only the roles its owner allowed: `sudo agentsmith agent provision allow acme/web --labels ci,size-m`. `--labels` replaces the repo's list, so name every role you use.
- Windows is watch-only for now: Agent Smith shows the runners already on the machine and can't create its own yet ([#227](https://github.com/agent-grid/agentsmith/issues/227)).

## 3. When you need more than one lane

A lane is a set of runners with its own labels. Each lane is a pool that can queue while another sits idle, so add one only for a real difference.

| Lane | Worth it when | How |
|---|---|---|
| **Size** (`size-s`, `size-m`) | Some jobs need far more CPU or memory than the rest, and you run them often | **Role label** `size-m` in **Add machine** (Options) or **Run this repo on my fleet**; `runs-on: [self-hosted, Linux, X64, size-m]` |
| **macOS or Windows** | The job needs that OS (Xcode, Windows paths) | The same role on a machine of that OS; the OS label does the rest: `runs-on: [self-hosted, macOS, ARM64, ci]`. Windows is in preview ([#324](https://github.com/agent-grid/agentsmith/issues/324)), and Add machine can't create a runner there yet |
| **GPU or other hardware** | Only some machines have the hardware | Role label `gpu`; `runs-on: [self-hosted, Linux, X64, gpu]` |
| **Release** | Always keep releases separate | Not through Add machine: role labels refuse release words. Run releases on fresh VMs, such as GitHub-hosted runners (see Lessons) |

Not worth a lane:

- One lane per repository: use the shared pool.
- One lane per team: use the shared pool.
- A lane for a job that is merely slow: add machines to the pool instead.
- A second small lane "to be safe". Every lane you add can queue on its own.

To add a lane, allow the role on each machine it uses, keeping the roles it already has (`… provision allow acme/web --labels ci,size-m`). Then put the lane's role in the job's `runs-on` line.

## 4. Lessons learned

Each one: what happened, then what to do.

- **Shared hosts saturate CPU and disk I/O.** In our fleet, three heavy JS jobs (type checks, bundlers, Storybook) on one 8-core host each took about twice as long as alone. Cap jobs per host (start at 1 per 4 cores for heavy jobs), or wrap the heaviest step in a host-wide lock so jobs take turns.
- **Race tests are slow on small runners.** On 2-core runners, one Go package under `-race` took about 9.3 minutes, close to `go test`'s 10-minute default. Set an explicit `-timeout` (we use `25m`) inside a job timeout (`30m`), or use bigger runners for race tests.
- **Persistent runners keep leftovers.** Files, caches, background processes and containers survive from one job to the next. Clean the work folder on a schedule and don't trust state between jobs. One-job (ephemeral) runners fix this; Agent Smith's are tracked in [#316](https://github.com/agent-grid/agentsmith/issues/316).
- **Jobs share the runner's OS account.** A job can read and change anything that account can, including sibling runners and, on macOS and Linux, the agent's files (SPEC §4). On Windows, jobs run in a separate, restricted account. Give that account no sudo and no credentials. Put work that must not mix on separate machines: runners of two OS accounts on one machine aren't supported yet ([#198](https://github.com/agent-grid/agentsmith/issues/198)).
- **Run releases on fresh VMs, not shared persistent runners.** A release job holds signing and publishing secrets. On a host shared with pull-request jobs, an earlier job can leave something behind that reads them. Use a fresh VM per release job (GitHub-hosted, or a VM created for that job and deleted after), in its own runner group with no CI role.
- **Public repositories bring untrusted code.**
  - Run CI only for pull requests from branches of the repository itself (a fork guard in every job).
  - Require approval for workflow runs from all outside contributors.
  - Never approve a fork's run on self-hosted runners.
  - See [Using self-hosted runners on a public repo](public-repos.md) for the settings, workflow rules and maintainer habit, and [CONTRIBUTING](../CONTRIBUTING.md).
- **Size the pool from data, not from the daily average.**
  - Our fleet averaged under 40% load over a week and still saw p95 queue times near 25 minutes: bursts are what queue.
  - On the **Capacity** page, size for the busy end of the jobs-running-at-once chart (the MCP `capacity` tool also gives its p99), not its average, and watch **queue p95**. Demand is fleet-wide, so this sizes a single-pool fleet best.
  - Add runners until p95 queue time is where you want it.
- **Watch memory and disk.**
  - Agent Smith samples each machine every 10 s and flags `disk_full`, `memory_pressure` and `jobs_slow` on Overview and Machines.
  - It does not measure memory per job. To see a job's peak, sample memory in a job step.
  - Prune caches, images and old work folders before the disk fills.
