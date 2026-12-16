# AgentSmith launch: what people told us

Feedback analysis from the Product Hunt launch day, Dec 15, 2026 (08:00 UTC Dec 15 to 08:00 UTC Dec 16), based on every reply we captured on LinkedIn and X. Everyone is anonymised: people are described by role and segment, quotes are short and unattributed, and contacts' employers are left out.

| Metric | Value |
|---|---|
| People contacted | **870** (643 LinkedIn, 227 X) |
| People who replied | **94** (72 LinkedIn, 22+ X) |
| Replies with real CI detail (tool, bill, setup or blocker) | **~45** |
| Hot or warm leads worth a follow-up | **15** (1 call booked on the day) |

How the replies were collected: every LinkedIn thread with a reply was read in full the day after. X public replies were read live where X would load them; X DMs are partial, rebuilt from reads taken while sending, because X Chat does not render while the AgentGrid window is covered. The raw conversations stay in a private outreach database, not in this repository.

## 1. The short version

1. **Cost is a real pain for one clear segment only:** small product teams on GitHub Actions or Blacksmith paying **about $180 to $300 a month**. Every person in that segment was interested. Three of them gave a dollar figure without being pushed.
2. **For everyone else the pain is not the bill.** Big-company engineers said cost is "a drop in the bucket" or "never a concern". What they care about is **speed, reliability, queue times and CI complexity**. Solo developers mostly have no CI at all, or sit on the free tier.
3. **Agent-driven CI is the strongest new theme.** Several people raised it unprompted: agents write too many tests and bloat run times, "slop CI" that is always red, teams merging 30 PRs a day or a couple of thousand PRs a month, agents running tests on hosted cloud computers. The bill story lands best when it is framed as "agents changed your CI volume".
4. **The objections are concrete and fixable:** "I don't want to manage machines", job isolation on shared machines, caches when a job lands on a different machine, what happens when my machine is full, and "do I need a Mac mini?" (machine specs).
5. **Feature requests point past GitHub Actions:** Forgejo, TeamCity, GitLab and Azure DevOps came up, as did VM-per-job for multi-distro kernel testing, published minimum specs, and bursting to the cloud when owned capacity is full.

## 2. What people use for CI today

| Setup | People | Detail |
|---|---|---|
| GitHub Actions, hosted and paid | 8 | One team at ~$40/mo; one also on CircleCI and "pretty careful about how much we spend"; one day job also on AWS CodeBuild. |
| Blacksmith (on top of GitHub Actions) | 4 | One also offloads part of CI to a Mac mini. |
| GitHub free tier or startup credits | 5 | One gets GitHub Enterprise through a startup credits program. |
| Other hosted CI | 4 | CircleCI, Azure DevOps at enterprise clients, Bitbucket Pipelines, GitLab, a hosted agent-compute vendor. |
| Already self-hosted or home-built | 12 | Self-hosted Buildkite on a Mac mini, TeamCity, Forgejo, a home-built agent-and-workers CI, a 108-logical-CPU fleet, a large homelab, one company that owns and sells compute. |
| Internal big-company tooling | 3 | Proprietary internal CI at large tech companies; "fully handled". |
| No CI at all | 8 | Local tests, agents running tests on hosted cloud computers, a few setting CI up now. |

Counts are people who said it outright; several replies were too short to classify (congratulations, "will check it out").

### What they pay

| Bill | Who | Quote |
|---|---|---|
| $200–300 / month | Small team on GitHub Actions | "I need to check but 200-300$ per month I would say!" |
| ~$200 / month | Small team on Blacksmith | "we run Blacksmith and spend about 200$/mo with it" |
| ~$180 / month | Small team on Blacksmith + GitHub Actions | "The bill is roughly $180/mo." |
| Saved $400 / month | Founder who moved part of CI to a Mac mini | Even with Blacksmith at 50% off (from an earlier conversation). |
| Under $20 / month | Solo developer on a hosted agent-compute vendor | "My ci cost is well under the $20 sub" |
| $0 | Five people on free tiers or fully local | "Nice automation. Pay 0. All local" |
| Doesn't matter | Three big-company engineers | "Day job doesn't care about github actions spend (it is a drop in the bucket)" |

### Have they tried self-hosting?

> "I recently switched from CircleCI to BuildKite self hosted on an M6 Mac mini. The move reduced cost to $0, and after some optimisations was about 3-4x faster."
> — an engineer, the clearest proof point of the day

Self-hosting split people into two groups. **Builders** already do it, or built their own (11 people). **Buyers** mostly **did not know it was an option**:

> "Oh so you mean with your setup I won't have to pay github actions anymore?" — ~$200–300/mo on GitHub Actions

