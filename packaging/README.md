# Packaging and releases

Releases are built by [GoReleaser](https://goreleaser.com) from `.goreleaser.yaml` and published by `.github/workflows/release.yml` when a `v*` tag is pushed.

## What a release contains

| Artifact | Used by |
|---|---|
| `agentsmith-<os>-<arch>` for darwin and linux, amd64 and arm64 (raw static binaries) | `scripts/install.sh`, which downloads exactly these names |
| `checksums.txt` (`<sha256>  <file>` lines for every artifact) | `install.sh` refuses to install a binary whose hash is missing or different |
| `install.sh` | `curl -fsSL https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh \| sh` |
| `agentsmith_<version>_<os>_<arch>.tar.gz` (binary, LICENSE, README) | the Homebrew cask |
| `.deb` and `.rpm` (binary at `/usr/bin/agentsmith`) | `dpkg -i` / `rpm -i`; they enable or start no service |

The version stamped into the binary (`agentsmith version`) is `git describe --tags --always --dirty`, the same string `make dist` uses.

## Cut a release

1. Make sure `main` is green in CI.
2. Tag and push:

   ```sh
   git tag -a v0.1.0 -m "v0.1.0"
   git push origin v0.1.0
   ```

3. The Release workflow runs the tests, then GoReleaser builds everything and creates the GitHub release with the artifacts above. Tags with a pre-release suffix (`v0.2.0-rc.1`) are marked as pre-releases.
4. Check the release page, then try the installer against it on a scratch machine:

   ```sh
   curl -fsSL https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh | sh
   agentsmith version
   ```

To build the same artifacts locally without publishing:

```sh
goreleaser check
goreleaser release --snapshot --clean    # output in dist/
```

`make dist` remains the quick path for a dashboard's own `/dl` directory: four binaries, `checksums.txt` and `install.sh`, nothing else.

## Switch on the Homebrew tap

The `homebrew_casks` section targets the tap repository `agent-grid/homebrew-tap` with `skip_upload: true`, so releases build the cask but do not push it. When the repositories are public:

1. Create `agent-grid/homebrew-tap` (public, with a default branch).
2. Create a fine-grained token with `Contents: read and write` on that repository only, and add it to this repository's Actions secrets as `HOMEBREW_TAP_GITHUB_TOKEN`.
3. In `.goreleaser.yaml`, under `homebrew_casks`, remove `skip_upload: true` and add to `repository`:

   ```yaml
   token: "{{ .Env.HOMEBREW_TAP_GITHUB_TOKEN }}"
   ```

4. In `.github/workflows/release.yml`, pass the secret to the GoReleaser step:

   ```yaml
   env:
     GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}
     HOMEBREW_TAP_GITHUB_TOKEN: ${{ secrets.HOMEBREW_TAP_GITHUB_TOKEN }}
   ```

5. Cut a release. Users then install with `brew install --cask agent-grid/tap/agentsmith`.

The binaries are not signed or notarized; the cask clears the quarantine flag after install so macOS runs them.

## Before publishing .deb and .rpm

`nfpms.maintainer` in `.goreleaser.yaml` is a placeholder (`maintainers@example.com`). Set a real project address before announcing the packages. A hosted apt or yum repository is out of scope for v0 (SPEC.md §12); attach the packages to the GitHub release and install them by file.
