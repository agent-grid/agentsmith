# Ordinary Windows tests

`make test-windows WINDOWS_TEST_ARGS='-OptionsFile C:/test/run.json'` runs `test_windows.ps1` in Windows
PowerShell 5.1. It consumes approved, prebuilt Go test executables; it never
builds, installs, elevates, enrolls, creates an account/service, or takes over a
machine lock. Windows 10 or later is required for atomic job assignment. It runs `Test…` functions, without `-race`. Examples, benchmarks
and fuzzing are not part of this command.

On the authorized, non-production Windows machine, hold its existing lock for
the entire run. Supply the lock directory and the expected prefix of its
`who.txt` owner receipt. The script verifies that receipt and leaves the lock
alone. Normal product steps needing a local elevated logon must still use the
approved operator route; this script provides no logon or fixture setup.

For example, from PowerShell (the hashes below must come from build receipts):

```powershell
$options = @{
    TestBinary = @('C:\test\config.test.exe', 'C:\test\service.test.exe')
    WorkingDirectory = @('C:\test\source\internal\agent\config', 'C:\test\source\internal\service')
    ExpectedSha256 = @($configHash, $serviceHash)
    SourceCommit = $sourceCommit
    BinaryVersion = $binaryVersion
    LockDirectory = 'C:\test\lock'
    LockOwner = 'PR 399'
    TimeoutSec = 180
}
& .\scripts\test_windows.ps1 @options
```

For the Make target, put those same fields in a private JSON options file
(arrays remain arrays; field names match the PowerShell parameters). Keep it
outside the repository. The target suppresses command echo so private option
paths are not copied into the result. Direct PowerShell splatting above also
supports multiple binaries. Options files are limited to 32 KiB and known
fields; errors produce a fixed failure, not raw JSON/path diagnostics.

Supply one `WorkingDirectory` per artifact, in the same order. Both inventory
and execution start there; there is no fallback to the caller's directory.
Before running, stage the full approved source archive from the executable's
`SourceCommit`, including `go.mod`, package source and testdata, without building
or fetching dependencies on the test machine. Verify the archive hash against
its private build/transfer receipt and preserve that receipt with the binary
hashes. Use each package directory within that extracted tree. In particular,
`runner.test.exe` needs `C:\test\source\internal\runner`: its ordinary source
checks read `../../go.mod` and walk the module's Go source. Copying only the
executable is insufficient. Missing source/fixtures must fail their tests;
do not add exclusions to make such a run pass. Directory existence is checked
by this script; source authenticity/completeness remains the caller's receipt
and the suite's responsibility, not an assertion derived from a directory name.

Source commit (40 hex characters) and binary version are caller-supplied build
receipt data, not an attestation extracted from the executable. The result also
identifies the runner script by its computed SHA-256. Every binary
is limited to 256 MiB and must match its expected SHA-256 before execution. Paths in the printed exact
inventory/run commands and execution directories are replaced by numbered placeholders; raw
stdout/stderr, exception messages, environment values and skip reasons are
never printed. The fixed-field result block is bounded by 16 artifacts, 32
requested test names, and bounded metadata. Each native stream is capped at
1,048,576 characters. Inventory has a 30-second cap; each suite uses its requested timeout
(1–600 seconds), plus five seconds for the process bound and at most five for
stopping its own job. The private, non-breakaway job owns the root and all its
descendants before any test code runs. Timeout, output-limit and normal cleanup
terminate that job even after the root exits; closing its handle also kills
remaining descendants. No process-name search or PID-based tree inference is
used. Timeout returns 124;
other native failures remain failures, with per-artifact native exits shown.

Counts are top-level tests: executed means completed PASS/FAIL, never SKIP.
`runner_failed` and `coverage_failed` are separate from actual failed tests;
neither invents an executed test. All inventoried ordinary tests must report
an outcome. A Go timeout alarm is also exit 124, with the native exit retained.
Skipped subtests have a separate count. Known prerequisite-dependent token,
job-object and sealed-file tests are excluded by default, even when elevated;
their inventory entries count as skipped, not executed. Inherited
`AGENTSMITH_TEST_*` switches are removed from child environments.

`-RequireTest TestName` explicitly requests coverage of an existing test. A
missing test, a skipped parent or any skipped child fails the run. This switch
does not grant permission or provide its prerequisites. Only after those have
been independently authorized/prepared, `-TestEnvironment @{…}` can supply
that requested suite's existing `AGENTSMITH_TEST_*` options. Never put private
paths, account identities or credentials in repository examples or receipts.
No parked probe or privileged fixture should be enabled for an ordinary run.

Default skips yield PASS_WITH_SKIPS, or SKIP when nothing executed. Neither is
proof of the skipped case. Hash, lock, startup, output-limit, timeout, native
test and requested-coverage failures all produce FAIL/nonzero. Keep the
artifact build receipts privately with the result block.

Runner checks (no installation):
`powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/test_windows_test.ps1`.
The separate `make install-test-windows` target remains #324's installer check.
This runner does not perform #324's install cases (fresh install, re-run,
expired code), which were run on a fresh VM and recorded on #324.