> "Not sure if we've evaluated self-hosted runners tbh." — ~$180/mo on Blacksmith

> "hasn't been a major problem, yet so far. So haven't really explored other solutions." — on startup credits

## 3. Segments

| Segment | Count | What they said | Fit |
|---|---|---|---|
| **Small product teams paying ~$200/mo** | 7 | Bill is noticed but nobody owns the fix; a colleague owns CI. Queue times on hosted macOS/ARM runners hurt. | best fit |
| **Agent-heavy teams** (high PR volume) | 5 | 30 PRs merged a day, ~2k PRs a month, agents bloat tests, "slop CI" that is always red. | best fit, biggest upside |
| **Big companies, cost doesn't matter** | 8 | Internal tooling, cost "never a concern"; care about speed, reliability, complexity ("footguns for new devs"). | poor fit for the cost pitch |
| **Solo devs / no CI / free tier** | 14 | No production, local tests, agents clicking through simulators, free runners. Some are setting CI up now. | later, community |
| **DIY builders / already self-hosted** | 11 | Own hardware, homelabs, custom CI. Ask about isolation, caching, capacity, other forges. | contributors, early adopters |
| **Startup credits** | 2 | Credits cover GitHub Enterprise. Free cloud credits buy time, but their hardware is expensive and runs out. | later, when credits end |
| **Friends and network, no CI detail** | ~30 | Congratulations, "upvoted", "will take a look". Personal catch-ups. | goodwill, not research |

## 4. Objections and blockers

| Objection | Quote or detail |
|---|---|
| "I don't want to manage machines" | "blacksmith. don't want to deal with own machines" |
| Owned machines don't scale for many agents | "scaling Mac minis for concurrent agents again will bottleneck and be much more expensive than paying for 60 mins of vm time" · "A Mac Mini is not going to cut it." |
| Capacity / offline failover | "what if my machine itself is fully booked, and have no capacity?" |
| Security and isolation | "How are you isolating jobs on shared machines? That's what decides if teams with private repos can trust it" |
| Cache across machines | "How do you handle caches when a job lands on a different machine each run?" |
| "Do I need a Mac mini?" / specs | "Rather than putting the Mac mini as a requirement, why isn't the requirement x amt of VRAM or a certain spec" · "Do I need a dedicated machine for this? Or can I run it in the background?" |
| Not on GitHub Actions (5 people) | "I would need Forgejo support… GitHub is no longer in my CI and deploy automation stack at all." |
| Cost isn't the pain (4 people) | "CI cost has never been a concern for me… Speed/reliability of CI - yes, a regular topic" · "Major thing was complexity and footguns for new devs" |
| Already built their own (3 people) | "I do have my own local custom system already so it's not for me but I see the benefit for other people." |
| Home network limits | "Oh my 100mbit bandwidth would have hit earlier" |
| "I doubt your numbers" | "non-model compute is very cheap, I highly doubt your numbers for basic CI builds" · "where is the high cost coming from?" |
| Own or rent? | "Still curious how owning hardware over renting VMs makes sense for this specific use case but agree that github actions is nonsense" |
| "My AI can build that" | "once we exceeded the github spend I had AI vibe code a PR deployer… super simple for the AI to build and manage this" |
| Crowded market | "Also somewhat saturated field. Depot, namespace, blacksmith, etc" |

## 5. Feature requests

- **Other forges and CI systems:** Forgejo, TeamCity, GitLab, Azure DevOps (one request each).
- **VM per job, multi-distro:** a lab tests on about 12 Linux distros with different kernels and doesn't want 12 hosts × jobs.
- **Published machine requirements:** minimum and recommended specs, like a game on Steam, and whether it can run in the background on a daily-driver machine. One person asked about a small 8 GB, 25 W ARM board.
- **Job isolation** on shared machines, explained up front for private repos.
- **Shared or warm caches** across machines.
- **Burst to the cloud** when owned capacity is full (also how we run our own Azure capacity today).
- **Help making CI relevant, not just cheaper:** agent-written tests bloat run times; people asked for tips on "relevant, useful CI". The founder's answer in that thread is a ready-made guide: ask the agent what each test is worth, run CI only when a PR is ready and on merge, and run the full suite a few times a day.
- **Disk wear monitoring:** CI writes hard to consumer SSDs; read SMART data and predict when a disk passes its rated TBW (from a long thread on running Mac minis flat out).
- **"How much are you spending on CI?"** Connect GitHub and show what you spend and what you could have spent; decision makers rarely know the CI cost, let alone how much agents add.
- **A control plane across CI providers:** "Just be the openrouter for ci providers": route each job to the cheapest capable compute, owned or rented.
- **Payload visibility:** what is actually running and where the cost comes from.
- **Monitoring through the agent harness:** one user lets "whatever harness I'm using" watch the runners, which fits the read-only MCP endpoint.

