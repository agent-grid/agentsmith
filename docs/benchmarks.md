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
- **The test suite was not faster on self-hosted runners.** The closest runs in time, on GitHub-hosted 2 vCPU and on a self-hosted 8 vCPU VM, are close, with the VM about 13% slower at the median and 21% at p90. Our self-hosted Linux runners were slower still, likely because they share their hosts with another team's CI.

**Caveats:**

- **Normal CI, not a controlled benchmark.** These are ordinary runs on different dates. The hosted runs come from before we moved our CI to self-hosted runners.
- **Different commits.** The test suite grew between the hosted runs (November) and the later self-hosted runs (December). The release job also changed when it moved into our shared CI workflow.
- **Warm cache, not hardware.** The release-build gap comes from caches that persist on self-hosted runners. It does not mean the hardware is faster.
- **Shared hosts.** Our self-hosted Linux runners run alongside another team's CI, so their run times include contention for CPU.
- **Queue time differs too.** Hosted runners started within seconds. Our shared self-hosted capacity sometimes queued jobs for minutes.

## What CI would cost on GitHub-hosted runners

Agent Smith records every job our runners take. We counted the minutes our own fleet ran and priced them at GitHub's published per-minute list prices. Skipped jobs and re-run copies are left out, and each job's minutes are rounded up the way GitHub bills them.

**How much CI we run.** The table shows billed minutes per day on our runners (raw runner-minutes in brackets):

| Day | Minutes |
|---|---|
| 2026-12-02 | 6,140 (5,670) |
| 2026-12-03 | 5,609 (5,292) |
| 2026-12-04 | 5,388 (5,064) |
| 2026-12-05 (Saturday) | 3,120 (2,919) |
| 2026-12-06 (Sunday) | 2,260 (2,112) |
| 2026-12-07 | 6,096 (5,716) |
| 2026-12-08 | 12,317 (11,495) |

That is an average of 5,847 a day over the last 7 full days, and 4,159 a day over the 20.1 days of job records we have (2026-11-19 to 2026-12-09). The most recent full day ran 12,317.

**Prices.** Our CI needed 4-vCPU runners on the hosted provider we used before. Our own runners land in the same range: each 8-vCPU Linux VM runs 2 to 4 runners at once, so a busy runner gets roughly 2 to 4 vCPU. So the main comparison uses GitHub's 4-core prices for Linux ($0.012 per minute) and Windows ($0.022). macOS uses its standard rate ($0.062). The 2-core prices (Linux $0.006, Windows $0.010) give a lower bound. All prices are from [GitHub's Actions runner pricing](https://docs.github.com/en/billing/reference/actions-runner-pricing), checked on 2026-12-09. Each cell is rounded to the dollar on its own, so a total can differ from the sum of its parts by $1.

| Per month | Cloud Linux + Windows VMs | Mac mini | Whole fleet, each OS at its rate | Whole fleet, every minute at the Linux rate |
|---|---|---|---|---|
| 4-core prices, 20-day average | $719 | $4,042 (macOS rate) or $782 (Linux 4-core rate) | $4,762 | $1,497 |
| 4-core prices, last 7 days | $1,325 | $4,097 or $793 | $5,422 | $2,105 |
| 4-core prices, at the busiest day's rate (2026-12-08, 12,317 minutes) | $2,974 | $7,645 or $1,480 | $10,618 | $4,434 |
| 2-core prices (lower bound), 20-day average | $359 | $4,042 or $391 | $4,402 | $749 |
| 2-core prices (lower bound), last 7 days | $661 | $4,097 or $396 | $4,758 | $1,052 |
| **What our fleet costs at list price** | **$640** | **$0 extra (already owned)** | **$640** | **$640** |
| **What we actually pay today** (owned hardware + startup credits) | **$0** | **$0** | **$0** | **$0** |

Before we built our fleet, we paid **over $1,000 a month** for CI on a hosted provider at 4 vCPU.

### What the fleet costs

Our fleet is 3 cloud Linux VMs (8 vCPU / 32 GB each), 1 cloud Windows VM (4 vCPU / 16 GB) and 1 Mac mini (M4, 10 cores, 16 GB):

- **Cloud VMs: $640 a month** at list price. Startup credits pay for them today, so we spend $0 on them for now.
- **Mac mini: $0 extra.** We already owned it.

Have spare hardware? Old laptops and desktops make great runners.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/benchmarks/fleet-cost-vs-hosted.dark.svg">
  <img src="images/benchmarks/fleet-cost-vs-hosted.light.svg" alt="Bar chart per machine class, per month, over the last 7 days at GitHub 4-core prices: the rented cloud Linux and Windows VMs cost $640 for minutes worth $1,325; the Mac mini we already owned adds no cost and ran minutes worth $793 at Linux 4-core rates or $4,097 at macOS rates.">
</picture>

> 💡 **Tip:** startup cloud credit programs (Azure, AWS, Google Cloud) can cover cloud VMs at first; our cloud VMs run on credits today. Owned hardware is still the better long-term deal.

**What this shows:**

- **We pay $0 a month for CI today,** and the fleet lists at $640 a month without credits. Over the last 7 days it ran minutes worth $2,105 a month at the conservative Linux 4-core rate, and $5,422 with each OS at its own rate. Before, we paid over $1,000 a month on a hosted provider.
- **Owning hardware gives by far the best value.** The Mac mini we already owned added no cost and ran minutes worth $793 to $4,097 a month at hosted prices.

**Caveats:**

- **List prices.** The figures ignore the free minutes included with GitHub plans and any discount a large customer might get.
- **Credits run out.** Our cloud VMs are paid with startup credits today, which is why we pay $0. When the credits end, they cost their $640 list price.
- **Two ways to price macOS minutes.** Most minutes on our Mac ran general CI jobs that could have run on Linux. The Linux-rate column prices every minute at the Linux rate. The each-OS column is an upper bound.
- **What the costs leave out.** The Mac mini was already owned, so it counts as $0 extra. No figure includes power, network or the time spent running the machines.
- **Two repositories.** Only the two repositories our dashboard watches are counted.
- **Scaled to a month.** The 20-day and 7-day figures are daily averages times 30. CI load varies a lot from day to day (see the table above).

## Controlled benchmark: planned

We plan a controlled benchmark: the same pinned commits of well-known open-source projects, run back to back on each runner type, cold and warm, with repeated runs and published method. We'll add the results here.
