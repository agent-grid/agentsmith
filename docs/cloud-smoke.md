# Cloud reporter smoke test

Run the reporter in the foreground without an account, an installed agent or a
runner. The Go test binary exercises the production `report` command dispatcher,
pairing protocol, private state store and heartbeat loop. It replaces the
operator, clock, metrics and process list with test inputs. A TLS peer listens
on a random loopback port. The client pins its dialer to that listener and
verifies the test certificate without proxy or DNS access.

## Prepare the binary

Build once per target from the integrated source tree with the pinned Go
toolchain and dependencies already available. Use a writable build directory
and select the matching target OS and architecture. For native builds on
Linux x64 or macOS (Intel or Apple silicon), run from the repository root

```sh
go test -c -trimpath -o reporter.test ./internal/reporter
```

For a native Windows x64 build, use PowerShell

```powershell
go test -c -trimpath -o reporter.test.exe ./internal/reporter
```

## Run in isolation

Only the matching executable is needed on the test machine. Use an ordinary
non-elevated account, allow loopback and block external network access. The
working directory and executable can be read-only. Provide private writable
temporary storage on a local filesystem with file locking and permission
support. On Windows use a fixed drive without reparse points in the temporary
path. On macOS the reporter also uses the system `ls` to check file ACLs.

On Linux or macOS, run

```sh
./reporter.test -test.run '^TestCloudSmoke' -test.count=1 -test.timeout=90s -test.v
```

On Windows, run

```powershell
.\reporter.test.exe -test.run '^TestCloudSmoke' -test.count=1 -test.timeout=90s -test.v
```

Keep the filter so only the isolated smoke cases run. Expect both test groups,
all seven subtests, a final `PASS` and exit code zero. A binary that reports
no matching tests is the wrong build. Each subtest uses a fresh temporary
directory and closes its listener before cleanup. No service is installed,
no runner is started and no job is submitted.

## What a pass covers

- **Pairing refusals** cover denial, server expiry, local expiry while
  waiting, a consumed confirmation ticket and a different workspace with
  the expected name. The operator checks the displayed name and ID before
  responding. Each refusal leaves no usable pairing.
- **Lifecycle** runs separately in personal and CI modes. One approval
  creates one device. Pairing again cannot replace it. Personal mode skips
  process discovery. CI reports only the selected synthetic registration.
  Three heartbeats advance time. A restart in the same second triggers a
  replay rejection and a fresh sample after backoff.
- **Recovery and revocation** advance the clock through 121 seconds of
  silence. The peer marks the reporter offline. A fresh dispatcher reads
  the same stored identity and resumes reporting. Revocation stops the next
  run on its first rejected heartbeat. Local forget removes the credential.
- **Privacy** checks captured command output and errors for leaked proofs,
  tickets, credentials, temporary paths and peer error text. Pairing details
  stay inside the simulated operator interaction.

The peer models approval and freshness. Server authorization, workspace
isolation and persistence need separate server tests. This harness bypasses
default account-directory selection and real hardware sampling. Record only
the target OS, architecture, revision, test names and pass or fail result.
Keep raw diagnostics and temporary files private.
