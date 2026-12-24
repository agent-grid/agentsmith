# Packaging and releases

Releases are built by [GoReleaser](https://goreleaser.com) from `.goreleaser.yaml`. This release line (v0.1) has no release workflow of its own: pushing a `v*` tag on it starts nothing. A maintainer starts the Release workflow of `main` (`.github/workflows/release.yml` there) for the tag; it builds this tree and publishes the release, and it never runs on a GitHub-hosted runner. See `packaging/README.md` on `main` for how that workflow runs.

## What a release contains

| Artifact | Used by |
|---|---|
| `agentsmith-<os>-<arch>` for darwin and linux, amd64 and arm64 (standalone binaries built without cgo) | `scripts/install.sh`, which downloads exactly these names, and the dashboard's `/dl` |
| `agentsmith-windows-<arch>.exe` and `agentsmith_<version>_windows_<arch>.zip` for amd64 and arm64 | The dashboard serves the executables to Windows agents. The ZIP is for manual downloads. |
| `checksums.txt` (`<sha256>  <file>` lines for every artifact) | The installers refuse to run an executable whose hash is missing or different |
| `install.sh` and `install.ps1` | The dashboard serves each installer. `install.sh` also installs directly from GitHub once the repository is public. |
| `agentsmith_<version>_<os>_<arch>.tar.gz` (binary, LICENSE, THIRD_PARTY_NOTICES.md, README) | the Homebrew cask |
| `.deb` and `.rpm` (binary at `/usr/bin/agentsmith`) | `dpkg -i` / `rpm -i`; they enable or start no service |

**Licence files.** The `.tar.gz` and `.zip` archives carry `LICENSE`, `THIRD_PARTY_NOTICES.md` and `README.md`, and the `.deb` and `.rpm` install them under `/usr/share/doc/agentsmith/`. The standalone binaries and `.exe` files that the installers and `/dl` serve carry none of them; the same files are in the repository and in each release's archives. `THIRD_PARTY_NOTICES.md` also covers the bundled web fonts (SIL Open Font License).

The version stamped into the binary (`agentsmith version`) is the `git describe` string (`v0.1.0` on a tag), the same one `make dist` uses for a clean checkout.

## Deploy a release to a dashboard

New machines install from the dashboard, which serves `/install.sh`, `/install.ps1`, and `/dl/*` from `<data-dir>/dist/`. The data directory is `~/.agentsmith/server` of the account that runs the dashboard, `/var/lib/agentsmith` when it runs as root, or whatever `--data-dir` says. Put the six binaries, `checksums.txt` and both installers there, either from a release:

```sh
gh release download v0.1.0 --repo agent-grid/agentsmith --dir dist \
  --pattern 'agentsmith-*' --pattern checksums.txt --pattern install.sh --pattern install.ps1
```

(the GitHub CLI needs access while the repository is private), or from a source build with `make dist`. Then:

```sh
mkdir -p ~/.agentsmith/server/dist
cp dist/agentsmith-* dist/checksums.txt dist/install.sh dist/install.ps1 ~/.agentsmith/server/dist/
```

## Cut a release

1. Make sure the commit you are about to tag passed CI. A push to `release/v0.1` starts no CI: the green run is the one of the pull request into `release/v0.1`. A squash merge makes a new commit, so compare the trees. The two ids must be the same:

   ```sh
   git fetch origin
   git rev-parse 'origin/release/v0.1^{tree}'   # the branch head
   git rev-parse '<commit CI ran on>^{tree}'    # the pull request's last tested commit
   ```

   If they differ, or the pull request was behind the branch when CI ran, start **CI** (`ci.yml`) by hand from the Actions tab on `release/v0.1` and wait for `test` and `policy`.
2. Tag that commit by its SHA, not by whatever is checked out, and push the tag. The push alone starts nothing:

   ```sh
   git fetch origin
   sha=$(git rev-parse origin/release/v0.1)
   echo "$sha"                                   # the commit whose CI was green
   git tag -a v0.1.3 -m "v0.1.3" "$sha"
   git push origin v0.1.3
   ```

   `releases/latest` (the README's one-line install) skips pre-releases, so the first tag must be a release such as `v0.1.0`, not an `-rc`.
3. Run **Release** from the Actions tab. Select `main`, enter the tag as `release_tag` and the full SHA printed above as `release_commit` (the same as `git rev-parse 'v0.1.3^{commit}'`), and select `publish`. Leave `publish` off for a read-only test and a GoReleaser snapshot without a release. The workflow checks that the tag is annotated and resolves to that commit, runs the tests, then GoReleaser builds everything and creates the GitHub release with the artifacts above. Tags with a pre-release suffix (`v0.2.0-rc.1`) are marked as pre-releases.
4. Check the exact tag you cut, not "latest" (which skips pre-releases). Download it as above, verify it, and install from it on a scratch machine through a local server:

   ```sh
   (cd dist && sha256sum -c --ignore-missing checksums.txt)   # shasum -a 256 on macOS
   python3 -m http.server 8000 --bind localhost --directory dist &
   AGENTSMITH_BASE_URL=http://localhost:8000 AGENTSMITH_INSTALL_DIR="$(mktemp -d)" sh dist/install.sh
   ```

   Once the repository is public, the direct path works too:

   ```sh
   curl --proto '=https' -fsSL \
     https://github.com/agent-grid/agentsmith/releases/download/v0.1.0/install.sh | AGENTSMITH_VERSION=v0.1.0 sh
   ```

CI's `release-snapshot` job builds a snapshot the same way, on every push to `main` and on pull requests that touch the release or installer files, and runs `sh scripts/check-release.sh dist` on it: the six raw binaries, the installers, their checksums, and an install through a local HTTP server.

To build the same artifacts locally without publishing:

```sh
goreleaser check
goreleaser release --snapshot --clean    # output in dist/
```

## Switch on the Homebrew tap

The `homebrew_casks` section targets the tap repository `agent-grid/homebrew-tap` with `skip_upload: true`, so releases build the cask but do not push it. Before switching it on:

1. Check the generated cask with Homebrew on a Mac: build a snapshot, then `brew install --cask ./dist/homebrew/Casks/agentsmith.rb` and `brew audit --cask --strict` on it in a scratch tap.
2. The binaries are not signed or notarized, so macOS may refuse to run a cask-installed `agentsmith` until the quarantine flag is cleared. The cask has no hook for that. Until the binaries are notarized, point macOS users at `install.sh`, which clears the flag, or document `xattr -d com.apple.quarantine "$(brew --prefix)/bin/agentsmith"`.

Then:

1. Create `agent-grid/homebrew-tap` (public, with a default branch).
2. Create a fine-grained token with `Contents: read and write` on that repository only, and add it to this repository's Actions secrets as `HOMEBREW_TAP_GITHUB_TOKEN`.
3. In `.goreleaser.yaml`, under `homebrew_casks`, remove `skip_upload: true` and add to `repository`:

   ```yaml
   token: "{{ .Env.HOMEBREW_TAP_GITHUB_TOKEN }}"
   ```

4. In `.github/workflows/release.yml` on `main`, pass the secret to the GoReleaser step of the release job:

   ```yaml
   env:
     GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}
     HOMEBREW_TAP_GITHUB_TOKEN: ${{ secrets.HOMEBREW_TAP_GITHUB_TOKEN }}
   ```

5. Cut a release. Users then install with `brew install --cask agent-grid/tap/agentsmith`.

## Before publishing .deb and .rpm

`nfpms.maintainer` in `.goreleaser.yaml` is the project's public contact address. A hosted apt or yum repository is out of scope for v0 (SPEC.md §12); attach the packages to the GitHub release and install them by file.
