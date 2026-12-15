# Benchmarks

How fast is CI across runners, and what would it cost?

## Controlled benchmark

We ran three workloads with Go 1.27.4 on December 10, 2026. The AgentSmith source and release configuration match commit `f6ee003`. The benchmark commits change workflow and measurement files. Hugo uses its pinned `v0.172.0` source.

Cold runs start with empty Go module and build caches. Warm GitHub-hosted runs restore both from the cold seed through Actions Cache. Warm self-hosted runs keep both on disk. We aimed for five successful runs per cell. The bars show the median and the whiskers show nearest-rank p90. On narrow screens, scroll the charts horizontally to see every label. With five or fewer samples, p90 is the slowest observation.

### Release snapshot

Every measured job ran GoReleaser's snapshot build and verified its output. Job time runs from runner start to completion, excluding queue time. On shared Azure Linux a warm build took **25 seconds** at the median. A cold build took **1 minute 48 seconds**.

<picture data-scroll>
  <source media="(prefers-color-scheme: dark)" srcset="images/benchmarks/controlled-release.dark.svg">
  <img src="images/benchmarks/controlled-release.light.svg" alt="Release snapshot job time by runner and cache state. Warm medians were 25 seconds on shared Azure Linux and 27 seconds on GitHub-hosted Linux.">
</picture>

| Runner | Cache | Median | p90 | n | UTC dates | Cost/run |
|---|---|---:|---:|---:|---|---:|
| GitHub-hosted, Ubuntu x64 · 4 vCPU · 16 GB | cold | 2m 06s | 2m 52s | 5 | 2026-12-10 | $0.036 list |
| GitHub-hosted, Ubuntu x64 · 4 vCPU · 16 GB | warm | 27s | 37s | 5 | 2026-12-10 | $0.012 list |
| Self-hosted Azure, Linux x64 · 8 vCPU host · 32 GB | cold | 1m 48s | 3m 38s | 5 | 2026-12-10 | $0.007 est. |
| Self-hosted Azure, Linux x64 · 8 vCPU host · 32 GB | warm | 25s | 31s | 3 | 2026-12-10 | $0.002 est. |
| Self-hosted Mac mini, macOS arm64 · 10 cores · 16 GB | cold | 45s | 56s | 5 | 2026-12-10 | $0 extra |
| Self-hosted Mac mini, macOS arm64 · 10 cores · 16 GB | warm | 53s | 1m 04s | 5 | 2026-12-10 | $0 extra |

**Caveat.** The warm Azure cell uses three pre-seeded jobs. Two assignments to runners without the seed stopped before building. The Azure hosts were shared. On the macOS arm64 Mac mini, three of five warm jobs spent 33–34s seeding the local cache inside the job. The GoReleaser workload itself fell from 32.3s cold to 5.6s warm at the median. The two jobs that started with a pre-seeded cache finished in 16s and 32s.

The earlier chart compared different source dates, hardware and cache states. In a separate audit of 33 recent successful self-hosted release-snapshot jobs in this repository, **14 of 33 (42%) skipped GoReleaser** and 19 did a full build. That sample cannot establish the no-op share of the earlier chart's 79 jobs.

### Go race tests

Timed region includes cache restore where applicable and runs `CGO_ENABLED=1 go test -race -count=1 -timeout 25m ./...`. Checkout, tool setup and persistent cache seeding are outside this timer.

<picture data-scroll>
  <source media="(prefers-color-scheme: dark)" srcset="images/benchmarks/controlled-test.dark.svg">
  <img src="images/benchmarks/controlled-test.light.svg" alt="Go race tests by runner and cache state, with median, p90 and sample count.">
</picture>

