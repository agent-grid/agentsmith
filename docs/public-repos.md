# Using self-hosted runners on a public repo

How to point self-hosted runners at a **public** repository without letting a stranger's code onto them. This is what we did to open-source Agent Smith itself on a shared runner pool, written so you can repeat it.

Placeholders: `ORG` (your organization), `REPO` (the public repository), `GROUP_ID` (the numeric id of the shared runner group), `acme/web` (an example private repo that shares the pool).

**Agent Smith's default is private or internal repositories only.** The dashboard refuses to add managed runners to a public repo (the API answers `409 public_repo`; see [setup](setup.md#security-model)). This page is for when you deliberately attach runners to a public repo anyway, as the agentsmith repo does for its own CI. On a public repo, runners are attached by hand (`agentsmith runner add`, [agents runbook step 5](agents.md#5-add-a-runner)) or come from an org runner group that already allows public repos.

Three controls are required, and this page covers all three:

1. A **fork guard** (`if:`) on every self-hosted job ([3.1](#31-the-same-repo-fork-guard-on-every-self-hosted-job)).
2. **Approval for all outside contributors.** GitHub's default covers only first-time contributors ([2.2](#22-fork-pull-request-approval-all-external-contributors)).
3. **Never approving a fork's run** ([4](#4-the-maintainer-habit)).

**If you can, run a public repo's CI on GitHub-hosted runners.** Everything below is the hardening for putting it on self-hosted runners anyway, and it still leaves a [residual risk](#6-residual-risk-and-roadmap). Agent Smith's default advice stays "private repositories only" ([setup](setup.md#security-model), [SECURITY.md](../SECURITY.md)); this page describes the deliberate exception.

1. [Trust model first](#1-trust-model-first)
2. [GitHub settings](#2-github-settings)
3. [Workflow rules](#3-workflow-rules)
4. [The maintainer habit](#4-the-maintainer-habit)
5. [Optional extra lock: a workflow allowlist](#5-optional-extra-lock-a-workflow-allowlist)
6. [Residual risk and roadmap](#6-residual-risk-and-roadmap)

Setup order matters. Some settings can only be applied once the repo is public, so each one below says when it works. The order we used is in [the checklist at the end](#checklist-in-order).

---

## 1. Trust model first

Agent Smith runners run on the host, for trusted code. A job runs directly on the machine, with no VM, sandbox or container. That is deliberate: caches and toolchains stay warm between jobs, and jobs run without a VM layer.

The trade-off is isolation, which is why public repos need guardrails:

- **No sandbox.** A job is a normal process on the host.
- **Runners persist.** Files, caches, background processes and containers survive from one job to the next. That is what keeps caches warm, and it means a bad job's leftovers reach the next one.
- **Jobs share the agent's OS account.** A job can read and change anything that account can, including sibling runners and the agent's credential file (SPEC §4). Per-account separation is [#198](https://github.com/agent-grid/agentsmith/issues/198); fresh runners per job are [#316](https://github.com/agent-grid/agentsmith/issues/316). Neither is built.

So a stranger's code must **never** reach these machines. On a shared pool they may also build your private repos, so one bad run is not limited to the public repo.

On a public repo anyone can fork it and open a pull request, and a fork's pull request runs the workflow files **from the fork**. That is why most of this page is GitHub settings, not YAML: the YAML is the attacker's to edit.

## 2. GitHub settings

Each setting: what it does, the `gh` command, and where it is in the UI. Commands are copy-paste with placeholders. Calls that change settings (`PUT`, `PATCH`, `POST`) need admin rights on the repo or org.

### 2.1 Runner group: "Allow public repositories"

Runner groups refuse public repos by default. Allow it **only** on the group the public repo's CI uses, and keep it off on every other group the repo can reach (Default included, and any group with a test machine or a release runner).

```sh
# Find the group id.
gh api orgs/ORG/actions/runner-groups --jq '.runner_groups[] | {id, name, allows_public_repositories, restricted_to_workflows, visibility}'

# Allow public repos on the shared CI group.
gh api -X PATCH orgs/ORG/actions/runner-groups/GROUP_ID -F allows_public_repositories=true
```

UI: **Organization → Settings → Actions → Runner groups → the group → Allow public repositories**.

- Do this **after** the repo is public and after 2.2. Until fork approval is set, a public repo can queue fork runs on the group.
- If the group has a workflow allowlist (section 5), read its `selected_workflows` first and check it afterwards. In our rollout the PATCH cleared the list and we had to restore it.
- Also check that **no repository-level runners** are registered on the public repo (**Repo → Settings → Actions → Runners**). Those sit outside every runner group.

### 2.2 Fork pull request approval: all external contributors

This is the one setting that holds back a fork's workflow run. Set it at the **organization and the repo**.

```sh
# Organization.
gh api -X PUT orgs/ORG/actions/permissions/fork-pr-contributor-approval -f approval_policy=all_external_contributors
gh api orgs/ORG/actions/permissions/fork-pr-contributor-approval

# Repository.
gh api -X PUT repos/ORG/REPO/actions/permissions/fork-pr-contributor-approval -f approval_policy=all_external_contributors
gh api repos/ORG/REPO/actions/permissions/fork-pr-contributor-approval
```

UI: **Settings → Actions → General → Fork pull request workflows from outside collaborators → Require approval for all external contributors** (on the repo, and under the organization's own **Settings → Actions → General**).

- `approval_policy` is one of `first_time_contributors_new_to_github`, `first_time_contributors`, `all_external_contributors`. Only the last one is acceptable here; the other two let a repeat contributor's fork run start unapproved.
- **In our rollout the repo-level call returned `422` ("not allowed for private repositories") while the repo was private.** Set the org level before, and the repo level **immediately after going public**. Read it back to confirm.
- A public repo can't turn fork workflows off. Every fork pull request queues its workflows, and only this approval policy holds them.

### 2.3 Workflow token: read-only, can't approve pull requests

```sh
# Repository.
gh api -X PUT repos/ORG/REPO/actions/permissions/workflow -f default_workflow_permissions=read -F can_approve_pull_request_reviews=false
# Organization.
gh api -X PUT orgs/ORG/actions/permissions/workflow -f default_workflow_permissions=read -F can_approve_pull_request_reviews=false
# Read back.
gh api repos/ORG/REPO/actions/permissions/workflow
```

UI: **Settings → Actions → General → Workflow permissions → Read repository contents and packages permissions**, with **Allow GitHub Actions to create and approve pull requests** unticked.

Workflows then ask for more per job with `permissions:` (section 3).

### 2.4 Private vulnerability reporting, secret scanning, push protection

```sh
# Private vulnerability reporting (read: GET returns {"enabled": true|false}; in our rollout it returned 404 while the repo was private).
gh api -X PUT repos/ORG/REPO/private-vulnerability-reporting
gh api repos/ORG/REPO/private-vulnerability-reporting

# Secret scanning and push protection.
gh api -X PATCH repos/ORG/REPO --input - <<'EOF'
{"security_and_analysis":{"secret_scanning":{"status":"enabled"},"secret_scanning_push_protection":{"status":"enabled"}}}
EOF

# Dependabot alerts.
gh api -X PUT repos/ORG/REPO/vulnerability-alerts
```

UI: **Settings → Advanced Security** (named **Code security** on some plans): **Private vulnerability reporting**, **Secret Protection** (secret scanning and push protection), **Dependabot alerts**.

- On a private repo these depend on your plan, so **turn them on right after the repo goes public**, where they are available for free.
- Private vulnerability reporting is what [SECURITY.md](../SECURITY.md) tells reporters to use, so it has to be on before you announce anything.
- Also run a secret scan over the **whole history**, every branch and pull request ref, before flipping: a public repo publishes all of it.

### 2.5 A ruleset for `main`

Require a pull request, require the CI checks, keep history linear and squash only.

```sh
gh api -X POST repos/ORG/REPO/rulesets --input - <<'EOF'
{
  "name": "main",
  "target": "branch",
  "enforcement": "active",
  "conditions": {"ref_name": {"include": ["~DEFAULT_BRANCH"], "exclude": []}},
  "bypass_actors": [{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "always"}],
  "rules": [
    {"type": "deletion"},
    {"type": "non_fast_forward"},
    {"type": "required_linear_history"},
    {"type": "pull_request", "parameters": {
      "required_approving_review_count": 0,
      "dismiss_stale_reviews_on_push": false,
      "require_code_owner_review": false,
      "require_last_push_approval": false,
      "required_review_thread_resolution": false,
      "allowed_merge_methods": ["squash"]}},
    {"type": "required_status_checks", "parameters": {
      "strict_required_status_checks_policy": false,
      "required_status_checks": [{"context": "test"}, {"context": "policy"}]}}
  ]
}
EOF

# Squash only at the repo level too.
gh api -X PATCH repos/ORG/REPO -F allow_squash_merge=true -F allow_merge_commit=false -F allow_rebase_merge=false
```

UI: **Settings → Rules → Rulesets → New ruleset → New branch ruleset**, target the default branch.

- `context` is the **job name** of the check (`test`, `policy` in Agent Smith's `ci.yml`). Use the names your own checks report.
- `actor_id: 5` is the built-in **Admin** repository role; drop `bypass_actors` if you want no bypass at all. Your review count is yours to choose (we use 0 for a small team and rely on the checks).
- Rulesets are available on public repos on every plan; on private repos they depend on your plan, so this is another one to set after the flip.
- Optionally lock any branch your CI reads workflow files from with a second ruleset, so nobody can swap them after review.

### 2.6 A ruleset for `v*` tags (admins only)

A tag push starts the release workflow, so who may create a `v*` tag decides who can publish.

```sh
gh api -X POST repos/ORG/REPO/rulesets --input - <<'EOF'
{
  "name": "release tags v* admins only",
  "target": "tag",
  "enforcement": "active",
  "conditions": {"ref_name": {"include": ["refs/tags/v*"], "exclude": []}},
  "bypass_actors": [{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "always"}],
  "rules": [{"type": "creation"}, {"type": "update"}, {"type": "deletion"}, {"type": "non_fast_forward"}]
}
EOF
```

UI: **Settings → Rules → Rulesets → New ruleset → New tag ruleset**, target `v*`, restrict creations, updates and deletions, and add **Admin** to the bypass list.

This is the real boundary for "who can release". The `tag is on main` step in `release.yml` is a safety net against a mistaken tag, not a defence: a tag push runs the workflow file from the tagged commit, and a hostile tagger could drop that step.

### 2.7 A `release` environment: required reviewer, deployment policy

Put publishing secrets behind an environment, so a job gets them only after a named person approves and only from allowed refs.

```sh
# USER_ID: gh api users/LOGIN --jq .id
gh api -X PUT repos/ORG/REPO/environments/release --input - <<'EOF'
{"reviewers":[{"type":"User","id":USER_ID}],"prevent_self_review":false,"deployment_branch_policy":{"protected_branches":false,"custom_branch_policies":true}}
EOF
gh api -X POST repos/ORG/REPO/environments/release/deployment-branch-policies -f name=main -f type=branch
gh api -X POST repos/ORG/REPO/environments/release/deployment-branch-policies -f name='v*' -f type=tag

# Read back.
gh api repos/ORG/REPO/environments/release --jq '{protection_rules,deployment_branch_policy}'
```

UI: **Settings → Environments → New environment → `release`**: tick **Required reviewers**, and under **Deployment branches and tags** choose **Selected branches and tags**, then add `main` (branch) and `v*` (tag).

- Required reviewers on an environment may need the repo to be **public**, depending on your plan (on a private repo they need a paid plan). That is why this step comes after the flip.
- `prevent_self_review: false` is right when the only reviewer is also the person who pushes the tags; with a second maintainer, set it `true`.
- Secrets go in with `gh secret set NAME --env release -R ORG/REPO`, and the job that needs one gets `environment: release`. Agent Smith has none yet: its workflows use only the built-in `GITHUB_TOKEN`.

## 3. Workflow rules

Settings are the boundary. These rules keep honest workflows from widening it, and Agent Smith's `policy` job enforces the first two on every change (`scripts/check-workflows-outsiders.sh`, with tests).

### 3.1 The same-repo fork guard on every self-hosted job

Every job that can land on a self-hosted runner carries this job-level `if:`, exactly:

```yaml
jobs:
  test:
    if: ${{ github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository }}
    runs-on:
      group: self-hosted-ci
      labels: [general-ci, linux]
```

- `push`, `workflow_dispatch` and `schedule` run as usual. A pull request runs only when its head repo is **this** repo.
- Only someone with write access can push a branch here, so a same-repo head proves an insider; a stranger's pull request always comes from a fork. Dependabot's pull requests come from a branch here too.
- We don't use `author_association`: GitHub reports an org member with private membership as `CONTRIBUTOR`, which skipped the owner's own pull requests.
- Put it on **every** job, whatever its `runs-on` (labels, a group, an expression), reusable-workflow calls included. Agent Smith's check refuses a job without exactly this string.
- A skipped job never asks for a runner, so it doesn't queue.

This is **defence in depth, not the boundary.** See section 4.

### 3.2 Triggers: no `pull_request_target`, `workflow_run` or `issue_comment`

- `pull_request_target`, `workflow_run` and `issue_comment` run in the context of your repo (with its secrets and a write token) but can be fired by outsiders. Don't use them on a repo whose jobs reach self-hosted runners. Agent Smith refuses every trigger outside its allowlist, `pull_request_review` and `workflow_call` included, to keep the rule simple.
- Agent Smith's Policy job keeps a **trigger allowlist**: only `push`, `pull_request`, `workflow_dispatch` and `schedule`. Anything else, `workflow_call` included, fails the check. A reusable workflow (`uses:` in a job) is refused by the sibling check `check-workflows-selfhosted.sh`.

### 3.3 Least privilege, pinned actions, no stored credentials

```yaml
permissions:
  contents: read          # top of every workflow; raise per job, never globally

steps:
  - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
    with:
      persist-credentials: false
```

- Minimal `permissions:` at the top of each workflow. Only the job that publishes gets `contents: write`.
- Pin every `uses:` to a **full commit SHA** with the version in a comment. To make GitHub enforce it, set **`sha_pinning_required`** on the org's Actions permissions, but first check every workflow in the org already pins, or its CI breaks:
  `gh api -X PUT orgs/ORG/actions/permissions -f enabled_repositories=all -f allowed_actions=all -F sha_pinning_required=true`
  This call sets all three fields: read `orgs/ORG/actions/permissions` first and send the values your org already uses for `enabled_repositories` and `allowed_actions`.
- `persist-credentials: false` on `actions/checkout`, so the git token isn't left in `.git/config` for a later step or the next job on a persistent runner.

### 3.4 Release builds on fresh GitHub-hosted VMs

`release.yml` runs every job on `ubuntu-latest`, never on a self-hosted runner. Each job gets a fresh VM, so nothing a pull request or branch job left on a persistent runner can reach a release. `check-workflows-selfhosted.sh` allows GitHub-hosted runners in that file only, and refuses them anywhere else (that part is a cost rule, not a security one). Release jobs also carry the fork guard from 3.1.

## 4. The maintainer habit

**Never click "Approve and run" on a fork pull request.** A fork can edit its own copy of the workflow file, drop the `if:` guard and name any runner group or label the repo can reach. Once you approve, that edited workflow runs on your persistent machines, guard or no guard. Only the approval setting (2.2) stands between the fork and the runners, so the habit matters as much as the setting.

To get CI on an outside contribution:

1. **Read the whole diff**, including `.github/`, build files, `go.mod`, scripts and test data. Anything the build compiles or runs counts, not just what looks like code.
2. **Push the commits to a branch in your repo**, keeping the author's commits, and open a pull request from it:

   ```sh
   gh pr checkout FORK_PR_NUMBER -R ORG/REPO -b outside/FORK_PR_NUMBER
   git push origin outside/FORK_PR_NUMBER
   gh pr create -R ORG/REPO --head outside/FORK_PR_NUMBER --title "..." --body "Re-push of #FORK_PR_NUMBER after review"
   ```

   CI now runs as your code, from a same-repo branch, under the normal guard. Close the original with a link.
3. If a fork run is **ever approved by mistake**, cancel it at once (`gh run cancel RUN_ID -R ORG/REPO`, or **Actions → the run → Cancel workflow**). A job may have started before the cancel landed: treat any runner that took one as compromised. Drain it, rotate the credentials on it and rebuild it.

An unapproved fork pull request just keeps **pending checks** ("Waiting for approval"). Nothing runs, and a required check stays pending, so the pull request can't merge until you re-push it. Tell contributors this in your CONTRIBUTING; see Agent Smith's [for maintainers](../CONTRIBUTING.md#for-maintainers) section for wording.

## 5. Optional extra lock: a workflow allowlist

A runner group can accept only named workflows. Even a fork's edited workflow then can't use the group unless the file at that ref is on the list.

```sh
# Read what is there first.
gh api orgs/ORG/actions/runner-groups/GROUP_ID --jq '{restricted_to_workflows, selected_workflows}'

# Turn it on (selected_workflows is ignored unless restricted_to_workflows is true).
gh api -X PATCH orgs/ORG/actions/runner-groups/GROUP_ID --input - <<'EOF'
{"restricted_to_workflows": true,
 "selected_workflows": ["ORG/REPO/.github/workflows/ci.yml@COMMIT_SHA"]}
EOF
```

UI: **Organization → Settings → Actions → Runner groups → the group → Workflow access → Selected workflows**.

Each entry is `OWNER/REPO/.github/workflows/FILE@REF`, and GitHub requires a ref, tag or full SHA.

**When it's practical**

- A few workflow files, called from a small number of repos.
- Entries pinned to a **commit SHA** and changed rarely. Keep that commit reachable from a branch, so it isn't garbage-collected.
- A group that serves one project.

**When it isn't**

- A shared pool whose other repos call reusable workflows by local path (`./.github/...`) and change often. Every change means editing the org-level list.
- Many workflows, or workflows you change daily.
- Pinning to `@refs/heads/main`: a **pull request** run's ref is `refs/pull/N/merge`, so your own pull request runs won't match and are blocked. Branch pins fail the same way for every other branch.

We chose **not** to enforce an allowlist on our shared pool: the upkeep wasn't worth it next to the approval setting and the maintainer habit. If you turn it on, remember a later `PATCH` (such as 2.1) can clear `selected_workflows`; read it back.

## 6. Residual risk and roadmap

With all of the above, **one mistaken approval** still runs fork code on persistent machines that may also build private repos. The design gives nothing inside the machine to contain it:

- The job runs as the agent's OS account and can read its credential and sibling runners' files.
- The runner keeps whatever the job leaves for the next job.

Hardening follow-ups, none built yet:

- [#198](https://github.com/agent-grid/agentsmith/issues/198): a separate OS account per agent on one machine (for example per repo or trust level), with per-runner limits and temp dirs, so one trust level's jobs can't reach another's files or the agent's.
- [#316](https://github.com/agent-grid/agentsmith/issues/316): managed ephemeral / just-in-time runners, a fresh runner in a new directory per job, so nothing carries over. This gives up the warm work directory and caches for those runners, so it suits higher-risk lanes, where a clean start per job matters more than warm caches.

Isolation per job (a VM) is out of scope of #316, and neither issue builds it. If it is ever built, it would be an **opt-in lane** for untrusted work, not the default: trusted jobs keep running straight on the host.

Until then, if your risk tolerance is lower than ours, keep public repos on GitHub-hosted runners.

Also note that a public repo's logs are public, and GitHub's "Set up job" step prints the runner name and machine name. Give runners that serve a public repo neutral names (`build-1`) and a service account name you don't mind showing.

## Checklist, in order

1. **Before the flip (repo still private).** Org fork approval = all external contributors; read-only workflow token (org and repo); no repo-level runners; every group except the shared CI group refuses public repos; clean history and issue/PR text of secrets and internal names; make sure every self-hosted job has the guard.
2. **Make the repo public.**
3. **Right after:** repo-level fork approval (2.2) → allow public repos on the CI group (2.1) → re-run CI on `main` and confirm the jobs land → private vulnerability reporting, secret scanning, push protection, Dependabot alerts (2.4) → rulesets (2.5, 2.6) → `release` environment (2.7).
4. **Forever:** the maintainer habit (section 4).
