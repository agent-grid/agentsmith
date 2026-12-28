# Security policy

## Reporting a vulnerability

Please report security problems privately, not in a public issue or pull request.

Use GitHub's private vulnerability reporting: open the repository's **Security** tab, choose **Report a vulnerability** and describe what you found. Only the maintainers can see the report.

Include, where you can: what the problem is, the version (`agentsmith version`) or commit, steps to reproduce, and what an attacker gains. Do not include real tokens, hostnames or other people's data; use placeholders.

You can expect an acknowledgement within a few working days. AgentSmith is a small, early project, so we cannot promise a fixed fix time. We will tell you what we decide, and credit you in the release notes if you want that.

## Supported versions

AgentSmith is v0 and moving fast. Only the latest release and `main` receive security fixes. Please reproduce on the latest release before reporting.

## What is in scope

Problems in this repository's code and release artifacts, for example:

- Authentication or session bypass on the dashboard, or a way around the `Origin` and content-type checks on state-changing requests.
- Reading or changing data a given credential should not reach: a join token, an agent credential (`asa_…`) or the dashboard session.
- Leaking a GitHub token, join token, agent credential or admin password through the API, UI, logs or files.
- Cross-site scripting or injection through attacker-influenced strings such as runner, branch, workflow or job names.
- The agent changing, stopping or removing a runner it did not create (it is meant to be observe-only for those; the only exception is the pause that a machine's owner can install, [SPEC.md §3.10](SPEC.md)).
- Making the root command `agentsmith-pause` do anything without a key from its owner's file, or anything beyond the pause of the runners listed there.
- Unsafe file permissions on files that hold credentials, or an installer or release artifact that skips its checksum check.

## What is out of scope

These are documented limits of the design (see the [security model](docs/setup.md#security-model) and [SPEC.md §4](SPEC.md)):

- A self-hosted runner runs whatever a workflow tells it to, as the runner's OS user. Attaching runners to public repositories that run pull requests from forks is unsupported, except as the hardened setup in [Using self-hosted runners on a public repo](docs/public-repos.md), which still carries the residual risk it describes.
- Anything that needs an attacker who already controls the OS account that runs the dashboard or the agent.
- Exposing the dashboard to an untrusted network or serving it over plain HTTP outside an encrypted private network, against the documentation.
- The installer and `/dl/*` trust the same channel as the dashboard that serves them.
- Findings in third-party dependencies with no demonstrated impact on AgentSmith. Report those upstream.
- Denial of service from someone who already holds a valid admin session.

If you are unsure whether something is in scope, report it anyway.
