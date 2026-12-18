<p align="center">
  <img src="brand/hero.svg" alt="AgentSmith: classified compute, declassified costs" width="880">
</p>

<p align="center">
  <a href="https://agentgrid.sh/agentsmith"><img src="https://img.shields.io/badge/%F0%9F%93%96-Docs-blue" alt="📖 Docs"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/agent-grid/agentsmith" alt="License"></a>
  <a href="https://github.com/agent-grid/agentsmith/releases/latest"><img src="https://img.shields.io/github/v/release/agent-grid/agentsmith" alt="Latest release"></a>
  <a href="https://github.com/agent-grid/agentsmith/actions/workflows/ci.yml"><img src="https://github.com/agent-grid/agentsmith/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/agent-grid/agentsmith" alt="Go version"></a>
</p>

<p align="center">
  <a href="https://www.producthunt.com/products/agentsmith?embed=true&amp;utm_source=badge-featured&amp;utm_medium=badge&amp;utm_campaign=badge-agentsmith">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://api.producthunt.com/widgets/embed-image/v1/featured.svg?post_id=1361860&amp;theme=dark">
      <img src="https://api.producthunt.com/widgets/embed-image/v1/featured.svg?post_id=1361860&amp;theme=light" alt="AgentSmith - Run GitHub Actions on your own hardware. $0 per minute. | Product Hunt" width="250" height="54">
    </picture>
  </a>
</p>

<p align="center">Built and sponsored by <a href="https://agentgrid.sh">AgentGrid</a></p>

<p align="center"><strong>Run GitHub Actions on your own hardware.</strong></p>

<p align="center">Hosted CI bills by the minute. AgentSmith is free: you already own the hardware.</p>

> **Status: v0, early.** It works on a real fleet. Expect rough edges, and changes to flags and the API between releases. Bug reports are welcome.

## 💡 Why we built this

- **We paid over $1,000 a month for CI** on 4-vCPU hosted runners.
- **AI agents open pull requests around the clock,** so CI minutes climb without anyone noticing. We now run up to about 12,000 CI minutes a day.
- **We pay $0 a month for CI today:** a Mac mini we already owned, plus 4 cloud VMs covered by startup credits. Without credits, those VMs would list at about $640 a month, still far below the $2.1–4.4K the same minutes cost at GitHub's Linux 4-core rate.
- **A Mac mini we already owned does the most work, at no extra cost.**

> 💡 **Tip:** startup cloud credit programs (Azure, AWS, Google Cloud) can cover cloud VMs at first; ours run on credits today. Owned hardware is still the better long-term deal.

**What's next:** more Mac minis. Owned hardware is the cheapest way to absorb CI peaks and cut queue time.

## CI benchmarks

The same GitHub Actions release job finished **81 seconds sooner** on a self-hosted Mac mini and **18 seconds sooner** on a shared Azure VM than on GitHub-hosted Linux.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/benchmarks/release-cold.dark.svg">
  <img src="docs/images/benchmarks/release-cold.light.svg" alt="Cold release job medians over five runs each. GitHub-hosted Linux took 2m 06s, self-hosted Azure Linux 1m 48s (17% faster), and a self-hosted Mac mini 45s (180% faster).">
</picture>

With warm caches, Azure and GitHub-hosted Linux were much closer at **25s** and **27s**. [See the full results, cache details, Go race tests and Hugo builds](docs/benchmarks.md).

## 🕶️ What it is

One open-source binary, `agentsmith`, puts runners on your machines and shows them all on one dashboard.

A runner is GitHub's program that picks up your CI jobs and runs them.

- **Your own hardware.** Mac minis, rented servers from Hetzner or any cloud, or a box you already own.
- **A flat cost.** You pay for the machine, not per CI minute. More jobs cost nothing extra.
- **One dashboard.** Every machine, runner and job in one place, with wait times and spare capacity.

## 🎥 Demo Video

