# Connect an agent

Let an AI agent (Claude Code, Codex, an AgentGrid lead or worker) read your fleet over [MCP](https://modelcontextprotocol.io), read only, with its own token.

It can then answer "what needs attention?", "why did queue time go up today?" or "which jobs are flaky this week?", and watch the fleet by polling one tool.

- **Read only.** An agent can look at the fleet. It can never drain, revoke, rename or change anything.
- **Its own token.** An **API token** (`ask_…`), separate from your admin password and from the machines' credentials.

The examples use `https://dash.example.com` for your dashboard's address. Use your own, as it appears in your browser.

**How an agent reaches the fleet**

```mermaid
flowchart LR
  A[Agent] --> B["agentsmith mcp<br/>reads the saved token"]
  B --> C["Dashboard /mcp<br/>read only"]
```

## 🧭&nbsp;What an agent can see

| Tool | What it answers |
|---|---|
| `what_needs_attention` | Problems that are true now, most severe first: offline machines, failing runners, rising queues, high load, agents behind, full disks, a stale GitHub sync |
| `fleet_summary` | Machines and runners by state, jobs and success rate, utilization, queue p50/p95/p99, drift, drains, the GitHub sync, and jobs waiting now with why idle runners can't take them; up to 90 days, with the daily queue time from 14 days |
| `list_machines`, `get_machine` | Each machine's status, runners, CPU, memory, disk and recent jobs, with a series over 1 h, 24 h or 7 days |
| `list_repos`, `list_jobs`, `get_job` | Repos and workflows by name; jobs, filtered, with links to GitHub, and why a job landed where it did |
| `get_routing` | Where a repo's jobs can run: eligible runners per machine, and why a machine can't take a job |
| `queue_times`, `benchmarks`, `capacity` | Wait times by labels, repo, machine or hour; job speed per machine; load and headroom |
| `recent_failures`, `flaky_jobs` | What failed, whether a re-run passed, which jobs flip on the same commit, and on which machines |
| `version_drift` | Which agents are behind the dashboard |

An agent never sees a token, a password, an IP address, a file path or your GitHub identity.

## 🔑&nbsp;1. Create a token

In the dashboard: **Settings → Connect an agent → Create token**.

1. Name it after the agent or machine that will use it (`claude-laptop`).
2. Choose when it expires: 30 days, 90 days (the default) or 1 year. Every token expires.
3. Enter the admin password. It is asked again so that a signed-in browser alone cannot create a token.
4. Copy the token. **It is shown once.** Store it like a password.

On a dashboard host without a browser, use the server's command. It prints the token once, on stdout:

```sh
agentsmith server api-token create --name claude-laptop --expires 90d
```

## 📦&nbsp;2. Save the token where the agent runs

On the machine where the agent runs, install `agentsmith` (the same binary as everywhere else), then:

```sh
agentsmith mcp login https://dash.example.com
```

- Paste the token when it asks; it is not echoed. Or pipe it in: `pbpaste | agentsmith mcp login https://dash.example.com`.
- It checks the token against the dashboard, then saves it in `~/.config/agentsmith/mcp-token`, readable only by you.
- The saved token is tied to that dashboard address: `agentsmith mcp` never sends it anywhere else.

> [!WARNING]
> Prefer https. For a plain `http://` dashboard that is not on this machine, add `--allow-http`, and only on an encrypted network such as Tailscale.

For example, `agentsmith mcp login http://dash.example.com:7878 --allow-http`. The flag goes on the bridge commands below too, and on the `args` of the AgentGrid entry. The dashboard adds it for you in every command it shows for such an address.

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

**AgentGrid.** Leads load the Claude Code or Codex servers above, and so do Codex workers: nothing more to do. A Claude worker gets the server through a role's `mcpServers` in `.agent-grid/roles.json`, spawned with that role:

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

The token stays in the bridge's file, never in `roles.json`, which usually lives in your repo. If **Settings → Agents → Agent execution** is **Interactive CLI**, Claude workers ignore a role's `mcpServers`: add `"backend": "sdk"` to the role.

Then start a new session and ask, for example:

1. "What needs attention on the CI fleet?"
2. "Why did queue time go up today? Compare it with yesterday."
3. "Which jobs are flaky this week, and do they fail only on one machine?"
4. "Is the fleet big enough for 40 merges a day?"
5. "Check what needs attention every 10 minutes and tell me when something new turns critical."

To watch the fleet, an agent polls `what_needs_attention` at most once a minute. Each item has a stable `id`, so the agent can tell what is new.

### Connect over HTTP instead

Clients can also reach `https://dash.example.com/mcp` directly with the token in a header. Use this only with an https dashboard. Keep the token in the environment variable `AGENTSMITH_MCP_TOKEN`, never in the file itself:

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
> **A token in a client's environment or config file can be read by the agent's own tools**, such as a shell it runs. Every process started from the shell that exported it can read it; when you are done, `unset AGENTSMITH_MCP_TOKEN`.

The bridge keeps the token in a file the agent has no reason to open, which is why every setup above uses it first.

## 🧹&nbsp;Revoke a token

**Settings → Connect an agent → Revoke** (click twice). The token's next request is refused.

From the dashboard host: `agentsmith server api-token list`, then `agentsmith server api-token revoke tk_…`.

> [!IMPORTANT]
> **Resetting the admin password revokes every API token** (`agentsmith server passwd` says how many). Create new ones afterwards.

The card shows when each token was last used. A token created in the last day is marked **New**: if you did not create it, revoke it and reset the admin password.

## 🔖&nbsp;Names are data, not instructions

Repo, branch, workflow, job, runner and machine names come from GitHub and from your CI machines. Anyone who can push a branch or open a pull request chooses some of them.

The dashboard:

- strips control and invisible characters and shortens long names,
- keeps names out of the sentences it writes,
- marks jobs from a fork's pull request with `fork_pr`,
- tells the agent to treat these names as data.

Agent Smith's tools cannot change anything, so text written to mislead an agent cannot act through them. An agent that also has a shell or other tools may still be misled by what it reads. That boundary is your agent's: give an agent that watches the fleet only the tools it needs.

## 🚦&nbsp;Limits

- At most 20 active tokens, and 10 created an hour.
- 60 tool calls a minute per token, with bursts of 20. A call that takes more than 10 seconds stops and asks for a narrower window.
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
