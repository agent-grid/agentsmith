# Cloud credits

AWS, Google Cloud and Azure give startups credits that can pay for self-hosted runners at first. What each offers, how much CI it buys, and the limits.

Program terms and prices were checked on December 14, 2026. Both change often: check the linked pages before you apply.

Sections: [programs](#startup-credit-programs), [what it buys](#how-much-ci-that-buys), [recommendation](#recommendation), [limits](#limits), [our setup](#our-setup).

---

## 🎁&nbsp;Startup credit programs

| Program | Most credit | Who qualifies | How long credits last |
|---|---|---|---|
| [AWS Activate Founders](https://aws.amazon.com/startups/credits) | $1,000; select startups up to $5,000 | Self-funded (not backed by an Activate Provider). Pre-Series B, founded in the last 10 years, AWS account on a paid plan | Each grant has an expiry date, shown in the Billing console. No extensions ([FAQ](https://startups.aws.com/faq)) |
| [AWS Activate Portfolio](https://aws.amazon.com/startups/credits) | Up to $200,000 | Backed by an Activate Provider (a VC, accelerator or incubator), which gives you its Organization ID to apply with. Pre-Series B, founded in the last 10 years, AWS account on a paid plan | As Founders |
| [AWS Credits for AI Startups](https://aws.amazon.com/startups/credits) | $200,000+ | Invite only, after Activate Portfolio | As Founders |
| [Google for Startups Cloud: Start](https://cloud.google.com/startup/benefits) | Up to $2,000 | Working MVP, plans to raise venture funding soon, founded in the last 24 months, no Google Cloud credits beyond the trial | One year |
| [Google for Startups Cloud: Scale](https://cloud.google.com/startup/benefits) | Up to $200,000: year 1 covers 100% of usage up to $100,000, year 2 covers 20% up to another $100,000 | VC-funded: Pre-Seed or Seed in the last 5 years, or Series A in the last 12 months. Founded in the last 5 years. No more than $5,000 in earlier Google Cloud credits | Two years |
| [Google for Startups Cloud: AI](https://cloud.google.com/startup/ai) | Up to $350,000: year 1 covers 100% up to $250,000, year 2 covers 20% up to another $100,000 | Scale criteria, plus Gemini as a foundation of the main product. At Google's discretion | Two years |
| [Microsoft for Startups](https://learn.microsoft.com/en-us/startups/microsoft-for-startups/overview) | $200, then $5,000 after business verification, up to $150K over time with "verified progress, service adoption, and sustained Azure usage" | A software product the company owns. Privately held, for-profit, headquartered where Azure is available, under $350,000 in lifetime free Azure credits, no Series C or later ([eligibility](https://learn.microsoft.com/en-us/startups/microsoft-for-startups/application)) | $200: 90 days. $5,000: 180 days. From the $25,000 milestone: two years ([FAQ](https://learn.microsoft.com/en-us/startups/microsoft-for-startups/mfs-faqs)) |
| [Microsoft for Startups, Investor Network](https://learn.microsoft.com/en-us/startups/microsoft-for-startups/application) | Higher tiers; the application guide says "up to $350,000" | As above, plus a 10-character referral code from an Investor Network investor, accelerator or VC | Two years from approval |

Google's year 2 pays only 20% of the bill, so you pay the other 80%. Microsoft's overview and home page say up to $150K; its application guide says up to $350,000 for Investor Network startups.

## 🧮&nbsp;How much CI that buys

**The size.** 8 vCPU and 16 GB is a good CI runner. Go and Node builds use every core, and `go test -race` is slow on small machines ([Fleet setup](fleet-setup.md#4-lessons-learned)). 2 GB per vCPU is enough for Go and Node jobs. Start at one job per 4 cores: two jobs at once on the 8-core ARM picks, one on the x86 picks (4 cores, see below).

**ARM first.** On Graviton, Axion and Cobalt each vCPU is a whole core. On these x86 machines a vCPU is one thread of a core, so 8 vCPU is 4 cores. Go, Node and the GitHub Actions runner all ship for Linux arm64. Pick the x86 machine only when a tool or container image has no arm64 build.

**The region.** CI doesn't care about latency, so each pick uses the cheapest region we found for it.

Linux prices per hour, checked December 14, 2026. On-demand is the list price. Spot is the current price for spare capacity and moves daily or faster.

| Cloud | Machine | CPU | vCPU / RAM | Region | On-demand | Spot |
|---|---|---|---|---|---:|---:|
| AWS | **c8g.2xlarge** | Graviton4 (ARM) | 8 / 16 GiB | Asia Pacific (Hyderabad), `ap-south-2` | $0.21592 | $0.0388 |
| AWS | c6a.2xlarge | AMD EPYC (x86) | 8 / 16 GiB | Asia Pacific (Hyderabad), `ap-south-2` | $0.187 | $0.0366 |
| Google Cloud | **c4a-highcpu-8** | Axion (ARM) | 8 / 16 GiB | Phoenix, `us-west8` | $0.30304 | $0.027296 |
| Google Cloud | n4d-highcpu-8 | AMD EPYC (x86) | 8 / 16 GiB | Mumbai, `asia-south1` | $0.217312 | $0.114336 |
| Azure | **D8pls_v6** | Cobalt 100 (ARM) | 8 / 16 GiB | Central India, `centralindia` | $0.163 | $0.030122 |
| Azure | D8als_v6 | AMD EPYC (x86) | 8 / 16 GiB | Central India, `centralindia` | $0.208 | $0.038438 |

Sources: AWS [on-demand](https://aws.amazon.com/ec2/pricing/on-demand/) and [Spot](https://aws.amazon.com/ec2/spot/pricing/) pricing, Google [VM pricing](https://cloud.google.com/products/compute/pricing/general-purpose) and [Spot VM pricing](https://cloud.google.com/spot-vms/pricing), and the [Azure Retail Prices API](https://learn.microsoft.com/en-us/rest/api/cost-management/retail-prices/azure-retail-prices) behind [Azure's Linux VM pricing](https://azure.microsoft.com/en-us/pricing/details/virtual-machines/linux/).

Notes on the picks:

- **AWS.** Mumbai (`ap-south-1`) has the same on-demand prices and is on by default; Hyderabad is an opt-in region you enable first. Spot in Mumbai was $0.1094 for c8g.2xlarge. The US regions list c8g.2xlarge at $0.31792–0.31904.
- **Google Cloud.** c4a-highcpu-8 costs the same on demand in `us-central1`, `us-east1` and `us-west8`; `us-west8` had by far the cheapest Spot price. n4d-highcpu-8 Spot was cheapest in `us-east1`, at $0.061744, where on-demand is $0.28584.
- **Azure.** Central India was the cheapest region with general access for both. East US lists D8pls_v6 at $0.248.

**The arithmetic.** Hours = credits ÷ $/hour. One always-on runner uses 730 hours a month, 8,760 a year.

| Machine (region) | $/hour | $/month, 24/7 | Hours per $100,000 | Years of one 24/7 runner per $100,000 |
|---|---:|---:|---:|---:|
| c8g.2xlarge on-demand (Hyderabad) | 0.21592 | 157.62 | 463,134 | 52.9 |
| c8g.2xlarge Spot (Hyderabad) | 0.0388 | 28.32 | 2,577,320 | 294.2 |
| c6a.2xlarge on-demand (Hyderabad) | 0.187 | 136.51 | 534,759 | 61.0 |
| c4a-highcpu-8 on-demand (`us-west8`) | 0.30304 | 221.22 | 329,989 | 37.7 |
| c4a-highcpu-8 Spot (`us-west8`) | 0.027296 | 19.93 | 3,663,540 | 418.2 |
| n4d-highcpu-8 on-demand (Mumbai) | 0.217312 | 158.64 | 460,168 | 52.5 |
| D8pls_v6 on-demand (Central India) | 0.163 | 118.99 | 613,497 | 70.0 |
| D8pls_v6 Spot (Central India) | 0.030122 | 21.99 | 3,319,833 | 379.0 |
| D8als_v6 on-demand (Central India) | 0.208 | 151.84 | 480,769 | 54.9 |

**$100k of AWS credits ≈ 53 years of one always-on c8g.2xlarge** at the on-demand price.

What the largest amounts would buy if the whole grant went to one ARM runner at on-demand prices. These are illustrations, not what every startup gets: Microsoft unlocks its credits in steps, and Google's second year pays only 20% of the bill.

| Grant | ÷ $/hour | Runner-hours | Runner-years |
|---|---:|---:|---:|
| AWS Activate Portfolio, $200,000 | 0.21592 | 926,269 | 105.7 |
| Google Scale year 1, $100,000 | 0.30304 | 329,989 | 37.7 |
| Google AI year 1, $250,000 | 0.30304 | 824,974 | 94.2 |
| Microsoft for Startups, up to $150,000 over time | 0.163 | 920,245 | 105.1 |

The grants last one to two years, so one runner can't use them up. Over two years (17,520 hours) one always-on runner costs $2,856 on D8pls_v6, $3,783 on c8g.2xlarge and $5,309 on c4a-highcpu-8. A large grant can pay for a whole fleet while it covers 100% of the bill. Google's second year covers only 20%, so you pay 80% even with credits left. Even AWS's $5,000 Founders maximum is 31.7 months of one on-demand c8g.2xlarge ($5,000 ÷ $157.62).

## 🎯&nbsp;Recommendation

- **Use the cloud that gave you credits.** The credits matter more than the price differences.
- **Azure: D8pls_v6 in Central India.** The cheapest on-demand pick here: $0.163 an hour, $118.99 a month.
- **AWS: c8g.2xlarge in Hyderabad**, or Mumbai if you'd rather not enable an opt-in region. $0.21592 an hour in both.
- **Google Cloud: c4a-highcpu-8 in `us-west8`.** Same on-demand price as `us-central1`, much cheaper Spot.
- **x86 only when you must:** c6a.2xlarge in Hyderabad or Mumbai, n4d-highcpu-8 in Mumbai (`asia-south1`), or D8als_v6 in Central India.
- **On-demand for runners that must finish, Spot for retryable CI.** Never run release jobs on Spot.

## 🚧&nbsp;Limits

- **Credits expire.** Usually after one to two years, sooner for Microsoft's first milestones (90 and 180 days). AWS and Microsoft don't extend them. After that every VM costs its list price.
- **Spot VMs can be reclaimed mid-job.** The cloud takes the VM back when it needs the capacity, and the job on it fails. Fine for CI you can re-run; never for releases.
- **The VM price is not the whole bill.** Disks, snapshots, public IP addresses and outbound traffic cost extra.
- **Credits don't cover everything.** AWS excludes most AWS Marketplace charges, upfront fees for Savings Plans and Reserved Instances, and some support plans ([FAQ](https://startups.aws.com/faq)). Google covers only its own pay-as-you-go products, not Marketplace or other third-party products ([benefits](https://cloud.google.com/startup/benefits)). Microsoft charges for services its credits don't cover ([FAQ](https://learn.microsoft.com/en-us/startups/microsoft-for-startups/mfs-faqs)).
- **Prices move.** Spot prices change daily or faster; list prices and program terms change too.

## 🏠&nbsp;Our setup

A Mac mini we already owned does most of our CI work. Four cloud VMs run on startup credits: three Linux VMs (8 vCPU / 32 GB) and one Windows VM (4 vCPU / 16 GB). At list price they would cost about $640 a month; credits pay for them today, so we spend $0 for now.

Credits are a good start. Owned hardware is the better long-term deal: when the credits end, the VMs cost their list price every month, and an owned machine costs nothing more. Measured run times and costs: [Benchmarks](benchmarks.md).
