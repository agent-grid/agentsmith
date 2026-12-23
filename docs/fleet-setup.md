# Set up your runner fleet

How to lay out self-hosted runners so jobs start quickly, machines stay busy and the setup is easy to secure. Lessons from AgentSmith's own fleet.

Sections: [one fleet](#1-recommended-one-fleet), [labels](#2-labels), [lanes](#3-when-you-need-more-than-one-lane), [lessons](#4-lessons-learned). New to runners: [Self-hosted runners in 5 minutes](self-hosted-runners-in-5-minutes.md).

---

## 🧭&nbsp;1. Recommended: one fleet

Put every CI runner in one pool of identical runners.

**One pool, any job on any idle runner**

```mermaid
flowchart LR
  A[acme/web jobs] --> P[One pool]
  B[acme/api jobs] --> P
  P --> R1[build-1]
  P --> R2[build-2]
  P --> R3[build-3]
```

- **One pool.** For an organization: one runner group, shared by the repos that run CI. For one repository: one role label on every runner.
- **Identical runners.** Same toolchain image, caches and labels; only OS and arch differ.

Why:

- **Busy machines.** A pool absorbs one repo's burst while another is quiet. Split pools leave one queued and one idle.
- **One place to secure.** One image to patch, one list of who may run jobs.
- **Clear capacity numbers.** Demand is shown fleet-wide, so "add a machine" is a clear answer.

Organization runner groups:

- Filtering Overview, Machines and Capacity by group needs your own GitHub App (or a poll token) with the organization permission **Self-hosted runners: read**; the shared app can't read groups (SPEC §7.3).
- AgentSmith registers runners to one repository only (SPEC §12). For an org-wide group, register runners yourself and let AgentSmith observe them.

## 🔖&nbsp;2. Labels

Every runner AgentSmith creates gets `self-hosted`, its OS (`Linux` or `macOS`; AgentSmith can't create runners on Windows yet, [#227](https://github.com/agent-grid/agentsmith/issues/227)), its arch (`X64` or `ARM64`) and **exactly one role label**, `ci` by default.

A job runs on a runner that has **all** of its `runs-on` labels:

```yaml
runs-on: [self-hosted, Linux, X64, ci]
```

> [!WARNING]
> Always include the role. `runs-on: [self-hosted, Linux]` matches every Linux runner the repo can use, a release runner included. The role protects one way only: a job that asks for fewer labels still lands on your CI runners.

Check what every workflow asks for: **Run this repo on my fleet** (on Repos) lists the jobs that could land there.

Role rules:

- 2–32 characters: a lower-case letter, then lower-case letters, digits or `-`.
- Not a default label, `agentsmith` or `as-…`.
- Not a machine name, a watched repository's owner or name, or a label a reserved runner uses.
- No release-lane word: release, sign, deploy, publish, ship, prod, upload, promote, notarize. That alone doesn't keep a release job off CI runners: only its `runs-on` does.
- A machine accepts only the roles its owner allowed: `sudo agentsmith agent provision allow acme/web --labels ci,size-m`. `--labels` replaces the repo's list, so name every role you use.
- Windows is watch-only for now: AgentSmith shows the runners already on the machine and can't create its own yet ([#227](https://github.com/agent-grid/agentsmith/issues/227)).

## 🚦&nbsp;3. When you need more than one lane

A lane is a set of runners with its own labels. Each can queue while another sits idle: add one only for a real difference.

| Lane | Worth it when | How |
|---|---|---|
| **Size** (`size-s`, `size-m`) | Some jobs often need far more CPU or memory | **Role label** `size-m` in **Add machine** (Options) or **Run this repo on my fleet**; `runs-on: [self-hosted, Linux, X64, size-m]` |
| **macOS or Windows** | The job needs that OS | The same role on a machine of that OS: `runs-on: [self-hosted, macOS, ARM64, ci]`. On Windows, AgentSmith only watches the runners already there: it can't create one yet ([#227](https://github.com/agent-grid/agentsmith/issues/227)) |
| **GPU or other hardware** | Only some machines have it | Role label `gpu`; `runs-on: [self-hosted, Linux, X64, gpu]` |
| **Release** | Always | Not through Add machine: role labels refuse release words. Use fresh VMs or a dedicated machine (see Lessons) |

Not worth a lane: a repository, a team, a merely slow job (add machines instead), or "to be safe".

To add a lane: allow the role on each machine (command above, keeping the roles it already has), then put it in `runs-on`.

## 🩺&nbsp;4. Lessons learned

- **Shared hosts saturate CPU and disk I/O.** Three heavy JS jobs on one 8-core host each took about twice as long as alone. Cap jobs per host (start at 1 per 4 cores), or put the heaviest step behind a host-wide lock.
- **Race tests are slow on small runners.** On 2 cores, one Go package under `-race` took about 9.3 minutes; `go test` defaults to 10. Set `-timeout` (we use `25m`) inside a job timeout (`30m`), or use bigger runners.
- **Persistent runners keep leftovers.** Files, caches, processes and containers survive between jobs. Clean the work folder on a schedule. Ephemeral runners: [#316](https://github.com/agent-grid/agentsmith/issues/316).
- **Jobs share the runner's OS account.** A job can read and change anything that account can, sibling runners and (on macOS and Linux) the agent's files included (SPEC §4). When managed runners come to Windows ([#227](https://github.com/agent-grid/agentsmith/issues/227)), their jobs will run in a separate, restricted account. Give it no sudo and no credentials. Put work that must not mix on separate machines: two OS accounts per machine aren't supported yet ([#198](https://github.com/agent-grid/agentsmith/issues/198)).
- **Keep releases off the runners that pull requests use.** A release job holds signing and publishing secrets, and an earlier pull-request job on the same host can leave something behind that reads them. Use a fresh VM per release job, or a separate machine that takes no pull request or branch job, in its own runner group with no CI role. For the second, limit the group's workflow access to the release workflow on `main` ([how AgentSmith does it](public-repos.md#34-release-and-pages-jobs-on-their-own-runners)).
- **Public repositories bring untrusted code.** All three controls are required: a fork guard in every job, approval required for all outside contributors, and never approving a fork's run on self-hosted runners. Details: [Using self-hosted runners on a public repo](public-repos.md) and [CONTRIBUTING](../CONTRIBUTING.md).
- **Size the pool from bursts, not the daily average.** Our fleet averaged under 40% load over a week with p95 queue times near 25 minutes. On **Capacity**, size for the busy end of the jobs-running-at-once chart (the MCP `capacity` tool gives its p99) and add runners until **queue p95** is where you want it.
- **Cloud VMs can start on startup credits.** AWS, Google Cloud and Azure credits can pay for rented runners for a year or two: [Cloud credits](cloud-credits.md) has the programs, the cheapest regions and what the credits buy.
- **Watch memory and disk.** AgentSmith samples each machine every 10 s and flags `disk_full`, `memory_pressure` and `jobs_slow`. It does not measure memory per job: sample it in a job step. Prune caches, images and old work folders.
