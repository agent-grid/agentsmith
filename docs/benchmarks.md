# Benchmarks

How fast is CI on self-hosted runners compared with GitHub-hosted ones? This page records what we have measured so far and how we measured it. It shows every number as observed, including the ones that aren't flattering.

## What we've measured so far

These numbers come from our own CI, not from a controlled benchmark. Agent Smith records every job's queue time and run time. We picked the jobs that ran both on GitHub-hosted runners and on our own self-hosted runners.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/benchmarks/release-snapshot-warm-vs-cold.dark.svg">
  <img src="images/benchmarks/release-snapshot-warm-vs-cold.light.svg" alt="Bar chart, warm cache vs cold start: the release-snapshot job takes a median of 3m 02s on a GitHub-hosted 2 vCPU runner with a cold start (n=40) and 27s on a self-hosted runner with a warm cache (n=79).">
</picture>

| Job | Runner | Runs (n) | Median | p90 | When |
|---|---|---|---|---|---|
| `release-snapshot` (cross-compile release binaries) | GitHub-hosted `ubuntu-latest`, 2 vCPU / 8 GB, cold start | 40 | 3m 02s | 3m 29s | 2026-11-22 |
| `release-snapshot` | Self-hosted Linux, warm cache | 79 | 27s | 1m 11s | 2026-12-04 to 12-09 |
| `test` (`go test -race ./...`) | GitHub-hosted `ubuntu-latest`, 2 vCPU / 8 GB | 217 | 3m 19s | 4m 41s | 2026-11-20 to 11-22 |
| `test` | Self-hosted 8 vCPU VM | 101 | 3m 45s | 5m 41s | 2026-11-22 to 11-30 |
| `test` | Self-hosted Apple M4 | 23 | 3m 33s | 4m 09s | 2026-12-04 to 12-09 |
| `test` | Self-hosted Linux, shared with other CI | 106 | 5m 45s | 8m 32s | 2026-12-04 to 12-09 |

Run time excludes queue time. Only successful runs are counted, and re-run copies of finished jobs are left out.

**What this shows:**

- **A warm cache is the big win.** A self-hosted runner keeps its Go build and module caches between jobs, while a fresh hosted VM starts with empty caches. For the release build that meant about 27 seconds instead of about 3 minutes.
- **The test suite runs at roughly the same speed.** The closest runs in time, on GitHub-hosted 2 vCPU and on a self-hosted 8 vCPU VM, are within about 15% of each other. Our self-hosted Linux runners are slower here because they share their hosts with another team's CI.

**Caveats:**

- **Normal CI, not a controlled benchmark.** These are ordinary runs on different dates. The hosted runs come from before we moved our CI to self-hosted runners.
- **Different commits.** The test suite grew between the hosted runs (November) and the later self-hosted runs (December). The release job also changed when it moved into our shared CI workflow.
- **Warm cache, not hardware.** The release-build gap comes from caches that persist on self-hosted runners. It does not mean the hardware is faster.
- **Shared hosts.** Our self-hosted Linux runners run alongside another team's CI, so their run times include contention for CPU.
- **Queue time differs too.** Hosted runners started within seconds. Our shared self-hosted capacity sometimes queued jobs for minutes.

## What CI would cost on GitHub-hosted runners

Agent Smith records every job our runners take. Over 20.1 days (2026-11-19 to 2026-12-09) our own fleet ran 10,070 CI jobs. Skipped jobs and re-run copies are left out, and each job's minutes are rounded up the way GitHub bills them.

| Runner OS | Jobs | Minutes (20.1 days) | GitHub-hosted list price per minute | Same minutes on GitHub-hosted | Per 30 days |
|---|---|---|---|---|---|
| Linux | 6,088 | 39,574 | $0.006 (Linux 2-core x64) | $237 | $355 |
| Windows | 73 | 297 | $0.010 (Windows 2-core) | $3 | $4 |
| macOS | 3,909 | 43,643 | $0.062 (macOS 3- or 4-core) | $2,706 | $4,042 |
| **Total** | **10,070** | **83,514** | | **$2,946** | **$4,402** |
| Every minute at the Linux rate | | 83,514 | $0.006 | $501 | **$749** |

Prices are GitHub's published per-minute list prices for standard hosted runners, from [GitHub's Actions runner pricing](https://docs.github.com/en/billing/reference/actions-runner-pricing), checked on 2026-12-09.

### What the fleet costs

Our fleet is 3 cloud Linux VMs (8 vCPU / 32 GB each), 1 cloud Windows VM (4 vCPU / 16 GB) and 1 Mac mini (M4, 10 cores, 16 GB). Each machine class compares with its own hosted-equivalent value like this:

| Machine class | Our monthly cost | Same minutes on GitHub-hosted, per month |
|---|---|---|
| 3 cloud Linux VMs + 1 cloud Windows VM (rented) | $640 (list price; we currently pay it with startup credits) | $359 |
| 1 Mac mini (owned) | about $25 ($599 list price spread over 24 months) | $391 at Linux rates, $4,042 at macOS rates |
| **Whole fleet** | **about $665** | **$749 at Linux rates, $4,402 at the rates for each OS** |

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/benchmarks/fleet-cost-vs-hosted.dark.svg">
  <img src="images/benchmarks/fleet-cost-vs-hosted.light.svg" alt="Bar chart per machine class, per month: the rented cloud Linux and Windows VMs cost $640 for minutes worth $359 on GitHub-hosted runners; the owned Mac mini costs about $25 for minutes worth $391 at Linux rates or $4,042 at macOS rates.">
</picture>

> 💡 **Tip:** startup cloud credit programs (Azure, AWS, Google Cloud) can cover cloud VMs at first; our cloud VMs run on credits today. Owned hardware is still the better long-term deal.

**What this shows:**

- **Renting cloud VMs didn't save money.** The cloud Linux and Windows VMs cost $640 a month at list price. At GitHub-hosted list prices, the minutes they ran would cost about $359.
- **Owning hardware did.** The one Mac mini costs about $25 a month spread over two years. It ran minutes worth about $4,042 a month at GitHub's macOS rate, and about $391 even at the Linux rate.

**Caveats:**

- **Two bounds, not one number.** Most minutes on our macOS runners were general CI jobs that could have run on Linux. So the conservative figure prices every minute at the Linux 2-core rate. The by-OS total is an upper bound.
- **List prices.** The figures ignore the free minutes included with GitHub plans and any discount a large customer might get.
- **Two-core equivalents.** Each minute is priced as a standard hosted runner minute. Our machines have more cores than a 2-core hosted runner, so some jobs would run longer, and cost more, on one.
- **Scaled from 20 days.** The per-30-days column scales the observed 20.1 days.
- **What the fleet cost includes.** The cloud VM cost is the list price; we currently pay it with credits. The Mac mini cost is its list price spread over 24 months. Neither includes power, network or the time spent running the machines.

## Controlled benchmark: planned

We plan a controlled benchmark: the same pinned commits of well-known open-source projects, run back to back on each runner type, cold and warm, with repeated runs and published method. We'll add the results here.
