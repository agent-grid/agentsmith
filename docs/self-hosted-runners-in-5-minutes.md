# Self-hosted runners in 5 minutes

GitHub Actions on your own machines, explained in diagrams. Read the pictures; the text only fills gaps.

<p class="demo-video" align="center">
  <a href="https://youtu.be/e0W4xRaoQG8" aria-label="▶ Watch the demo (5 min)"><img src="images/demo-video.jpg" width="640" height="360" alt="Agent Smith demo video (YouTube)"><br><span>▶ Watch the demo (5 min)</span></a>
</p>

**From nothing to a running job**

```mermaid
flowchart LR
  S["1. Install the dashboard"] --> J["2. Join a machine"] --> R["3. Add a runner"] --> W["4. Jobs that ask for<br/>its labels run on it"]
```

The commands are in [Full setup](setup.md). This page is the why.

Placeholders: machines `build-1` and `mac-1`, repos `acme/web` and `acme/api`.

## 🏃&nbsp;1. What a runner is

A runner is GitHub's own program (`actions/runner`) on a machine. It asks GitHub for work, runs one job at a time, and reports back.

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

- **Outbound only.** The machine needs no open port.
- **One job at a time.** Want 4 parallel jobs? Run 4 runners.
- **GitHub-hosted is the same program** on a throwaway VM, billed per minute.

## 🔖&nbsp;2. Labels and `runs-on`

A job's `runs-on` lists labels. The job goes to an idle runner that has **all** of them.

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

| Label | Values | Added by |
|---|---|---|
| Self-hosted | `self-hosted` | GitHub |
| OS | `linux`, `macOS`, `windows` | GitHub |
| Architecture | `x64`, `ARM`, `ARM64` | GitHub |
| Role | `ci`, or your pick (`--labels size-m`) | Agent Smith |

- **Runner names** say what they are: `<os>-<arch>-<n>`, such as `linux-arm64-3`.
- **Ask for a platform and a role:** `runs-on: [self-hosted, Linux, ARM64, size-s]`.
- **Never** name a label after a machine or a repo.
- **No match online?** The job waits up to 24 hours, then fails.

> [!WARNING]
> **Always include the role.** `[self-hosted, Linux, ARM64]` alone also matches a release runner of that platform.
>
> **The role protects one way only.** A job asking for it can't land on runners without it. A job asking for less, such as `[self-hosted, linux]`, can still land on these runners. Only what a job asks for, plus repo scope, keeps it off them.

## 🏢&nbsp;3. Repo runners and org runners

A runner is registered at one level. Only workflows at that level can use it.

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
| Used by | That one repo | Every repo in the org, or those its runner group allows |
| Registered by | Repo admins | Org owners |
| Good for | Isolating one repo's jobs | A shared pool |
| In Agent Smith v0 | Yes: `agentsmith runner add --repo acme/web` | Not yet (on the roadmap) |

## 💻&nbsp;4. Several repos on one machine

A repo runner serves one repo. Two repos on one machine means one runner per repo.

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

- **Parallel jobs:** two runners for `acme/web` run two of its jobs at once.
- **Sizing:** a runner that compiles wants at least one core and a few GB of RAM to itself.
- **Agent Smith:** one agent per OS account. Run `agentsmith join` and `agentsmith runner add` as each account.

> [!WARNING]
> Repos with different trust levels go under different OS accounts. Runners in one account can read and change each other's files.

## 🔑&nbsp;5. Registration tokens

Registering a runner takes a short-lived **registration token**. After that the runner has its own credentials, and the token is useless.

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
| PAT or `gh` login | You | Weeks to months | Minting registration tokens (needs repo `Administration: write`) |
| Registration token | GitHub, on request | 1 hour | Registering one or more runners |
| Removal token | GitHub, on request | 1 hour | Unregistering a runner cleanly |
| Runner credentials | GitHub, at registration | Until the runner is removed | The runner's own long polls |

> [!CAUTION]
> All four are secrets. Pass them on stdin or from a `0600` file, never on the command line: there they land in shell history and process lists.

## 🔄&nbsp;6. Persistent and ephemeral runners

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
| Left between jobs | Work-directory files, caches, background processes | Nothing, if the machine or VM is wiped too |
| Speed | Fast: warm caches, no setup | Slower: a fresh start each time, unless you pre-warm images |
| Needs | Nothing extra | Something to make new runners on demand |
| In Agent Smith v0 | Yes | Not yet (on the roadmap) |

> [!WARNING]
> On a persistent runner, one job can see what the previous job left. Fine for private repos where everyone who can push is trusted, and only there.

## 📝&nbsp;7. Before and after: the workflow YAML

**Before:** a GitHub-hosted runner, billed per minute.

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

**After:** your own Linux x64 runners, with `size-s` as their role.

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

Or runners you gave another role, such as `size-m`:

```yaml
    runs-on: [self-hosted, linux, x64, size-m]
```

```mermaid
flowchart LR
  Y["runs-on"] -->|"ubuntu-latest"| H["GitHub-hosted VM<br/>billed per minute"]
  Y -->|"[self-hosted, linux, x64, size-s]"| S["any of your Linux x64 size-s runners"]
  Y -->|"[self-hosted, linux, x64, size-m]"| F["only those runners with the size-m role"]
```

- **Only `runs-on` changes.** Steps stay the same.
- **Tools:** your machines lack the hosted image's preinstalled tools. Keep the `actions/setup-*` steps, or install toolchains once.
- **Move one job first.** Watch it pass, then move the rest.

## 🔒&nbsp;8. Security basics

> [!CAUTION]
> A runner runs whatever a workflow says, as the runner's OS user. Anyone who can change a workflow in the repo, or the code it runs, can run code on your machine.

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

1. **Private or internal repos only.** A public repo cannot switch off workflows for fork pull requests. Approval only adds a click before a stranger's code runs on your machine. GitHub recommends self-hosted runners only for private repos.
2. **Trust every workflow author and the code they run,** including code checked out from a fork. In a private repo, leave "Run workflows from fork pull requests" off unless everyone with read access is trusted.
3. **One dedicated OS account per repo or trust level.** Give it no sudo, no `gh` or PAT login, no SSH keys, no other credentials: every job can read them. Do admin work (registration tokens, `gh`) from another account or machine.
4. **Plain HTTP only over an encrypted overlay.** The dashboard and installer may use `http://` only on Tailscale, WireGuard or similar. Otherwise use HTTPS.
5. **Keep the dashboard under its own account,** one that no CI job runs as.

More: [Securing runners (coming in #82)](https://github.com/agent-grid/agentsmith/issues/82), the [security model](setup.md#security-model), the [security picture](how-it-works.md#5-security-model-in-one-picture).

## 🧭&nbsp;9. Where Agent Smith fits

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

**Next:** [the agent runbook](agents.md) adds a machine end to end. [How Agent Smith works](how-it-works.md) has the details.
