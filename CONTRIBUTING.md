# Contributing

Thank you for helping. Read [SPEC.md](SPEC.md) first: it is the source of truth for scope, API and security model, and [AGENTS.md](AGENTS.md) lists the rules every change follows.

## Pull requests from outside the project

Our CI runs on our own persistent, self-hosted machines, so it never runs code that a maintainer has not read:

- A pull request from a fork gets **no CI**. Every workflow job checks, before it starts, that the pull request's head repo is this repository, which only people with write access can push to (SPEC.md §11, "No CI for outsiders"). A fork's pull request brings its own copy of the workflow files and could drop that check, so the repository also requires a maintainer's approval before any fork workflow runs, and maintainers do not give it.
- A maintainer reviews the change first. If it should go ahead, they push it again as a branch of this repository, with your commits and authorship kept, and open a pull request from that branch. CI runs there, and that pull request is the one that merges. Yours is closed with a link to it.
- Changes to `.github/workflows` or `scripts/` from outside get extra care: they decide what runs on our machines.

### For maintainers

- Do not approve workflow runs for a fork's pull request. An approved run executes the fork's own workflow files and scripts on our persistent self-hosted runners, guard or no guard.
- Read the change, then push it again as a branch of this repository and open a pull request from that branch. CI runs there.
- Keep the Actions settings listed in SPEC.md §11: approval required for all external contributors, no runner group that this repository can reach serving fork code, the release runner limited to the release workflow, and a read-only workflow token by default.

Before you open a pull request, run the same gates locally:

```sh
gofmt -l .        # prints nothing
go vet ./...
go test -race ./...
```

Never put secrets, hostnames, IP addresses, real usernames or home directory paths in code, tests, docs or pull request text; use placeholders like `example.com`, `build-1` and `acme/web`.
