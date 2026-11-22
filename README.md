<p align="center">
  <img src="brand/hero.svg" alt="Agent Smith: classified compute, declassified costs" width="880">
</p>

<p align="center"><strong>Run GitHub Actions on your own hardware.</strong></p>

<p align="center">Hosted CI such as Blacksmith bills by the minute. Agent Smith bills you <code>[REDACTED]</code>. It is zero.</p>

## 🕶️ What it is

One open-source binary, `agentsmith`, puts runners on your machines and shows them all on one dashboard.

A runner is GitHub's program that picks up your CI jobs and runs them.

- **Your own hardware.** Mac minis, rented servers from Hetzner or any cloud, or a box you already own.
- **A flat cost.** You pay for the machine, not per CI minute. More jobs cost nothing extra.
- **One dashboard.** Every machine, runner and job in one place, with wait times and spare capacity.

## 📊 Dashboard

![Overview page: 7 of 7 machines online, busy runners, jobs, queue time and utilization over the last 24 hours](docs/images/dashboard-overview.png)

Try it with fake data: run `agentsmith server run --demo`, open the URL it prints and sign in with `demo`.

## ⚡ Quickstart

The dashboard machine needs macOS or Linux, with `git`, `make`, Go, `sudo` and [Tailscale](https://tailscale.com) running.

Tailscale is a private, encrypted network between your machines. Install it on every machine; the dashboard listens only on it.

1. **Install the dashboard.** There is no published release yet, so build it from source:

   ```sh
   git clone https://github.com/agent-grid/agentsmith && cd agentsmith
   make build dist
   sudo install -m 0755 bin/agentsmith /usr/local/bin/agentsmith
   agentsmith server init --tailscale   # prints the URL and admin password, once
   mkdir -p ~/.agentsmith/server/dist && cp dist/* ~/.agentsmith/server/dist/
   sudo agentsmith service install server --user "$USER"
   ```

2. **Connect GitHub.** Open the URL that `init` printed, such as `http://<host>:7878`, and sign in.

   Click Settings → **Connect GitHub**, then tick the repos to watch.
   The first time, it is a 3-step setup that creates your own read-only GitHub App. After that, it is one button.

3. **Let it create runners.** The app can only read, so registering runners needs a second token: the provision token.

   Create a [fine-grained token](https://github.com/settings/personal-access-tokens/new) for your repos with Administration: Read and write.
   Paste it in Settings → **Advanced** → Tokens → **Provision token**.

4. **Add a machine and its runner.** Click Machines → **Add machine**, then open **Options**.

   Tick **Also create a runner**, pick the repo and click **New command**. Copy the command it shows.

   Run it on the new machine as the normal user that will own the runner, not root. It looks like this:

   ```text
   curl -fsS --noproxy '*' http://HOST:7878/join/CODE | sh
   ```

   The machine and its runner show up within 15 seconds. The command works once, for 10 minutes.

Want HTTPS, or a network other than Tailscale? See [Full setup](docs/setup.md#full-setup).

## 🔁 Switch a workflow

`runs-on` is the line in a workflow file that picks where a job runs. Point it at your runners:

```diff
 jobs:
   test:
-    runs-on: ubuntu-latest
+    runs-on: [self-hosted, linux, x64]
```

Every runner gets three labels by default: `self-hosted`, its OS and its CPU type. A job runs on a runner that has all of its labels.

To try one machine first, add your own label under Add machine → Options → **Extra labels**. Then use `runs-on: [self-hosted, my-label]`.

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
- **Encrypted traffic.** Beyond localhost it needs HTTPS, or a private encrypted network such as Tailscale.
- **Private repos only.** A runner runs any code a workflow gives it. On a public repo, a stranger's pull request can be that workflow.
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
