# Install the verified AgentSmith Cloud reporter

Use this path for a personal device or a CI machine that reports to
AgentSmith Cloud. It installs the standalone AgentSmith binary in a separate directory for
the current user. It leaves PATH, services, existing agents and runners alone.
Pairing and reporting are separate commands.

## Before you start

- Use a normal user account with a private home directory on a local disk.
  Keep other users and untrusted jobs out of this account and its tools.
  Do not elevate the installer. On Linux and macOS use a real home directory
  owned by your account. Its parents must be trusted. The installer rejects
  writable shared paths, redirected homes and unexpected macOS ACLs.
- Install Python 3.10 or newer and a current [GitHub CLI](https://cli.github.com/)
  from trusted sources. Keep the native `gh` executable in a trusted absolute
  PATH directory outside the working directory. Sign in to GitHub.com with `gh auth login` if needed.
  The CLI needs read access to the repository, release assets and attestations.
  The installer needs network access to GitHub and the verifier's trust services.
- Start in a trusted, reviewed checkout of
  [agent-grid/agentsmith](https://github.com/agent-grid/agentsmith).
  The [installer](../scripts/cloud-install.py) itself is part of your trust
  base. Obtain it through your normal source review or a trusted administrator.
  Never execute a script supplied by a dashboard, release mirror or pairing link.
- Choose an **exact stable tag** from an independent trusted release announcement
  or your administrator. Replace `vX.Y.Z` in the examples. Only releases with
  Cloud attestations and the `report` command work. There is no automatic
  selection of the latest release. Verify the approved version again on a new
  machine, which has no local history to detect a replay.

## Install and pair

The installer selects amd64 or arm64 on Linux, macOS or Windows. On success it
prints the verified tag and destination. **Stop on any error.** Run the remaining
commands only after a successful install. Substitute your configured HTTPS
origin without a trailing slash and choose a device alias you can share with
the workspace.

### Linux and macOS

```sh
python3 -I scripts/cloud-install.py vX.Y.Z
```

```sh
~/.agentsmith-cloud/agentsmith report pair --origin https://example.com --alias build-1 --mode personal
```

Check the matching code and destination workspace before you confirm. After
pairing, start the reporter in the foreground.

```sh
~/.agentsmith-cloud/agentsmith report run
```

### Windows PowerShell

```powershell
py -3 -I scripts/cloud-install.py vX.Y.Z
```

```powershell
& ~/.agentsmith-cloud/agentsmith.exe report pair --origin https://example.com --alias build-1 --mode personal
```

Check the matching code and workspace before confirming. Then start reporting.

```powershell
& ~/.agentsmith-cloud/agentsmith.exe report run
```

Use `report status` to check the local pairing. For a CI machine, review
`report pair --help` and choose `--mode ci` and the intended runners when
pairing. Only use the verified executable at the path above.

## Upgrade or repair

Stop the reporter. Repeat the install command with a newer approved stable tag.
After success, restart `report run`. This path never starts a downloaded program,
automatically updates it or invokes the self-hosted dashboard upgrade flow.

The installer locks the directory, verifies the staged file, records the highest
verified version and digest in `~/.agentsmith-cloud/release.txt`, then atomically
replaces the executable. It refuses a lower version, different bytes for the
same tag, a malformed record or an existing executable without a record. If
replacement fails, for example because the Windows executable is still in use,
the earlier file can remain while the record has advanced. Fix the cause and
retry the **same tag** or a newer one. Retrying the same version also repairs
a missing binary. Keep the record and directory private, including inherited
Windows permissions. Deleting or rolling back local state defeats this
protection. An attacker with write access as this user can replace the program.

If verification fails, check repository access, the exact tag, the version of
`gh` and the status of the Release workflow. An unsigned release, an outage
or a partially published release must wait. Never switch to a checksum-only
download or disable system security controls.

## What gets signed

The [Release workflow](../.github/workflows/release.yml) uses its existing
tag push and main ancestry check. After GoReleaser publishes, the
[release helper](../scripts/cloud-release.py) hashes the six local standalone
binaries and checks their names, platforms and digests against the build
metadata and `checksums.txt`. A pinned [GitHub action](https://github.com/actions/attest)
signs one SLSA build provenance statement with all six subjects and the digest
of `checksums.txt`. No project signing key is stored. Assets can be visible
before the attestation is available.

The installer uses [gh attestation verify](https://cli.github.com/manual/gh_attestation_verify)
on the downloaded bytes. It requires GitHub's Actions OIDC issuer, the
`agent-grid/agentsmith` repository, the exact `.github/workflows/release.yml`
certificate identity at the chosen tag, the matching source ref and a
GitHub-hosted runner. It independently matches the staged SHA-256 to the
signed subject for this OS and architecture. A digest for another subject
in the same statement cannot authorize a renamed download.

This proves release provenance. It relies on the maintainers protecting main,
the release workflow and version tags against unauthorized creation or movement.
It does not provide Apple notarization, Windows Authenticode or protection
against compromise of a trusted builder. The self-hosted installers and
dashboard distribution are unchanged.

## Release checks for maintainers

Before cutting a tag, confirm that [GitHub artifact attestations](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations)
are available to the repository. Private and internal repositories require
GitHub Enterprise Cloud. Keep the version tag rules and workflow guards in
place. Run the offline tests from the checkout root.

```sh
python3 -I -B scripts/cloud-install_test.py
```

They use local fixtures and a simulated GitHub CLI. For an actual release,
wait for the attestation step, inspect the seven signed subjects on GitHub,
then use the exact tag in a clean account on each supported platform before
announcing it. If signing failed after publication, withhold the release from
Cloud users and investigate the workflow. Never sign a downloaded replacement
or a pull request build.
