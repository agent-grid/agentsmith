# Contributing

Thank you for helping. Read [SPEC.md](SPEC.md) first: it is the source of truth for scope, API and security model, and [AGENTS.md](AGENTS.md) lists the rules every change follows.

## Pull requests from outside the project

Our CI runs on our own persistent, self-hosted machines, so it never runs code that a maintainer has not read:

- A pull request from a fork gets **no CI**. Every workflow job checks, before it starts, that the pull request's head repo is this repository, which only people with write access can push to (SPEC.md §11, "No CI for outsiders"), and fork pull request workflows are switched off in the repository settings.
- A maintainer reviews the change first. If it should go ahead, they push it again as a branch of this repository, with your commits and authorship kept, and open a pull request from that branch. CI runs there, and that pull request is the one that merges. Yours is closed with a link to it.
- Changes to `.github/workflows` or `scripts/` from outside get extra care: they decide what runs on our machines.

### For maintainers: if this repository turns public

- Require approval for all outside collaborators in the Actions settings before it does.
- Before approving any fork run, read every change to `.github/workflows` and `scripts/`: a fork's pull request runs its own copy of the workflow files, guard included.
- Prefer re-pushing outside work as a branch of this repository over approving a fork run.
- Consider taking `agentsmith-ci` off persistent runners first (ephemeral or fresh machines), so an approved run cannot leave anything behind.

Before you open a pull request, run the same gates locally:

```sh
gofmt -l .        # prints nothing
go vet ./...
go test -race ./...
```

Never put secrets, hostnames, IP addresses, real usernames or home directory paths in code, tests, docs or pull request text; use placeholders like `example.com`, `build-1` and `acme/web`.
