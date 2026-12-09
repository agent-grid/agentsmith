# Contributing

Thank you for helping. Read [SPEC.md](SPEC.md) first: it is the source of truth for scope, API and security model, and [AGENTS.md](AGENTS.md) lists the rules every change follows.

## Pull requests from outside the project

Our CI runs on our own persistent, self-hosted machines, so it never runs code that a maintainer has not read:

- A pull request from a fork gets **no CI**. Every workflow job checks, before it starts, that the pull request's head repo is this repository, which only people with write access can push to (SPEC.md §11, "No CI for outsiders"). A fork's pull request brings its own copy of the workflow files and could drop that check, so the repository also requires a maintainer's approval before any fork workflow runs, and the runner groups admit only our pinned workflows: CI, which skips forks, and the release workflow on version tags (SPEC.md §11).
- A maintainer reviews the change first. If it should go ahead, they push it again as a branch of this repository, with your commits and authorship kept, and open a pull request from that branch. CI runs there, and that pull request is the one that merges. Yours is closed with a link to it.
- Changes to `.github/workflows` or `scripts/` from outside get extra care: they decide what runs on our machines.

### For maintainers

With the settings in SPEC.md §11, approving a fork's workflow run gives it no self-hosted job, so there is no reason to approve one. The approval is the backstop if a setting lapses, and the rule for it is:

- Read every changed line of every file before approving, and approve only the run for the commit you read. Any Go file CI compiles runs on the runner: `init()` in any package, `TestMain` and every `_test.go`, cgo (`import "C"`, `.c`, `.s`, `.syso`), and the `testdata/` and embedded files a test reads.
- Don't approve a change that adds or changes a binary file, a new dependency or version in `go.mod`/`go.sum` (that code isn't in the diff), a new `uses:` action, or a tool checksum in `scripts/ci-tool.sh`.
- A change to `.github/`, the `Makefile`, `scripts/`, `go.mod`/`go.sum`, or linter or scanner config needs a second maintainer's read as well.
- Prefer the safe path: push the change again as a branch of this repository and let CI run there.
- When in doubt, don't approve.
- Keep the settings in SPEC.md §11: approval for all external contributors, no repository-level runners, ordinary CI's group restricted to the pinned callee, the release group restricted to `release.yml` on `v*` tags, every other runner group refusing public repositories, and a read-only workflow token by default.

Before you open a pull request, run the same gates locally (`make lint test` does the same):

```sh
gofmt -l .        # prints nothing
go vet ./...
go test -race ./...
```

## Ground rules

- **Stdlib first.** Agent Smith is one static binary built without cgo (`CGO_ENABLED=0`) for darwin, linux and windows. Do not add a dependency without agreeing it with a maintainer in an issue first, and check its licence is permissive and compatible with ours (MIT, BSD, ISC or Apache-2.0). After changing dependencies, run `make notices` and commit the updated `THIRD_PARTY_NOTICES.md`.
- **Contract changes.** `internal/api` is the JSON contract between the agent, the server and the web UI. A change there must update [SPEC.md](SPEC.md) and every consumer in the same pull request.
- **Treat this repository as public.** Never put secrets, tokens, passwords, hostnames, IP addresses (including Tailscale `100.x` addresses and `*.ts.net` names), MAC addresses, real usernames, home directory paths or `.env` contents in code, tests, fixtures, docs, commit messages, pull request text or screenshots. Use obviously fake values: `example.com`, `build-1`, `acme/web`, `/home/runner`, `asa_TESTTOKEN`.
- **Never log secrets.** Do not log tokens, the `Authorization` header or request bodies; route logs through `internal/redact`. Files that hold credentials are written `0600`, their directories `0700`.
- **Observe-only for foreign runners.** The agent never restarts, reconfigures or removes a runner it did not create or explicitly adopt.

## Security problems

Do not open a public issue for a vulnerability. See [SECURITY.md](SECURITY.md).

## Licence

By contributing you agree that your contribution is licensed under the project's licence, see [LICENSE](LICENSE).
