# Self-hosted runners in 5 minutes

GitHub Actions explained in diagrams, for anyone about to run CI on their own machines. Read the diagrams; the text only fills gaps.

Placeholders: machines `build-1` and `mac-1`, repositories `acme/web` and `acme/api`.

1. [What a runner is](#1-what-a-runner-is)
2. [Labels and `runs-on`](#2-labels-and-runs-on)
3. [Repo runners and org runners](#3-repo-runners-and-org-runners)
4. [Several repos on one machine](#4-several-repos-on-one-machine)
5. [Registration tokens](#5-registration-tokens)
6. [Persistent and ephemeral runners](#6-persistent-and-ephemeral-runners)
7. [Before and after: the workflow YAML](#7-before-and-after-the-workflow-yaml)
8. [Security basics](#8-security-basics)
9. [Where Agent Smith fits](#9-where-agent-smith-fits)

---

## 1. What a runner is

A runner is GitHub's own program (`actions/runner`) running on a machine. It asks GitHub for work, runs one job at a time, and reports back.

```mermaid
sequenceDiagram
  autonumber
  participant Dev as Developer
  participant GH as GitHub Actions
  participant R as Runner on build-1

  R->>GH: long poll over HTTPS: any job for my labels?
  Dev->>GH: push or open a pull request
  GH->>GH: workflow creates a job, queued
  GH-->>R: job assigned
  R->>R: run each step in a shell, as the runner's OS user
  R->>GH: logs, status, result
  GH-->>Dev: check passes or fails
```

- The runner only connects **out** to GitHub. The machine needs no open port.
- One runner runs one job at a time. Want 4 parallel jobs on a machine? Run 4 runners on it.
- A GitHub-hosted runner is the same program on a fresh VM that GitHub throws away after the job, billed per minute.

## 2. Labels and `runs-on`

Every runner carries labels. A job's `runs-on` lists labels. The job goes to an idle runner that has **all** of them.

```mermaid
flowchart LR
  J1["job: runs-on: [self-hosted, linux, x64, size-s]"]
  J2["job: runs-on: [self-hosted, macOS, ARM64, size-s]"]
  J3["job: runs-on: [gpu]"]

  R1["linux-x64-1<br/>self-hosted · linux · x64 · size-s"]
  R2["macos-arm64-1<br/>self-hosted · macOS · ARM64 · size-s"]
  R3["no runner has 'gpu'"]

  J1 --> R1
  J2 --> R2
  J3 -. "waits in the queue" .-> R3
```

- Default labels, added by GitHub: `self-hosted`, the OS (`linux`, `macOS`, `windows`) and the architecture (`x64`, `ARM`, `ARM64`).
- Agent Smith names new runners for what they are, `<os>-<arch>-<n>` (`linux-arm64-3`), keeps the default labels and adds one role label, `ci` unless you pick another (`--labels size-m`). A job asks for a platform and a role: `runs-on: [self-hosted, Linux, ARM64, size-s]`.
- Always include the role: `[self-hosted, Linux, ARM64]` alone would also match a release runner of that platform. Never name a label after a machine or a repo.
- The role protects in one direction only: a job asking for it can't land on runners without it, but a job asking for less, such as `[self-hosted, linux]`, can land on these runners too. What keeps a repo's jobs off them is what those jobs ask for, plus repo scope.
- A job whose labels match no online runner waits in the queue (for up to 24 hours), then fails.

## 3. Repo runners and org runners

A runner is registered at one level, and only workflows at that level can use it.

```mermaid
flowchart LR
  OR["org runner<br/>registered on acme<br/>(runner groups can limit it)"]
  RR["repo runner<br/>registered on acme/web"]
  JW["acme/web jobs"]
  JA["acme/api jobs"]
  OR --> JW
  OR --> JA
  RR --> JW
  RR -. "never" .-x JA
```

| | Repo runner | Org runner |
|---|---|---|
| Who can use it | Workflows in that one repo | Every repo in the org, or those its runner group allows |
| Who can register it | Repo admins | Org owners |
| Good for | Isolating one repo's jobs | A shared pool |
| In Agent Smith v0 | Yes: `agentsmith runner add --repo acme/web` | Not yet (on the roadmap) |

## 4. Several repos on one machine

A repo runner serves one repo. To serve two repos from one machine, run one runner per repo. Put repos with different trust levels under different OS accounts, because runners in one account can read and change each other's files.

```mermaid
flowchart TB
  subgraph M["build-1"]
    subgraph U1["OS account: ci-web"]
      A1["runner build-1-a1b2<br/>repo acme/web"]
      A2["runner build-1-e5f6<br/>repo acme/web"]
    end
    subgraph U2["OS account: ci-api"]
      B1["runner build-1-9c0d<br/>repo acme/api"]
    end
  end
  A1 --> GW["acme/web jobs"]
  A2 --> GW
  B1 --> GA["acme/api jobs"]
```

- Two runners for `acme/web` means two of its jobs run at once.
- Size by cores and RAM: a runner that compiles wants at least one core and a few GB of RAM to itself.
- Agent Smith: one agent per OS account. Run `agentsmith join` and `agentsmith runner add` as each account.

## 5. Registration tokens

Registering a runner takes a short-lived **registration token**. After that, the runner has its own long-lived credentials, and the token is useless.

```mermaid
sequenceDiagram
  autonumber
  participant Admin as Repo admin (PAT or gh)
  participant GH as GitHub API
  participant M as build-1
  participant R as runner config.sh

  Admin->>GH: POST /repos/acme/web/actions/runners/registration-token
  GH-->>Admin: registration token, expires in 1 hour
  Admin->>M: token on stdin (never as an argument)
  M->>R: config.sh --url https://github.com/acme/web
  R->>GH: register with the token
  GH-->>R: runner credentials, stored in the runner directory
  Note over R,GH: from now on the runner uses its own credentials
```

| Token | Who makes it | Lifetime | Used for |
|---|---|---|---|
| Personal access token (PAT) or `gh` login | You | Weeks to months | Minting registration tokens (needs repo `Administration: write`) |
| Registration token | GitHub, on request | 1 hour | Registering one or more runners |
| Removal token | GitHub, on request | 1 hour | Unregistering a runner cleanly |
| Runner credentials | GitHub, at registration | Until the runner is removed | The runner's own long polls |

Treat all of them as secrets: pass them on stdin or from a `0600` file, never on the command line, where they land in shell history and process lists.

## 6. Persistent and ephemeral runners

```mermaid
flowchart LR
  subgraph P["persistent: Agent Smith v0"]
    direction LR
    P1["register once"] --> P2["take a job"] --> P3["run it"]
    P3 -- "next job" --> P2
  end
  subgraph E["ephemeral"]
    direction LR
    E1["register as ephemeral"] --> E2["take one job"] --> E3["run it"] --> E4["unregister,<br/>wipe the machine"]
    E4 -- "new runner" --> E1
  end
  P ~~~ E
```

| | Persistent | Ephemeral |
|---|---|---|
| Lifetime | Many jobs | One job |
| Left behind between jobs | Files in the work directory, caches, background processes | Nothing, if the machine or VM is wiped too |
| Speed | Fast: warm caches, no setup | Slower: a fresh start each time, unless you pre-warm images |
| Needs | Nothing extra | Something to make new runners on demand |
| In Agent Smith v0 | Yes | Not yet (on the roadmap) |

Persistent runners are fine for private repos where everyone who can push is trusted. One job can see what the previous job left.

## 7. Before and after: the workflow YAML

Before, on a GitHub-hosted runner, billed per minute:

```yaml
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-node@v4
        with:
          node-version: 22
      - run: npm ci && npm test
```

After, on your own Linux x64 runners after choosing `size-s` as their role:

```yaml
jobs:
  test:
    runs-on: [self-hosted, linux, x64, size-s]
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-node@v4
        with:
          node-version: 22
      - run: npm ci && npm test
```

Or on runners you gave another role, such as `size-m`:

```yaml
    runs-on: [self-hosted, linux, x64, size-m]
```

```mermaid
flowchart LR
  Y["runs-on"] -->|"ubuntu-latest"| H["GitHub-hosted VM<br/>billed per minute"]
  Y -->|"[self-hosted, linux, x64, size-s]"| S["any of your Linux x64 size-s runners"]
  Y -->|"[self-hosted, linux, x64, size-m]"| F["only those runners with the size-m role"]
```

- Only `runs-on` changes. Steps stay the same.
- Your machines lack the hosted image's preinstalled tools. Keep `actions/setup-*` steps, or install toolchains once.
- Move one job first, watch it pass, then move the rest.

## 8. Security basics

A self-hosted runner runs whatever a workflow says, as the runner's OS user. Anyone who can change a workflow in the repo, or the code it runs, can run code on your machine.

```mermaid
flowchart TB
  Q1{"Is the repo private<br/>or internal?"}
  Q1 -- "no, public" --> NO["Do not attach a self-hosted runner.<br/>Use GitHub-hosted runners."]
  Q1 -- yes --> Q2{"Do you trust everyone who can push,<br/>edit workflows, or open fork PRs<br/>that run workflows?"}
  Q2 -- no --> NO
  Q2 -- yes --> Q3{"Do the repos sharing this machine<br/>trust each other?"}
  Q3 -- no --> SPLIT["One OS account per repo or trust level,<br/>or separate machines"]
  Q3 -- yes --> ACC["A dedicated runner account:<br/>no sudo, no GitHub login, no keys"]
  SPLIT --> ACC
  ACC --> Q4{"Does the dashboard use plain HTTP?"}
  Q4 -- yes --> NET["Only over an encrypted overlay<br/>(Tailscale, WireGuard)"]
  Q4 -- "no, HTTPS" --> OK["Go ahead"]
  NET --> OK
```

1. **Private or internal repos only.** A public repo cannot switch off workflows for fork pull requests; approval only adds a click before a stranger's code runs on your machine. GitHub recommends self-hosted runners only for private repos.
2. **Trust every workflow author and the code they run.** That includes code a workflow checks out from a fork. In a private repo, leave "Run workflows from fork pull requests" off unless everyone with read access is trusted.
3. **One dedicated OS account per repo or trust level.** Runners in one account can read and rewrite each other's files. Give that account no sudo, no `gh` or PAT login, no SSH keys and no other credentials: every job can read them. Do admin work (registration tokens, `gh`) from a different account or machine.
4. **Plain HTTP only over an encrypted overlay.** Agent Smith's dashboard and installer may use `http://` only on Tailscale, WireGuard or similar; otherwise use HTTPS.
5. **Keep the dashboard under its own account,** one that no CI job runs as.

More detail: [Securing runners (coming in #82)](https://github.com/agent-grid/agentsmith/issues/82), the [security model](setup.md#security-model), and the [security picture in How it works](how-it-works.md#5-security-model-in-one-picture).

## 9. Where Agent Smith fits

GitHub's runner runs the jobs. Agent Smith installs runners, keeps them alive and shows whether the fleet keeps up.

```mermaid
flowchart LR
  GH["GitHub"]
  subgraph B["build-1"]
    AG["agentsmith agent"]
    RN["runners"]
    AG -- "creates, restarts" --> RN
  end
  DS["agentsmith server<br/>dashboard"]
  RN -- "take jobs" --> GH
  AG -- "heartbeat: stats, runner state" --> DS
  DS -- "polls jobs and runners" --> GH
```

Next: [the agent runbook](agents.md) adds a machine end to end; [How Agent Smith works](how-it-works.md) has the details.
