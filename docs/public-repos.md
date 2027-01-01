# Using self-hosted runners on a public repo

How to point self-hosted runners at a public repository without letting a stranger's code onto them.

Placeholders: `ORG` (your organization), `REPO` (the public repository), `GROUP_ID` (the numeric id of the shared runner group).

> [!WARNING]
> **AgentSmith's default is private or internal repositories only** ([setup](setup.md#security-model), [SECURITY.md](../SECURITY.md)). **If you can, run a public repo's CI on GitHub-hosted runners.** This page hardens the deliberate exception, and a [residual risk](#6-residual-risk-and-roadmap) remains.

The dashboard refuses to add managed runners to a public repo (`409 public_repo`). Attach them by hand (`agentsmith runner add`, [agents runbook step 5](agents.md#5-add-a-runner)) or through an org runner group that allows public repos.

Three controls are required:

1. A **fork guard** (`if:`) on every self-hosted job ([3.1](#31-the-same-repo-fork-guard-on-every-self-hosted-job)).
2. **Approval for all outside contributors**, not only first-time ones ([2.2](#22-fork-pull-request-approval-all-external-contributors)).
3. **Never approving a fork's run** ([4](#4-the-maintainer-habit)).

Some settings apply only once the repo is public; the order is in [the checklist at the end](#checklist-in-order).

---

## 🧭&nbsp;1. Trust model first

AgentSmith runners run jobs straight on the host, for trusted code:

- **No sandbox.** A job is a normal process on the host.
- **Runners persist.** Files, caches, background processes and containers survive from one job to the next.
- **Jobs share the agent's OS account.** A job can read and change anything that account can, including sibling runners and the agent's credential file (SPEC §4).

So a stranger's code must **never** reach these machines.

A fork's pull request runs the workflow files **from the fork**. So most of this page is GitHub settings, not YAML: the YAML is the attacker's to edit.

## 🔧&nbsp;2. GitHub settings

Calls that change settings (`PUT`, `PATCH`, `POST`) need admin rights on the repo or org.

### 2.1 Runner group: "Allow public repositories"

Allow it **only** on the group the public repo's CI uses. Keep it off on every other group the repo can reach: Default included, and any group with a test machine. A dedicated release group may allow them only when its workflow access is limited to the release workflow on `main` ([3.4](#34-release-jobs-on-a-fresh-vm)).

```sh
# Find the group id.
gh api orgs/ORG/actions/runner-groups --jq '.runner_groups[] | {id, name, allows_public_repositories, restricted_to_workflows, visibility}'

# Allow public repos on the shared CI group.
gh api -X PATCH orgs/ORG/actions/runner-groups/GROUP_ID -F allows_public_repositories=true
```

UI: **Organization → Settings → Actions → Runner groups → the group → Allow public repositories**.

- Do this **after** the repo is public and after 2.2. Until fork approval is set, a public repo can queue fork runs on the group.
- If the group has a workflow allowlist (section 5), read `selected_workflows` first and check it afterwards: the PATCH cleared ours.
- Check that **no repository-level runners** are registered on the public repo (**Repo → Settings → Actions → Runners**). They sit outside every runner group.

### 2.2 Fork pull request approval: all external contributors

The one setting that holds back an external contributor's workflow run. Set it at the **organization and the repo**.

```sh
# Organization.
gh api -X PUT orgs/ORG/actions/permissions/fork-pr-contributor-approval -f approval_policy=all_external_contributors
gh api orgs/ORG/actions/permissions/fork-pr-contributor-approval

# Repository.
gh api -X PUT repos/ORG/REPO/actions/permissions/fork-pr-contributor-approval -f approval_policy=all_external_contributors
gh api repos/ORG/REPO/actions/permissions/fork-pr-contributor-approval
```

UI: **Settings → Actions → General → Fork pull request workflows from outside collaborators → Require approval for all external contributors**, on the repo and on the organization.

- Only `all_external_contributors` is acceptable. `first_time_contributors_new_to_github` and `first_time_contributors` let a repeat contributor's fork run start unapproved.
- **While the repo was private, the repo-level call returned `422` ("not allowed for private repositories").** Set the org level before, and the repo level **immediately after going public**. Read it back.
- A public repo can't turn fork workflows off: only this policy holds them, and only for external contributors.
- GitHub looks at the pull request's author and at the person who triggered the event. Members of the organization and members or owners of the repository are exempt, so their forks' workflows need no approval. Make only people members whom you trust to run code on your runners. ([GitHub's policy](https://docs.github.com/en/organizations/managing-organization-settings/disabling-or-limiting-github-actions-for-your-organization#configuring-required-approval-for-workflows-from-public-forks))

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

UI: **Settings → Advanced Security** (**Code security** on some plans): **Private vulnerability reporting**, **Secret Protection**, **Dependabot alerts**.

- **Turn them on right after the repo goes public**, where they are free. On a private repo they depend on your plan.
- [SECURITY.md](../SECURITY.md) sends reporters to private vulnerability reporting, so it must be on before you announce anything.
- Before the flip, run a secret scan over the **whole history**, every branch and pull request ref.

### 2.5 A ruleset for `main`

Require a pull request and the CI checks, keep history linear, squash only.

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

- `context` is the check's **job name** (`test`, `policy` in AgentSmith's `ci.yml`). Use your own.
- `actor_id: 5` is the built-in **Admin** repository role; drop `bypass_actors` for no bypass.
- On private repos rulesets depend on your plan, so set this after the flip.
- Optionally lock any branch your CI reads workflow files from with a second ruleset.

### 2.6 A ruleset for `v*` tags (admins only)

A release publishes an existing `v*` tag, so who may create one decides what can be published.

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

AgentSmith's `release.yml` does not run on a tag push, because that would run the workflow file from the tagged commit. An operator starts it on `main` with the tag and its full commit SHA, and it refuses a tag that is not annotated, resolves to another commit, or is not on its branch. A tag on a commit whose own release workflow still starts on tag pushes would run that old file: keep the workflow disabled while you push the tag.

### 2.7 A `release` environment: required reviewer, deployment policy

A job gets publishing secrets only after a named person approves, and only from allowed refs.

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

- On a private repo, required reviewers need a paid plan, so this step comes after the flip.
- `prevent_self_review: false` fits a sole reviewer who also pushes the tags; with a second maintainer, set it `true`.
- Secrets go in with `gh secret set NAME --env release -R ORG/REPO`, and the job that needs one gets `environment: release`.

## 🚦&nbsp;3. Workflow rules

Settings are the boundary. These rules keep honest workflows from widening it. AgentSmith's `policy` job enforces the first two (`scripts/check-workflows-outsiders.sh`).

### 3.1 The same-repo fork guard on every self-hosted job

Every job carries the same-repo check in its job-level `if:`:

```yaml
jobs:
  test:
    if: ${{ github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository }}
    runs-on:
      group: self-hosted-ci
      labels: [general-ci, linux]
```

- `push`, `workflow_dispatch` and `schedule` run as usual. A pull request runs only when its head repo is **this** repo.
- Only someone with write access can push a branch here; a stranger's pull request always comes from a fork. Dependabot's come from a branch here.
- Don't use `author_association`: GitHub reports an org member with private membership as `CONTRIBUTOR`.
- Put it on **every** job, whatever its `runs-on`, reusable-workflow calls included. The checker also accepts `!cancelled() && (…)` with the same guard inside the parentheses so a dependent benchmark job can run after a failure. Only the required `test` job in `ci.yml` may use `always() && (…)` with the same guard. It checks all three Go job results even if a job failed, was skipped or was cancelled.

This is **defence in depth, not the boundary.** See section 4.

### 3.2 Triggers: no `pull_request_target`, `workflow_run` or `issue_comment`

- `pull_request_target`, `workflow_run` and `issue_comment` run with your repo's secrets and a write token, but outsiders can fire them. Don't use them on a repo whose jobs reach self-hosted runners.
- AgentSmith allows only `push`, `pull_request`, `workflow_dispatch` and `schedule`. Anything else fails the check, `pull_request_review` and `workflow_call` included.
- The sibling check `check-workflows-selfhosted.sh` refuses reusable workflows (`uses:` in a job).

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
- Pin every `uses:` to a **full commit SHA**, version in a comment. To make GitHub enforce it, set **`sha_pinning_required`**, after checking that every workflow in the org already pins:
  `gh api -X PUT orgs/ORG/actions/permissions -f enabled_repositories=all -f allowed_actions=all -F sha_pinning_required=true`
  The call sets all three fields: read `orgs/ORG/actions/permissions` first and send your org's current `enabled_repositories` and `allowed_actions`.
- `persist-credentials: false` on `actions/checkout`, so the git token isn't left in `.git/config` for the next job on a persistent runner.

### 3.4 Release jobs on a fresh VM

A job that holds a write token must not run where another job has run: a persistent runner can keep what that job left behind. So give each release job a new VM that is deleted afterwards. AgentSmith does it like this:

- **A runner group for releases only.** It allows public repositories, but only this one, and its **workflow access** is limited to `release.yml` at `refs/heads/main`. This is the enforced barrier: a pull request that names the group gets no runner.
- **No standing runner.** An operator starts one VM for each job with [`release_vm.py`](../scripts/release-vm/release_vm.py). It registers a just-in-time runner, which takes one job, and deletes the VM. The group must be empty before that, and the script cancels the run if a runner that is not ours appears or took one of its jobs.
- **Three jobs, three VMs.** The tests run with a read-only token. Only the publishing and the signing job have `contents: write`. Only the signing job can read the release key, from an environment that admits `main` alone, and it runs no code of the released commit. It is a run of its own that starts only when its runner is already online, so the job with the key never waits for one.
- **Proof before publishing.** The files go to a draft. The job checks their Go version, commit, version, checksums and known vulnerabilities. No workflow makes the draft public: an operator does, after checking that each job ran on our own runners, that the files are the proven ones and signed, and that the tag on GitHub is still the one that was built.

`check-workflows-selfhosted.sh` refuses every GitHub-hosted runner. It accepts the release group only in `release.yml`, one label for each job, started by hand, with write access in the publishing and signing jobs alone, and the release key in the signing job alone. `check-workflows-outsiders.sh` requires a guard on those jobs that admits a manual run on `main` only.

The just-in-time config is a secret until its job is done. Azure's custom data is not returned with the VM, but `az vm create` keeps it in the resource group's deployment history, so create the VM with a direct API request. The job itself can read the registration of its own runner. That is so with every GitHub runner, and one more reason for one VM per job.

The docs website still deploys from a shared runner ([#669](https://github.com/agent-grid/agentsmith/issues/669)). The steps of a release are in [packaging/README.md](../packaging/README.md#cut-a-release).

## 🔒&nbsp;4. The maintainer habit

> [!CAUTION]
> **Never click "Approve and run" on a fork pull request.**

A fork can edit its own workflow file, drop the `if:` guard and name any runner group or label the repo can reach. Once you approve, that workflow runs on your persistent machines. Only the approval setting (2.2) stands in between, and it covers external contributors only.

**What happens to an external contributor's fork pull request**

```mermaid
flowchart LR
  F["External contributor's<br/>fork pull request"] --> A{Run approved?}
  A -->|No| P["Checks stay pending<br/>nothing runs"]
  A -->|"Yes: never do this"| R["Fork's workflow runs<br/>on your runners"]
  F --> M["Maintainer reads the diff,<br/>pushes it as a same-repo branch"]
  M --> C[CI runs under the fork guard]
```

To get CI on an outside contribution:

1. **Read the whole diff**, including `.github/`, build files, `go.mod`, scripts and test data: anything the build compiles or runs.
2. **Push the commits to a branch in your repo**, keeping the author's commits, and open a pull request from it:

   ```sh
   gh pr checkout FORK_PR_NUMBER -R ORG/REPO -b outside/FORK_PR_NUMBER
   git push origin outside/FORK_PR_NUMBER
   gh pr create -R ORG/REPO --head outside/FORK_PR_NUMBER --title "..." --body "Re-push of #FORK_PR_NUMBER after review"
   ```

   Close the original with a link.
3. If a fork run is **ever approved by mistake**, cancel it at once (`gh run cancel RUN_ID -R ORG/REPO`, or **Actions → the run → Cancel workflow**). Treat any runner that took a job as compromised: drain it, rotate the credentials on it and rebuild it.

An external contributor's unapproved fork pull request shows "Waiting for approval" and can't merge until you re-push it. Say so in your CONTRIBUTING; AgentSmith's [for maintainers](../CONTRIBUTING.md#for-maintainers) section has wording.

## 🔑&nbsp;5. Optional extra lock: a workflow allowlist

A runner group can accept only named workflows. A fork's edited workflow then can't use the group, unless the file at that ref is on the list.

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

Each entry is `OWNER/REPO/.github/workflows/FILE@REF`; the ref is required (ref, tag or full SHA).

It suits a group that serves one project, with a few workflow files pinned to a **commit SHA** (keep that commit reachable from a branch) and changed rarely. It does not suit a shared pool whose repos call reusable workflows by local path (`./.github/...`) or change workflows often. Don't pin to `@refs/heads/main`: a pull request run's ref is `refs/pull/N/merge`, so your own pull request runs are blocked. Branch pins fail the same way for every other branch. For a release group that block is the goal, so pin that one to `main` ([3.4](#34-release-jobs-on-a-fresh-vm)).

We don't enforce one on our shared pool. If you do, a later `PATCH` (such as 2.1) can clear `selected_workflows`: read it back.

## 🩺&nbsp;6. Residual risk and roadmap

**One mistaken approval** still runs fork code on persistent machines that may also build private repos. Nothing inside the machine contains it: the job can read the agent's credential and sibling runners' files, and leaves what it likes for the next job.

Not built yet:

- [#198](https://github.com/agent-grid/agentsmith/issues/198): a separate OS account per agent (per repo or trust level), with per-runner limits and temp dirs.
- [#316](https://github.com/agent-grid/agentsmith/issues/316): ephemeral runners, a fresh one per job, for higher-risk lanes. No warm caches there.

Neither builds per-job isolation (a VM).

> [!NOTE]
> A public repo's logs are public, and GitHub's "Set up job" step prints the runner name and machine name. Use neutral runner names (`build-1`) and a service account name you don't mind showing.

## 📋&nbsp;Checklist, in order

1. **Before the flip (repo still private).**
   - Org fork approval = all external contributors.
   - Read-only workflow token (org and repo).
   - No repo-level runners.
   - Every group except the CI group and the release group (3.4) refuses public repos.
   - History and issue/PR text clean of secrets and internal names.
   - Every self-hosted job has the guard.
2. **Make the repo public.**
3. **Right after**, in this order:
   1. Repo-level fork approval (2.2).
   2. Allow public repos on the CI group (2.1). If you have a release group, limit its workflow access first, then allow them there too (3.4). Read the group's workflow access back afterwards, and check that it still lists only the release workflow on `main`.
   3. Re-run CI on `main` and confirm the jobs land.
   4. Private vulnerability reporting, secret scanning, push protection, Dependabot alerts (2.4).
   5. Rulesets (2.5, 2.6).
   6. `release` environment (2.7).
4. **Forever:** the maintainer habit (section 4).