| Runner | Cache | Median | p90 | n | UTC dates | Cost/run |
|---|---|---:|---:|---:|---|---:|
| GitHub-hosted, Ubuntu x64 · 4 vCPU · 16 GB | cold | 5m 14s | 6m 20s | 5 | 2026-12-10 | $0.072 list |
| GitHub-hosted, Ubuntu x64 · 4 vCPU · 16 GB | warm | 4m 20s | 5m 18s | 5 | 2026-12-10 | $0.060 list |
| Self-hosted Azure, Linux x64 · 8 vCPU host · 32 GB | cold | 5m 42s | 7m 04s | 5 | 2026-12-10 | $0.022 est. |
| Self-hosted Azure, Linux x64 · 8 vCPU host · 32 GB | warm | 4m 45s | 5m 00s | 5 | 2026-12-10 | $0.039 est. |
| Self-hosted Mac mini, macOS arm64 · 10 cores · 16 GB | cold | 2m 36s | 2m 37s | 5 | 2026-12-10 | $0 extra |
| Self-hosted Mac mini, macOS arm64 · 10 cores · 16 GB | warm | 2m 18s | 2m 24s | 5 | 2026-12-10 | $0 extra |

**Caveat.** One GitHub-hosted warm test and three Mac cold tests initially failed in the UI test suite. Their successful retries supply the missing samples. The Azure VMs were shared. Four Azure warm jobs ran a cache-seeding race-test pass before the timer started. Across all five samples per cell, the full-job median was 10m 41s warm versus 6m 01s cold, giving estimated costs of $0.039 and $0.022. The 4m 45s warm workload median excludes seeding.

### Hugo build

Timed region includes cache restore where applicable and runs `CGO_ENABLED=0 go build -trimpath`. The Hugo checkout and tool setup are outside the timer. The warm build still writes a binary from cached build output. Azure’s 0.3s warm median measures that cached build command. The full job took 1m 08s at the median.

<picture data-scroll>
  <source media="(prefers-color-scheme: dark)" srcset="images/benchmarks/controlled-hugo.dark.svg">
  <img src="images/benchmarks/controlled-hugo.light.svg" alt="Hugo build by runner and cache state. The Azure warm median was 0.3 seconds for the cached build command and 1 minute 8 seconds for the full job.">
</picture>

| Runner | Cache | Median | p90 | n | UTC dates | Cost/run |
|---|---|---:|---:|---:|---|---:|
| GitHub-hosted, Ubuntu x64 · 4 vCPU · 16 GB | cold | 1m 22s | 1m 26s | 5 | 2026-12-10 | $0.024 list |
| GitHub-hosted, Ubuntu x64 · 4 vCPU · 16 GB | warm | 10s | 13s | 5 | 2026-12-10 | $0.012 list |
| Self-hosted Azure, Linux x64 · 8 vCPU host · 32 GB | cold | 1m 00s | 2m 03s | 5 | 2026-12-10 | $0.005 est. |
| Self-hosted Azure, Linux x64 · 8 vCPU host · 32 GB | warm | 0.3s | 3s | 5 | 2026-12-10 | $0.004 est. |
| Self-hosted Mac mini, macOS arm64 · 10 cores · 16 GB | cold | 29s | 34s | 5 | 2026-12-10 | $0 extra |
| Self-hosted Mac mini, macOS arm64 · 10 cores · 16 GB | warm | 1s | 1s | 5 | 2026-12-10 | $0 extra |

**Caveat.** The warm hosted timer includes restoring its cache over the network. Self-hosted runners read theirs from local disk.

### How we priced the runs

The cost column is the median cost per successful job, using full job time even where the chart times a shorter region. Public-repo GitHub standard runner jobs cost us $0. For comparison we show GitHub's paid 4-core Linux rate of $0.012 per whole billed minute, rounded up per job and before included minutes. [GitHub Actions runner pricing](https://docs.github.com/en/billing/reference/actions-runner-pricing), checked December 10, 2026.

The Azure illustration allocates $160 per month to one VM by splitting the fleet's $640 list price evenly across its four rented VMs. It divides by 43,800 minutes at full utilization and charges a job for the whole VM during its slot. Credits cover current Azure charges. The already-owned Mac mini adds $0 in hardware spend per job. These estimates omit electricity and maintenance.

The Azure VM's 8 vCPU and 32 GB are shared host capacity. With two to four active slots that would be roughly 2–4 vCPU and 8–16 GB per slot under equal contention. Each benchmark workflow used one self-hosted job at a time. Other CI could still use the same host. A probe on a per-minute hosted runner service at 2 vCPU never acquired a runner. The 4-vCPU run was not made.

