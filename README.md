<p align="center">
  <img src="brand/hero.svg" alt="Agent Smith: classified compute, declassified costs" width="880">
</p>

<p align="center">
  Blacksmith bills by the minute. Agent Smith bills you <code>[REDACTED]</code>. It is zero.
</p>

## 🕶️ What it is

**Run GitHub Actions on your own hardware.** One open-source binary, `agentsmith`, puts runners on your machines and shows them all on one dashboard. A runner is GitHub's program that picks up your CI jobs and runs them.

- **Your own hardware.** Mac minis, Hetzner boxes, a VPS, or a machine you already have.
- **A flat cost.** You pay for the box, not per CI minute. More jobs cost nothing extra.
- **One dashboard.** Every machine, runner and job in one place, with wait times and spare capacity.

## 📊 Dashboard

![Overview page: machines online, busy runners, jobs waiting, queue time and fleet utilization over the last 24 hours](docs/images/dashboard-overview.png)

![Machines page: each machine with its OS, agent version, busy runners, CPU, RAM, disk and utilization](docs/images/dashboard-machines.png)

Try it with fake data: run `agentsmith server run --demo`, open `http://127.0.0.1:7878` and sign in with `demo`.

## ⚡ Quickstart

You need Go, and one machine for the dashboard on a private network such as Tailscale.

1. **Install the dashboard.** There is no published release yet, so build it from source:

   ```sh
   git clone https://github.com/agent-grid/agentsmith && cd agentsmith
   make build dist
   sudo install -m 0755 bin/agentsmith /usr/local/bin/agentsmith
   agentsmith server init --tailscale   # prints the URL and admin password, once
   mkdir -p ~/.agentsmith/server/dist && cp dist/* ~/.agentsmith/server/dist/
   sudo agentsmith service install server --user "$USER"
   ```

2. **Open it.** Go to the URL that `init` printed, such as `http://<host>:7878`, and sign in.
   Then Settings → **Connect GitHub**, and tick the repos to watch.

3. **Add a machine.** Open Machines → **Add machine** and copy the command it shows.
   Run it on the new machine as the normal user that will own the runners, not root:

   ```sh
   curl -fsS --noproxy '*' http://<host>:7878/join/<code> | sh
   ```

   The machine shows up within 15 seconds. The code works once, for 15 minutes.
   To give it a runner too, tick Options → **Also create a runner** before you copy.

Not on Tailscale, or want TLS? See [Full setup](docs/setup.md#full-setup).

## 🔁 Switch a workflow

`runs-on` is the line in a workflow file that picks where a job runs. Point it at your runners:

```diff
 jobs:
   test:
-    runs-on: ubuntu-latest
+    runs-on: [self-hosted, linux, x64]
```

To try one machine first, give its runner your own label and use `runs-on: [self-hosted, my-fleet]`.

## ✨ Features

- Fleet health: machines online, busy or offline, with CPU, memory, load and disk.
- Every runner on every machine, with live busy state.
- Jobs from your repos, with the machine that ran them, wait time and duration.
- Benchmarks: the same job's median time on each machine.
- Capacity: how many merges a day your fleet can keep up with.
- Outside minutes: CI time that still ran on GitHub's hosted runners.
- Runners you set up yourself show up too. Agent Smith never changes them.

## 🔒 Security

- **Your network.** The dashboard listens on localhost unless you say otherwise. Keep it on a private network.
- **TLS or an encrypted overlay.** Beyond localhost it needs TLS, or your opt-in for an encrypted network such as Tailscale.
- **Private repos only.** A runner runs any code a workflow gives it, and on a public repo a stranger's pull request can be that workflow.
- **A separate account per repo.** Run each repo's runners under their own OS user, with no sudo.

The full model and its known limits: [Security model](docs/setup.md#security-model).

## 📚 Docs

- [How it works](docs/how-it-works.md): architecture, storage and security, in diagrams.
- [Agent runbook](docs/agents.md): add a machine step by step. Written for AI agents, fine for people.
- [Self-hosted runners in 5 minutes](docs/self-hosted-runners-in-5-minutes.md): new to runners? Start here.
- [SPEC](SPEC.md): scope, API and security model, in full.
- [Full setup and reference](docs/setup.md): every step and flag, and the CLI.

## 🤖 For AI agents

<details>
<summary>A prompt for your coding agent</summary>

Give your agent a shell on the CI machine. Use an admin account, not the one that will run jobs. Then paste:

```text
Install Agent Smith on this machine and add it to my fleet at <dashboard-url>.
Follow https://github.com/agent-grid/agentsmith/blob/main/docs/agents.md step by step.
Put the runners in a dedicated OS account with no sudo and no GitHub login; only private or internal repos.
Ask me for the repo, the runner label and the join token file; never put a token on a command line.
```

The [agent runbook](docs/agents.md) has every step. It also ships as a skill in [`skills/agentsmith-setup`](skills/agentsmith-setup/SKILL.md).
[`llms.txt`](llms.txt) indexes the docs.

</details>

---

Apache-2.0. See [LICENSE](LICENSE). Bundled fonts are under the [SIL Open Font License](web/static/brand/fonts).

Agent Smith is an independent open-source project, grown out of AgentGrid.
It is not affiliated with GitHub, Blacksmith or any film studio.
