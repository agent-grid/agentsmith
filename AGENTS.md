# AgentSmith — agent instructions

AgentSmith is one Go binary (`agentsmith`) with a fleet dashboard (`server`) and a per-machine agent that supervises GitHub Actions self-hosted runners. **Read SPEC.md first**; it is the source of truth for scope, API and security model.

## Treat this repo as public — hard rule

This repo may be private today but is written as if it were public from day one. Never put any of these in code, docs, tests, fixtures, commit messages, PR text or screenshots:

- secrets, tokens, passwords, keys (real or realistic-looking — use obviously fake ones like `asa_TESTTOKEN`),
- hostnames, IP addresses (including Tailscale `100.x` addresses and `*.ts.net` names), MAC addresses,
- real usernames, home directory paths (`/Users/<name>`), internal machine names, org-internal repo names beyond public examples,
- contents of `.env` files or runner `.credentials` files.

Use `example.com`, `build-1`, `acme/web`, `/home/runner` style placeholders. Gitleaks runs in CI; it is a backstop, not a license.

## Our own CI runs on our own runners: hard rule

Ordinary CI is `ci.yml` in `self-hosted-ci`. The three server race jobs require `agentsmith-linux` and `linux`. The first job also runs the Go checks and non-server race tests. The second also requires `posix` and runs the release snapshot when applicable. Policy and the required `test` gate use only the fleet’s Linux-only `agentsmith-light` label. The required gate uses `always() && (…)` with the same-repo guard and passes only when all three heavy jobs and policy succeed. Zero GitHub-hosted CI minutes: no `ubuntu-latest`, no hosted fallback, no hosted matrix leg. Reusable workflow calls (`uses:` jobs) are refused. The `policy` job runs `scripts/check-workflows-selfhosted.sh` and fails the build otherwise. Tools a job needs are fetched with a pinned SHA-256 (`scripts/ci-tool.sh`); the runners are persistent, so jobs check out with `clean: true` and remove what they build. GitHub-hosted runners are forbidden in every workflow. Release and Pages use the private `agentsmith-release` group, with separate build and publish OS users and runner-side job admission and cleanup. Publication jobs are restricted to trusted main events. Manual Blacksmith and self-hosted benchmarks use fixed selectors. Published GitHub-hosted results are historical.

## No CI for outsiders: hard rule

No workflow runs for a pull request from outside this repository. Every job in every workflow carries a job-level `if:`: a pull request runs only when its head repo is this repository (only someone with write access can push a branch here; an outsider's pull request always comes from a fork); push, `workflow_dispatch` and `schedule` are unaffected. Release and Pages instead permit only their explicitly guarded main events. Don't gate on `author_association`: GitHub reports an org member with private membership as `CONTRIBUTOR`. Never use `pull_request_target`, `workflow_run`, `issue_comment`, `workflow_call` or any other trigger beyond push, `pull_request`, `workflow_dispatch` and `schedule`. CI's `policy` job runs `scripts/check-workflows-outsiders.sh`, which parses every workflow and fails otherwise. An outside contribution gets CI only after a maintainer has read it and pushed it again as a branch of this repository (CONTRIBUTING.md). If the repository ever turns public, follow the controls in SPEC.md §11 first.

## Conventions

- Go, stdlib-first. `CGO_ENABLED=0` must build for darwin/linux × amd64/arm64.
- `internal/api` is the JSON contract between agent, server and UI. A change there is a contract change: update SPEC.md and every consumer in the same PR.
- Files holding credentials are written `0600`, their dirs `0700`.
- Never log tokens, the `Authorization` header or request bodies; route logs through `internal/redact`.
- The agent is observe-only for runners it did not create or explicitly adopt: never restart, reconfigure or remove them.
- Gates before a PR: `gofmt -l .` empty, `go vet ./...`, `go test -race ./...`.
