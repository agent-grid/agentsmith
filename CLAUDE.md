# Agent Smith — agent instructions

Agent Smith is one Go binary (`agentsmith`) with a fleet dashboard (`server`) and a per-machine agent that supervises GitHub Actions self-hosted runners. **Read SPEC.md first**; it is the source of truth for scope, API and security model.

## Treat this repo as public — hard rule

This repo may be private today but is written as if it were public from day one. Never put any of these in code, docs, tests, fixtures, commit messages, PR text or screenshots:

- secrets, tokens, passwords, keys (real or realistic-looking — use obviously fake ones like `asa_TESTTOKEN`),
- hostnames, IP addresses (including Tailscale `100.x` addresses and `*.ts.net` names), MAC addresses,
- real usernames, home directory paths (`/Users/<name>`), internal machine names, org-internal repo names beyond public examples,
- contents of `.env` files or runner `.credentials` files.

Use `example.com`, `build-1`, `acme/web`, `/home/runner` style placeholders. Gitleaks runs in CI; it is a backstop, not a license.

## Our own CI runs on our own runners: hard rule

Every job in every workflow in this repository runs on our self-hosted runners: `runs-on: [self-hosted, agentsmith-ci]`. Zero GitHub-hosted minutes: no `ubuntu-latest`, no hosted fallback, no hosted matrix leg, no reusable workflows. The Policy workflow runs `scripts/check-workflows-selfhosted.sh` and fails the build otherwise. Tools a job needs are fetched with a pinned SHA-256 (`scripts/ci-tool.sh`); the runners are persistent, so jobs check out with `clean: true` and remove what they build. Releases run only on a dedicated `agentsmith-release` runner where no PR or branch job ever runs; that label is allowed in `release.yml` only.

## No CI for outsiders: hard rule

No workflow runs for a pull request from outside this repository. Every job in a workflow triggered by `pull_request`, and every job on a self-hosted runner, carries the same job-level `if:`: a pull request runs only when its head branch is in this repository and its author is an `OWNER`, `MEMBER` or `COLLABORATOR`; push, `workflow_dispatch` and `schedule` are unaffected. Never use `pull_request_target`, `workflow_run`, `issue_comment` or any other trigger an outsider can fire. The Policy workflow runs `scripts/check-workflows-outsiders.sh`, which parses every workflow and fails otherwise. An outside contribution gets CI only after a maintainer has read it and pushed it again as a branch of this repository (CONTRIBUTING.md).

## Conventions

- Go, stdlib-first. `CGO_ENABLED=0` must build for darwin/linux × amd64/arm64.
- `internal/api` is the JSON contract between agent, server and UI. A change there is a contract change: update SPEC.md and every consumer in the same PR.
- Files holding credentials are written `0600`, their dirs `0700`.
- Never log tokens, the `Authorization` header or request bodies; route logs through `internal/redact`.
- The agent is observe-only for runners it did not create or explicitly adopt: never restart, reconfigure or remove them.
- Gates before a PR: `gofmt -l .` empty, `go vet ./...`, `go test -race ./...`.