## 6. Leads

Fifteen people are worth a follow-up this week. The named list stays in the private outreach records, not here. The pattern:

- **One call booked and one offered** on the day, both from warm "been a while" openers.
- **Three small teams paying ~$180–300/mo** (GitHub Actions or Blacksmith) who had never evaluated self-hosting. In two of them a colleague owns CI, so the next step is an intro to the CI owner.
- **One user switched** from a hosted runner product to AgentSmith local runners on launch day and wants to contribute.
- **Two design-partner candidates** for VM-per-job and microVM isolation.
- **Two agent-heavy teams** with very high PR volume, one on free tiers today, one on a home-built CI (a peer, not a buyer).
- **Three X builders** with concrete pain: hosted macOS/ARM queue times, a CPU-hungry 16-person team, a company that sells compute (partner or competitor).
- **A handful of light check-ins** ("I'll give it a try today", setting up CI now).

## 7. Patterns and surprises

- **The opener decides the answer.** Discovery DMs that asked "what do you use, roughly what's the bill, have you tried self-hosting?" got the richest answers. Launch-note DMs got "congrats, upvoted".
- **"Not my area" is a common answer at bigger companies.** The CI owner is someone else. The buyer is one hop away, so asking for an intro is the natural next step.
- **Several people read the note as something else:** a fundraising pitch (a VC asked for a deck form), a GTM sales pitch, or didn't know what "PH" meant.
- **The Mac mini is a great hook but also a misunderstanding.** It made the story concrete and spread on X, but a non-developer read it as a requirement ("isn't it overkill?").
- **X builders out-engage LinkedIn on substance.** X replies were shorter but technical (isolation, caches, capacity, bandwidth, BTUs). LinkedIn replies were warmer and more personal.
- **Agents are now part of the CI conversation everywhere:** agents watch runners, agents decide which tests to run, agents write the tests that slow CI down, and some people say CI "dissolved into messages" between agents.
- **People are leaving hosted agent compute for their own machines.** Two people said they moved from a hosted runner product to their own machine on or just before launch day.
- **"My agent can build it" is the real competitor for builders.** Several people already had an AI build their own deployer or runner setup. For them the value has to be the fleet view, safety and the hard parts (isolation, caching, capacity), not the install.
- **Mac mini owners want to push hardware hard,** and the long threads were about SSD wear, cooling and bandwidth, not about YAML.
- **Big-company people don't care about the bill.** That is a clean segmentation signal, not a failure: drop the bill question for them and ask about speed and queue times instead.

## 8. Product and positioning implications (prioritised)

1. **Lead with "agents changed your CI volume", not "CI is expensive".** The cost story only lands for the $200/mo segment; the volume and queue-time story lands for agent-heavy teams and big companies alike.
2. **Show the math, with our own bill.** Engineers doubt the numbers ("non-model compute is very cheap"). Our real curve, GitHub Actions at $100/mo, then Blacksmith at $500, then a cheaper provider at $1,000 and climbing toward $3,000 as agents scaled, is the most convincing answer. Pair it with a "what are you spending?" check that reads a GitHub org's usage.
3. **Ship a "Will it fit my machine?" page:** minimum and recommended specs, runs in the background, works on Linux, Windows and any Mac, not just a Mac mini. Answers the most common confusion in one link.
4. **Write the isolation and cache story up front** (security page plus a "caches across machines" doc). Isolation is the trust gate for private repos; today jobs run on the host without VM or container isolation, so say that plainly and show the roadmap.
5. **Overflow to cloud when owned capacity is full.** It answers "what if my machine is booked?", "I don't want to manage machines" and "doesn't scale" together, and matches how we run Azure ourselves.
6. **VM-per-job / multi-distro as a design-partner track** (microVMs, Fireactions).
7. **A "relevant CI for agents" playbook** (blog post or docs): test value, CI only on ready PRs and merge, full suite a few times a day. It's useful to people who never install AgentSmith, so it's good top-of-funnel material.
8. **Track other forges as demand, don't build yet:** Forgejo, GitLab, TeamCity, Azure DevOps each came up once. Count requests before committing.
9. **Sales motion for the $200/mo segment:** ask for the intro to the CI owner, offer a 20-minute setup, and use the calculator to show the break-even.

## Appendix: unread threads

23 LinkedIn threads had replies that sat unread until capture; opening them to save the conversation marked them read, so each needs a personal reply. X DM threads could not be opened (X Chat does not render while the window is covered), so their unread state is unknown.
