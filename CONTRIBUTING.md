# Contributing

Thank you for helping. Everyone who takes part follows our [Code of Conduct](CODE_OF_CONDUCT.md). Read [SPEC.md](SPEC.md) first: it is the source of truth for scope, API and security model, and [AGENTS.md](AGENTS.md) lists the rules every change follows.

## Pull requests from outside the project

Our CI runs on our own persistent, self-hosted machines, so it never runs code that a maintainer has not read:

- A pull request from a fork gets **no CI**. Every workflow job checks, before it starts, that the pull request's head repo is this repository, which only people with write access can push to (SPEC.md §11, "No CI for outsiders"). A fork's pull request brings its own copy of the workflow files and could drop that check, so the repository also requires a maintainer's approval before a workflow runs for an external contributor's fork, and maintainers never give it (below).
- A maintainer reviews the change first. If it should go ahead, they push it again as a branch of this repository, with your commits and authorship kept, and open a pull request from that branch. CI runs there, and that pull request is the one that merges. Yours is closed with a link to it.
- Changes to `.github/workflows` or `scripts/` from outside get extra care: they decide what runs on our machines.

### For maintainers

Our persistent CI runners are shared with the organization's other projects through the `self-hosted-ci` group, so they also hold private code. A fork’s pull request brings its own workflow files. An approved fork run executes the fork's code on those runners, guard or no guard, and could read that private code or publish it in our public logs.

- Never approve a workflow run for a fork's pull request. GitHub requires approval only for external contributors. Members of the organization and members or owners of this repository are exempt, for the pull request's author and for the person who triggered the event. Being able to read a public repository doesn't make anyone a member. So make only those people members whom you trust with everything on the runners.
- To run CI on outside work, read every changed line first, then push its commits to a branch of this repository and open a pull request from that branch. Only the pull request runs CI, and it runs under the normal fork guard. Whatever you push runs on the runners: any Go file CI compiles (`init()` in any package, `TestMain` and every `_test.go`, cgo and assembly, the `testdata/` and embedded files a test reads).
- Don't push outside work that adds or changes a binary file, a dependency version in `go.mod`/`go.sum`, a `uses:` action, or a tool checksum in `scripts/ci-tool.sh` until you have checked the code it brings in, which isn't in the diff. A change to `.github/`, the `Makefile`, `scripts/`, `go.mod` or `go.sum` needs a second maintainer's read as well.
- If a fork run is ever approved by mistake, cancel it at once (the run's page in the Actions tab → **Cancel workflow**, or `gh run cancel <run-id>`) and tell the other maintainers. A job may have started before the cancel landed: treat any runner that took one as compromised. Drain it, rotate the credentials on that machine, rebuild it, and tell the maintainers of the other projects that use it.
- Keep the settings in SPEC.md §11: approval for all external contributors, no repository-level runners, a read-only workflow token by default, and every runner group refusing public repositories except the `self-hosted-ci` group and the `agentsmith-release` group, whose workflow access stays limited to `release.yml` on `main`. The shared-pool examples in [the public repository guide](docs/public-repos.md) describe a general deployment. Use the runner access settings in SPEC.md §11 for AgentSmith.

CI detects documentation-only pull requests from the changed paths. Those PRs still run policy and the required `test` check. Main pushes, mixed changes, and changes to Go-embedded dashboard assets run the heavy lanes too.

For a documentation-only change, run the checks for the files you touched. Use `go test ./docs` for docs checks and `npm test` in `site/` for site changes. For a code or mixed change, run the full local gates (`make lint test` does the same):

```sh
gofmt -l .        # prints nothing
go vet ./...
go test -race ./...
```

### Tests that use a loopback port

Several CI jobs run on one machine at the same time and share its loopback ports. Another job can take a port the moment you let go of it, and a request meant for another job's server can arrive at yours. So:

- **Listen on port 0 and keep that listener.** Never look up a free port, close it and use it later. A process that must listen itself gets port 0 and reports its address, or is handed the open listener. `agentsmith server run` can do neither. A script that starts it picks a random port below the range the system gives out (Linux starts at 32768), and tries another if that one is taken, as `scripts/ui-check/` does.
- **For an address where nothing answers, use `testutil.RefusedAddr`.** It holds the port until the test ends. Don't close a test server and use its old address, and don't use a fixed port.
- **A fake of somebody else's service must ignore requests it was not meant to get.** In Go, use `testutil.NewServer` instead of `httptest.NewServer`: its URL has a random part, and a request without it gets a 404 and a log line. Such a request must not fail the test or be counted. A link or redirect that such a fake sends to itself starts with `testutil.FakeURL(r)`. Without that, a client that wrongly follows it gets the 404, and the test can't tell. When a test checks that no request arrives, also make sure it would notice one: a request to the wrong path looks like none.
- **Before you use a server you started, check that it is yours.** An answer on the port is not enough: another job's server may have given it.

`httptest.NewServer` is right for our own dashboard server under test, which refuses strangers by itself.

## Ground rules

- **Stdlib first.** AgentSmith is one static binary built without cgo (`CGO_ENABLED=0`) for darwin, linux and windows. Do not add a dependency without agreeing it with a maintainer in an issue first, and check its licence is permissive and compatible with ours (MIT, BSD, ISC or Apache-2.0). After changing dependencies, run `make notices` and commit the updated `THIRD_PARTY_NOTICES.md`.
- **Contract changes.** `internal/api` is the JSON contract between the agent, the server and the web UI. A change there must update [SPEC.md](SPEC.md) and every consumer in the same pull request.
- **Treat this repository as public.** Never put secrets, tokens, passwords, hostnames, IP addresses (including Tailscale `100.x` addresses and `*.ts.net` names), MAC addresses, real usernames, home directory paths or `.env` contents in code, tests, fixtures, docs, commit messages, pull request text or screenshots. Use obviously fake values: `example.com`, `build-1`, `acme/web`, `/home/runner`, `asa_TESTTOKEN`.
- **Never log secrets.** Do not log tokens, the `Authorization` header or request bodies; route logs through `internal/redact`. Files that hold credentials are written `0600`, their directories `0700`.
- **Observe-only for foreign runners.** The agent never restarts, reconfigures or removes a runner it did not create or explicitly adopt.

## Security problems

Do not open a public issue for a vulnerability. See [SECURITY.md](SECURITY.md).

## Licence

By contributing you agree that your contribution is licensed under the project's licence, see [LICENSE](LICENSE).
