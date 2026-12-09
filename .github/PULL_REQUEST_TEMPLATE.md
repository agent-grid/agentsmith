## What and why

<!-- What does this change, and why? Link the issue. -->

## Checklist

- [ ] `gofmt -l .` prints nothing, `go vet ./...` and `go test -race ./...` pass
- [ ] No secrets, hostnames, IP addresses, real usernames or home paths anywhere (code, tests, docs, this text)
- [ ] A change to `internal/api` also updates SPEC.md and every consumer
- [ ] No new dependency (or it is agreed in an issue first)