Reproduce the 18 rows from the [88 sanitized samples](https://github.com/agent-grid/agentsmith/blob/main/docs/benchmark-samples.json) with `python3 -I scripts/bench-summary.py --samples docs/benchmark-samples.json`. This cohort selects the three pre-seeded Azure warm release jobs.

The [manual benchmark workflows](https://github.com/agent-grid/agentsmith/tree/main/.github/workflows) upload one JSON result per successful job. Use the Actions job start and completion timestamps for full job time. For hosted runs, the first selected cold replicate saves its cache. A warm job requires its own workload’s seed.

## 🔖&nbsp;What CI would cost on GitHub-hosted runners

We counted the minutes our fleet ran and priced them at GitHub's per-minute list prices. Skipped jobs and re-run copies are left out. Each job's minutes are rounded up, the way GitHub bills them.

**How much CI we run.** Billed minutes per day on our runners (raw runner-minutes in brackets):

| Day | Minutes |
|---|---|
| 2026-12-02 | 6,140 (5,670) |
| 2026-12-03 | 5,609 (5,292) |
| 2026-12-04 | 5,388 (5,064) |
| 2026-12-05 (Saturday) | 3,120 (2,919) |
| 2026-12-06 (Sunday) | 2,260 (2,112) |
| 2026-12-07 | 6,096 (5,716) |
| 2026-12-08 | 12,317 (11,495) |

| Period | Billed minutes per day |
|---|---|
| Last 7 full days | 5,847 |
| All 20.1 days of job records (2026-11-19 to 2026-12-09) | 4,159 |
| Most recent full day | 12,317 |

**Prices.** From [GitHub's Actions runner pricing](https://docs.github.com/en/billing/reference/actions-runner-pricing), checked on 2026-12-09:

| Runner | Per minute | Used as |
|---|---|---|
| Linux, 4-core | $0.012 | main comparison |
| Windows, 4-core | $0.022 | main comparison |
| macOS, standard | $0.062 | macOS rate |
| Linux, 2-core | $0.006 | lower bound |
| Windows, 2-core | $0.010 | lower bound |

Why 4-core: our CI needed 4-vCPU runners on the hosted provider we used before, and our own runners land in the same range. Each 8-vCPU Linux VM runs 2 to 4 runners at once.

Each cell is rounded to the dollar on its own, so a total can differ from the sum of its parts by $1.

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

The fleet: 3 cloud Linux VMs (8 vCPU / 32 GB each), 1 cloud Windows VM (4 vCPU / 16 GB) and 1 Mac mini (M4, 10 cores, 16 GB).

- **Cloud VMs: $640 a month** at list price. Startup credits pay for them today, so we spend $0 for now.
- **Mac mini: $0 extra.** We already owned it.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/benchmarks/fleet-cost-vs-hosted.dark.svg">
  <img src="images/benchmarks/fleet-cost-vs-hosted.light.svg" alt="Bar chart per machine class, per month, over the last 7 days at GitHub 4-core prices: the rented cloud Linux and Windows VMs cost $640 for minutes worth $1,325; the Mac mini we already owned adds no cost and ran minutes worth $793 at Linux 4-core rates or $4,097 at macOS rates.">
</picture>

> [!TIP]
> Startup cloud credit programs (Azure, AWS, Google Cloud) can cover cloud VMs at first. Owned hardware is still the better long-term deal: old laptops and desktops make good runners.

**What this shows**

- **We pay $0 a month for CI today.** Over the last 7 days the fleet ran minutes worth $2,105 a month at the conservative Linux 4-core rate, and $5,422 with each OS at its own rate.
- **Owned hardware is by far the best value.** The Mac mini ran minutes worth $793 to $4,097 a month at hosted prices.

**Caveats**

- **List prices.** No free plan minutes, no volume discount.
- **Credits run out.** When they end, the cloud VMs cost their $640 list price.
- **Two ways to price macOS minutes.** Most minutes on our Mac ran general CI jobs that could have run on Linux. The Linux-rate column prices every minute at the Linux rate; the each-OS column is an upper bound.
- **Left out.** Power, network and the time spent running the machines.
- **Two repositories.** Only the two our dashboard watches are counted.
- **Scaled to a month.** The 20-day and 7-day figures are daily averages times 30. CI load varies a lot from day to day.
