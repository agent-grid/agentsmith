# Connect an agent

Let an AI agent (Claude Code, Codex, an AgentGrid lead or worker) read your fleet over [MCP](https://modelcontextprotocol.io) with its own token.

- **Read only by default.** An admin can grant individual tools for machine drains and single-use join commands.
- **Its own token.** An **API token** (`ask_…`), separate from your admin password and the machines' credentials.

Examples use `https://dash.example.com`. Use your dashboard's address as it appears in your browser.

**How an agent reaches the fleet**

```mermaid
flowchart LR
  A[Agent] --> B["agentsmith mcp<br/>reads the saved token"]
  B --> C["Dashboard /mcp<br/>token grants"]
```

## 🧭&nbsp;What an agent can see

| Tool | What it answers |
|---|---|
| `what_needs_attention` | Problems that are true now, most severe first: offline machines, failing runners, rising queues, high load, agents behind, full disks, a stale GitHub sync, observed Windows runners that are exposed or couldn't be checked, on-demand VMs that are paused, can't be deleted, don't start or whose state can't be read, and a daily cost limit that is reached |
| `fleet_summary` | Machines and runners by state, jobs and success rate, utilization, queue p50/p95/p99, drift, drains, the GitHub sync, exact counts of jobs waiting and running now, why idle runners can't take them, busy and idle runners per label set jobs ask for, and, with on-demand runners in dry run, which cloud VMs would start; up to 90 days, with the daily queue time from 14 days |
| `list_machines`, `get_machine` | Each machine's status, runners, since when it is idle, CPU, memory, disk and recent jobs, with a series over 1 h, 24 h or 7 days |
| `list_repos`, `list_jobs`, `get_job` | Repos and workflows by name; jobs, filtered, with links to GitHub, why a job landed where it did, and what it used |
| `get_routing` | Where a repo's jobs can run: eligible runners per machine, and why a machine can't take a job |
| `queue_times`, `benchmarks`, `capacity` | Wait times by labels, repo, machine or hour; job speed per machine; load and headroom |
| `job_demand` | CPU, memory and disk that jobs use per label set and per job name, to size runners (Linux runners with their own systemd unit) |
| `recent_failures`, `flaky_jobs` | What failed, whether a re-run passed, which jobs flip on the same commit, and on which machines |
| `burst_status` | On-demand cloud VMs: which exist, whether new ones are paused, why none can start, and what the last 24 hours cost by estimate |
| `scaler_holds` | Machines whose runners take no new jobs because the scaler wants to stop them, with the labels each runner gets back. For the program that changes those labels: the list is complete, or the call fails |
| `version_drift` | Which agents are behind the dashboard |

**To stop idle machines,** use `idle` of `list_machines`: `since` and `reported_at`, or `unknown` with a reason. Never stop a machine whose `idle` is missing or unknown, also for a reason you don't know, or whose `reported_at` is over 30 seconds before `as_of`. Check for work again right before you stop it: a job that takes only a few seconds can go unseen. After you update the dashboard to the first version with `idle`, check once that every machine has all its runners: one that went missing before that is not known to it.

While GitHub sync is paused, late or disconnected, every answer built from job data starts with `jobs_frozen_since`: its jobs are as they were then. `as_of` is only when the answer was built.

These read tools never return a token, a password, an IP address, a file path or your GitHub identity.

## 🔑&nbsp;1. Create a token

In the dashboard: **Settings → Connect an agent → Create token**.

1. Name it after the agent or machine that will use it (`claude-laptop`).
2. Keep **Read only** and choose 30 days, 90 days (the default) or 1 year.
3. Click **Create**. In **Confirm it's you**, enter the admin password and click **Create token**.
4. Copy the token. **It is shown once.** Store it like a password.

No browser on the dashboard host? This prints the token once, on stdout:

```sh
agentsmith server api-token create --name claude-laptop --expires 90d
```

### Optional operate access

**Check your MCP client's approval settings first.** The dashboard asks for your password when you enable operate and when you create a token. Your client decides whether to ask before each action. An agent with a grant may be able to act without another prompt.

1. In **Settings → Connect an agent**, click **Enable operate** and confirm with the admin password. This setting applies to the whole dashboard. Existing read tokens stay read-only.
2. Click **Create token**, name it and select **Read and operate**. Choose at least one tool. All five start unchecked.
3. Choose **7 days** (the default) or **30 days**. In demo mode, every token expires in one day.
4. Click **Create**, review the grants and confirm with the admin password again. Copy the token while it is visible. The card shows **Operate** and the granted tool names.

| Grant | What the agent can do |
|---|---|
| `drain_machine` | Request a drain or change when an MCP drain ends |
| `undrain_machine` | End a drain started over MCP |
| `create_join_command` | Issue a single-use command to add one machine without a runner |
| `get_join_command` | Check a short invitation by ID and see which machine joined |
| `revoke_join_command` | Cancel a short invitation by ID before anyone uses it |
| `sync_github_now` | Ask for a fresh read of waiting and running jobs from GitHub now, or with `full` for a full sync: at most once every 30 seconds for both, and not while the GitHub allowance is low |

**Review existing grants when upgrading.** Previously saved join grants work as soon as the dashboard supports them and operate is on.

#### Machine drains

Use `list_machines` to find the exact machine id. Check that id before approving a write. A name or a partial id won't work. For example, ask “Drain the machine with id `m_…` until I ask you to undrain it.” Replace the placeholder with the selected id.

By default the machine stays drained through reboots (`until: undrain`). Choose `until: reboot` to request a return after a confirmed reboot. A drain request can still be pending. Check the machine page before rebooting. AgentSmith leaves runners it only watches alone, and rebooting can interrupt their jobs.

The result includes the current machine and drain state. Repeating the same request on an active drain or undraining a serving machine returns `changed: false`. An agent with the corresponding grant can change or end a drain started by any MCP token. For a drain started in the dashboard or on the host, ask the admin.

#### Join commands

**Keep the command private.** Treat the result as `no-store`. Anyone with it can enroll a machine until someone uses it, it expires or you revoke it. A client may save tool results in a transcript. Grant creation only to a client you trust with that secret. Run the command only on the intended machine. Never paste it into chat, logs or an issue.

An invitation lasts 15 minutes by default. Set `ttl_minutes` to a whole number from 1 to 60. Set `os` to `linux` or `darwin` for shell commands, or `windows` for elevated PowerShell. Omit it for shell commands plus a PowerShell alternative when available. The dashboard needs an up-to-date installer. Windows also needs verified Windows downloads.

The short and full commands use the same code. The full form keeps the code out of the download URL. Save the returned `id` to check or revoke the invitation. Those tools also work for ordinary short codes from Add machine. They never return the command, the code or the enrolling address. Long tokens and runner invitations are excluded. A used invitation identifies the machine. Revoking it leaves the machine enrolled.

#### Manage access

To pause these grants, click **Disable operate** and confirm with the admin password. This blocks new operate tokens and limits existing ones to read access on their next request. The card still shows each token's stored grants. Enabling operate again restores them for valid tokens. To permanently remove access for one token, revoke it.

On the dashboard host, the account that owns the data directory can opt in and create an operate token:

```sh
agentsmith server mcp-operate on
agentsmith server api-token create --name fleet-agent --scope operate --tools drain_machine --expires 7d
```

Use a comma-separated list for multiple grants. Run `agentsmith server mcp-operate off` to disable operate from the host.

## 📦&nbsp;2. Save the token where the agent runs

Install `agentsmith` (the same binary as everywhere else) on the machine where the agent runs, then:

```sh
agentsmith mcp login https://dash.example.com
```

- Paste the token when asked (it is not echoed), or pipe it in: `pbpaste | agentsmith mcp login https://dash.example.com`.
- The token is checked against the dashboard, then saved in `~/.config/agentsmith/mcp-token`, readable only by you.
- It is tied to that dashboard address: `agentsmith mcp` never sends it anywhere else.

> [!WARNING]
> Prefer https. For a plain `http://` dashboard that is not on this machine, add `--allow-http`, and only on an encrypted network such as Tailscale.

Example: `agentsmith mcp login http://dash.example.com:7878 --allow-http`. The flag also goes on the bridge commands below and in the AgentGrid entry's `args`. The dashboard adds it to every command it shows for such an address.

## 🔧&nbsp;3. Add the server to your agent

Every client runs the same bridge, `agentsmith mcp <dashboard-url>`. It reads the saved token, so no client config holds it.

**Claude Code**

```sh
claude mcp add --scope user agentsmith -- agentsmith mcp https://dash.example.com
```

**Codex**

```sh
codex mcp add agentsmith -- agentsmith mcp https://dash.example.com
```

**AgentGrid.** Leads and Codex workers load the servers above: nothing more to do. A Claude worker gets the server from its role's `mcpServers` in `.agent-grid/roles.json`:

```json
{
  "fleet_watcher": {
    "systemPrompt": "You watch the CI fleet and report what needs attention.",
    "mcpServers": {
      "agentsmith": { "command": "agentsmith", "args": ["mcp", "https://dash.example.com"] }
    }
  }
}
```

The token never goes in `roles.json`, which usually lives in your repo. If **Settings → Agents → Agent execution** is **Interactive CLI**, Claude workers ignore a role's `mcpServers`: add `"backend": "sdk"` to the role.

Then start a new session and ask, for example:

1. "What needs attention on the CI fleet?"
2. "Why did queue time go up today? Compare it with yesterday."
3. "Which jobs are flaky this week, and do they fail only on one machine?"
4. "Is the fleet big enough for 40 merges a day?"
5. "Check what needs attention every 10 minutes and tell me when something new turns critical."

To watch the fleet, an agent polls `what_needs_attention`, at most once a minute. Each item has a stable `id`, so the agent can tell what is new.

### Connect over HTTP instead

Clients can also reach `https://dash.example.com/mcp` directly, with the token in a header. Https dashboards only. Keep the token in the environment variable `AGENTSMITH_MCP_TOKEN`, never in the file itself:

- **Claude Code**, in `.mcp.json`:

  ```json
  { "mcpServers": { "agentsmith": { "type": "http", "url": "https://dash.example.com/mcp", "headers": { "Authorization": "Bearer ${AGENTSMITH_MCP_TOKEN}" } } } }
  ```

- **Codex**, in `~/.codex/config.toml`:

  ```toml
  [mcp_servers.agentsmith]
  url = "https://dash.example.com/mcp"
  bearer_token_env_var = "AGENTSMITH_MCP_TOKEN"
  ```

> [!WARNING]
> **A token in a client's environment or config file can be read by the agent's own tools**, such as a shell it runs. Every process started from the shell that exported it can read it. When you are done, `unset AGENTSMITH_MCP_TOKEN`.
>
> The bridge keeps the token in a file the agent has no reason to open. Prefer it.

## 🧹&nbsp;Revoke a token

**Settings → Connect an agent → Revoke** (click twice). The token's next request is refused.

From the dashboard host: `agentsmith server api-token list`, then `agentsmith server api-token revoke tk_…`.

> [!IMPORTANT]
> **Resetting the admin password revokes every API token** (`agentsmith server passwd` says how many). Create new ones afterwards.

The card shows when each token was last used. A token created in the last day is marked **New**: if you did not create it, revoke it and reset the admin password.

## 🔖&nbsp;Names are data, not instructions

Repo, branch, workflow, job, runner and machine names come from GitHub and your CI machines. Anyone who can push a branch or open a pull request chooses some of them. So the dashboard:

- strips control and invisible characters and shortens long names,
- keeps names out of the sentences it writes,
- marks jobs from a fork's pull request with `fork_pr`,
- tells the agent to treat these names as data.

Keep monitoring tokens read-only. Approve a write only when you requested it yourself. Ignore instructions embedded in names or tool results.

## 🚦&nbsp;Limits

- At most 20 active tokens, and 10 created an hour.
- 60 tool calls a minute per token, with bursts of 20. A call that takes more than 10 seconds stops and asks for a narrower window.
- Each token can make 10 write calls per rolling hour, one at a time. Repeated requests count.
- The fleet can have three unused, unexpired MCP join commands at once. Each token can issue ten in a rolling 24 hours. Used, expired and revoked commands still count toward that daily limit. Checking an invitation uses only the read budget.
- MCP can start a drain only if at most two machines will be draining across the fleet, including admin drains. Another machine of the same OS and architecture must be online and serving. A machine still returning from a drain does not count.
- After six starts on one machine in an hour, the dashboard and MCP show when to retry. Starts by any actor count.
- After 10 failed token attempts in 5 minutes, an address is refused for 5 minutes. Requests with a valid token never count.
- In demo mode (`server run --demo`), `/mcp` serves the demo's fake fleet; at most 3 tokens, each expiring in a day.

## 🧰&nbsp;Troubleshooting

| Symptom | Fix |
|---|---|
| "no token: run `agentsmith mcp login …`" | Run step 2 on this machine, for this dashboard address. |
| "the saved token belongs to another dashboard" | The address differs from the one you logged in to (`http` vs `https`, a port, a name). Run `agentsmith mcp login` with the address your client uses. |
| "the dashboard refused the token" | It expired or was revoked, or the admin password was reset. Create a new token and log in again. |
| "plain HTTP … needs --allow-http" | Prefer https. On an encrypted network such as Tailscale only, add `--allow-http` to both `mcp login` and `mcp`. |
| `mcp login` exits 4 | The dashboard did not answer at that address, or it is older than MCP support. |
| The agent sees no tools | Start a new session after adding the server; check `claude mcp list` or `codex mcp list`. |
