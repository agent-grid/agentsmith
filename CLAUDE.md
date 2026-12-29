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

Ordinary CI is `ci.yml` in the dedicated `agentsmith-ci` group. The four server race jobs require the Linux-only `agentsmith-linux` label. The first job also runs the Go checks. The second runs the release snapshot when applicable. The third runs the lane script’s own tests when applicable. The fourth runs the race tests of all other packages. Path classification (`changes`), the `policy` job, the browser check (`ui`) and the required `test` gate require the fleet’s Linux-only `agentsmith-light` label. Every job that names a runner group also names a label. The required gate uses `always() && (…)` with the same-repo guard and requires successful classification and policy. Docs-only pull requests must skip all four heavy jobs. Other runs require all four to succeed. `ui` opens the dashboard in a checksum-pinned headless Chromium against a server of its own (`scripts/ui-check/`), when the pages, the server code behind them or the check changed, and uploads screenshots; the gate does not require it yet. No workflow uses a GitHub-hosted runner, with no exceptions: no `ubuntu-latest`, no hosted fallback, no hosted matrix leg. Reusable workflow calls (`uses:` jobs) are refused. The `policy` job runs `scripts/check-workflows-selfhosted.sh` and fails the build otherwise. Tools a job needs are fetched with a pinned SHA-256 (`scripts/ci-tool.sh`); the runners are persistent, so jobs check out with `clean: true` and remove what they build. `pages.yml` (the docs website, built and deployed from main only, never for pull requests) runs on `agentsmith-light`; its build starts from an emptied workspace with its own home and caches, and uses a checksum-pinned Node and npm. It still relies on the runner's OS account, base system tools and system libraries, and on the Chromium that Puppeteer downloads, which we pin no checksum for. `deploy-build.yml` builds the files of a dashboard deploy (`make dist`) for every push to main, and for nothing else, in two `agentsmith-linux` jobs with their own home, caches, checksum-pinned Go and a cleared environment. The deploy, not CI, compares the two copies and checks that they came from different machines (SPEC.md §11, Deploy build). `release.yml` runs only on the dedicated `agentsmith-release` label, which no other workflow may use, so a release never shares a runner with PR jobs. No runner has that label yet: until the dedicated, ephemeral release runner exists, a release waits in the queue and publishes nothing. The benchmark workflows (`bench-*.yml`) are manual only (`workflow_dispatch`), each file on its own named runner (the dedicated Linux pool). The macOS workflow is retired pending dedicated hardware. Published external-provider measurements are historical. `wake-check.yml` is a temporary exception ([#872](https://github.com/agent-grid/agentsmith/issues/872)): manual only (`workflow_dispatch`), one job of a few seconds that waits for the runner with one of the labels `wake-check-a` to `wake-check-d`, checks nothing out and has no permissions. The guard accepts that file only byte for byte as reviewed (its SHA-256 is in the script), and refuses those labels everywhere else.

## No CI for outsiders: hard rule

No workflow runs for a pull request from outside this repository. Every job in every workflow carries a job-level `if:`: a pull request runs only when its head repo is this repository (only someone with write access can push a branch here; an outsider's pull request always comes from a fork); push, `workflow_dispatch` and `schedule` are unaffected. Don't gate on `author_association`: GitHub reports an org member with private membership as `CONTRIBUTOR`. Never use `pull_request_target`, `workflow_run`, `issue_comment`, `workflow_call` or any other trigger beyond push, `pull_request`, `workflow_dispatch` and `schedule`. CI's `policy` job runs `scripts/check-workflows-outsiders.sh`, which parses every workflow and fails otherwise. A fork's pull request can also add a workflow file of its own. The guard scripts read only the workflows on our branches, so they can neither see nor block it. What stops it is the repository's fork-approval setting (outside contributors' workflow runs need a maintainer's approval) together with the rule: never approve a fork's workflow run. An outside contribution gets CI only after a maintainer has read it and pushed it again as a branch of this repository (CONTRIBUTING.md). If the repository ever turns public, follow the controls in SPEC.md §11 first.

## Conventions

- Go, stdlib-first. `CGO_ENABLED=0` must build for darwin/linux × amd64/arm64.
- `internal/api` is the JSON contract between agent, server and UI. A change there is a contract change: update SPEC.md and every consumer in the same PR.
- Files holding credentials are written `0600`, their dirs `0700`.
- Never log tokens, the `Authorization` header or request bodies; route logs through `internal/redact`.
- The agent is observe-only for runners it did not create or explicitly adopt: never restart, reconfigure or remove them.
- Gates before a PR: `gofmt -l .` empty, `go vet ./...`, `go test -race ./...`.