<p align="center">
  <a href="https://youtu.be/e0W4xRaoQG8" aria-label="▶ Watch the demo (5 min)"><img src="docs/images/demo-video.jpg" width="640" alt="AgentSmith demo video (YouTube)"><br>▶ Watch the demo (5 min)</a>
</p>

## 📊 Dashboard

![Overview page: 7 of 7 machines online, busy runners, jobs, queue time and utilization over the last 24 hours](docs/images/dashboard-overview.png)

- **Try it with fake data:** run `agentsmith server run --demo`, open the URL it prints and sign in with `demo`.
- **Ask your AI agent about the fleet:** MCP at `/mcp` is read-only by default ([docs/connect-an-agent.md](docs/connect-an-agent.md)).

## ⚡ Quickstart

1. **Install the dashboard** on a Mac or Linux machine. It needs root or sudo, and [Tailscale](https://tailscale.com) connected; it checks both first and says what to fix. No Tailscale? Give the dashboard [another address or HTTPS](docs/setup.md#another-address-or-https).

   ```sh
   curl --proto '=https' -fsSL https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh | sh -s -- --server
   ```

   It prints the dashboard URL and the admin password. **Save the password:** it's shown only during the install and can't be read back later.
2. **Connect GitHub:** open the dashboard, sign in, click **Connect GitHub** and tick your repos. We recommend a dedicated GitHub account so other tools don’t use up its hourly limit.
3. **Add a machine:** Machines → **Add machine**, then paste the command it shows on the new machine. On Windows (the **Windows** tab, in an elevated PowerShell), the agent joins the fleet and reports the machine's CPU, memory and disk and the runners already on it; AgentSmith can't create or manage runners there yet ([#227](https://github.com/agent-grid/agentsmith/issues/227)).

**Only have a Windows PC?** The dashboard runs on macOS or Linux, not on Windows. Run it in Ubuntu on WSL2, try it with fake data (`agentsmith server run --demo`), then add the PC itself from the Windows tab: [Only a Windows PC](docs/setup.md#only-a-windows-pc).

Building from source instead? See [Build from source](#build-from-source).

## 🤖 For AI agents

<details>
<summary>A prompt for your coding agent</summary>

Give your agent a shell on the CI machine. Use an admin account, not the one that will run jobs. Then paste:

```text
Install AgentSmith on this machine and add it to my fleet at <dashboard-url>.
Follow https://github.com/agent-grid/agentsmith/blob/main/docs/agents.md step by step.
Put the runners in a dedicated OS account with no sudo and no GitHub login; for a public repo, ask me first: fork guard on every self-hosted job, approval for all outside contributors, never approve a fork's run.
Ask me for the repo, the runner label and the join token file; never put a token on a command line.
```

The [agent runbook](docs/agents.md) has every step. It also ships as a skill in [`skills/agentsmith-setup`](skills/agentsmith-setup/SKILL.md).
[`llms.txt`](llms.txt) indexes the docs.

</details>

## 🔁 Switch a workflow

Give a machine a runner from the Overview's **Get started** list, or Repos → **Run this repo on my fleet**. Choose **Role label** `size-s` for the example below.

`runs-on` is the line in a workflow file that picks where a job runs. Point it at your runners:

```diff
 jobs:
   test:
-    runs-on: ubuntu-latest
+    runs-on: [self-hosted, linux, x64, size-s]
```

- Every runner AgentSmith adds gets `self-hosted`, its OS, its CPU type, and one role label (`ci` unless you pick another).
- A job runs on any runner that has all of its labels.
- Always include the role. Without it, the line also matches a release runner of the same platform.
- The role doesn't keep other jobs off a runner. A job that asks for less, such as `[self-hosted, linux]`, lands there too, a release job written that way included.
- What keeps a repo's jobs off is what they ask for, plus repo scope. Check the repo's `runs-on: self-hosted` jobs before adding runners.
- Want a separate lane? Set another role under Add machine → Options → **Role label** (`ci` by default), for example `size-m`. Then use `runs-on: [self-hosted, linux, x64, size-m]`.

## ✨ Features

- ⚡ **Warm and ready:** jobs run straight on your machines; caches and toolchains stay warm between jobs, with no VM boot ([see what we measured](docs/benchmarks.md)).
- 🩺 **Fleet health:** machines online, busy or offline, with CPU, memory, load and disk.
- 🏃 **Every runner:** on every machine, with live busy state.
- 📋 **Jobs:** from your repos, with the machine that ran them, wait time and duration.
- ⏱️ **Benchmarks:** the same job's median time on each machine.
- 📈 **Capacity:** how many merges a day your fleet can keep up with.
- 💸 **Outside minutes:** CI time that still ran on GitHub's hosted runners.
- 👀 **Your own runners:** runners you set up yourself show up too; AgentSmith never changes them.

## 🔒 Security

- 🌐 **Your network.** The dashboard listens on localhost unless you say otherwise. Keep it on a private network.
- 🔐 **Encrypted traffic.** Beyond localhost it needs HTTPS, or a private encrypted network such as Tailscale.
- 🛡️ **Public repos need care.** The flip side of running straight on the host: no sandbox, so a runner runs any code a workflow gives it, including a fork's pull request on a public repo. The dashboard won't add runners to a public repo. Attaching your own? Skip fork pull requests in self-hosted jobs, require approval for all outside contributors, and never approve a fork's run ([public repos](docs/public-repos.md)).
- 👤 **A separate account per repo.** Run each repo's runners under their own OS user, with no sudo.

The full model and its known limits: [Security model](docs/setup.md#security-model).

## 📚 Docs

Read them on the website: **[agentgrid.sh/agentsmith](https://agentgrid.sh/agentsmith)**. The pages are built from [`docs/`](docs/).

- [How it works](https://agentgrid.sh/agentsmith/docs/how-it-works): architecture, storage and security, in diagrams.
- [Agent runbook](https://agentgrid.sh/agentsmith/docs/agents): add a machine step by step. Written for AI agents, fine for people.
- [Self-hosted runners in 5 minutes](https://agentgrid.sh/agentsmith/docs/self-hosted-runners-in-5-minutes): new to runners? Start here.
- [Set up your runner fleet](https://agentgrid.sh/agentsmith/docs/fleet-setup): one pool, labels, when to add a lane, and lessons learned.
- [SPEC](SPEC.md): scope, API and security model, in full.
- [Full setup and reference](https://agentgrid.sh/agentsmith/docs/setup): every step and flag, and the CLI.
- [Benchmarks](https://agentgrid.sh/agentsmith/docs/benchmarks): what we've measured so far, and what CI would cost on GitHub-hosted runners.

## 🤝 Contributing and security

- Read [CONTRIBUTING.md](CONTRIBUTING.md) and our [Code of Conduct](CODE_OF_CONDUCT.md).
- To report a vulnerability, use the repository's **Security** tab → **Report a vulnerability**. Details are in [SECURITY.md](SECURITY.md).

<a id="build-from-source"></a>

## 🛠️ Build from source

You need `git`, `make` and the Go version in [`go.mod`](go.mod). No C compiler: the binary is built without cgo.

```sh
git clone https://github.com/agent-grid/agentsmith && cd agentsmith
make build          # bin/agentsmith for this machine
make lint test      # gofmt, go vet, go test -race
make dist           # dist/: binaries for macOS, Linux and Windows (amd64, arm64),
                    # install.sh, install.ps1 and checksums.txt
```

Or directly: `CGO_ENABLED=0 go build -o bin/agentsmith ./cmd/agentsmith`.

To install the dashboard from your build, see [Install from source](docs/setup.md#install-from-source).

---

**License:** MIT, see [LICENSE](LICENSE). Third-party licences: [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

Built and sponsored by [AgentGrid](https://agentgrid.sh). GitHub and GitHub Actions are trademarks of GitHub, Inc.; AgentSmith isn't affiliated with GitHub.
