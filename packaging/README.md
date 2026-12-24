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

In the commands below `<new version>` is the version being released, such as `v0.1.3`, and `<sha>` is the full commit SHA that step 1 prints. Replace both everywhere. The tag command in step 3 fails, and pushes nothing, if a placeholder is left in.

1. Choose the commit once, and make sure it passed CI. A push to `release/v0.1` starts no CI: the green run is the one of the pull request into `release/v0.1`. Fetch, and note the SHA of the branch head. This is `<sha>` from here on; don't fetch again later.

   ```sh
   git fetch origin
   git rev-parse origin/release/v0.1            # <sha>: the commit to tag
   ```

   A squash merge makes a new commit, so compare its tree with the tree CI ran on. The two ids must be the same:

   ```sh
   git rev-parse '<sha>^{tree}'
   git rev-parse '<commit CI ran on>^{tree}'    # the pull request's last tested commit
   ```

   If the tested commit is missing locally (the branch was deleted after the merge), `git fetch origin pull/<number>/head` gets it. If the trees differ, or the pull request was behind the branch when CI ran, start **CI** (`ci.yml`) by hand from the Actions tab on `release/v0.1`, check that the run is for `<sha>`, and wait for `test`, `policy` and `release-snapshot`.
2. Check that the version does not exist yet, locally or on origin. This prints "free" only then:

   ```sh
   refs=$(git ls-remote --tags origin '<new version>') && test -z "$(git tag -l '<new version>')$refs" && echo free
   ```

   If only a local tag is left from an earlier try, delete it with `git tag -d '<new version>'` and check again. Never move a tag that is on origin.
3. Tag `<sha>`, not whatever is checked out, and push the tag. One line, so that a failed tag pushes nothing. The push alone starts nothing:

   ```sh
   git tag -a '<new version>' -m '<new version>' '<sha>' && git push origin '<new version>'
   ```

   `releases/latest` (the README's one-line install) skips pre-releases, so a version with a suffix such as `-rc.1` never becomes the one it installs.
4. Run **Release** from the Actions tab. Select `main`, enter `<new version>` as `release_tag` and `<sha>` as `release_commit`, and select `publish`. Leave `publish` off for a read-only test and a GoReleaser snapshot without a release. The workflow checks that the tag is annotated and resolves to that commit, runs the tests, then GoReleaser builds everything and creates the GitHub release with the artifacts above. Tags with a pre-release suffix (`v0.2.0-rc.1`) are marked as pre-releases.
5. Check the version you just released, not "latest" (which skips pre-releases). Start with an empty `dist`: `gh release download` stops at a file that already exists, and the lines after it would then check the old files. Download it, verify it, and install from it on a scratch machine through a local server:

   ```sh
   gh release download '<new version>' --repo agent-grid/agentsmith --dir dist \
     --pattern 'agentsmith-*' --pattern checksums.txt --pattern install.sh --pattern install.ps1
   (cd dist && sha256sum -c --ignore-missing checksums.txt)   # shasum -a 256 on macOS
   python3 -m http.server 8000 --bind localhost --directory dist &
   AGENTSMITH_BASE_URL=http://localhost:8000 AGENTSMITH_INSTALL_DIR="$(mktemp -d)" sh dist/install.sh
   ```

   Once the repository is public, the direct path works too:

   ```sh
   curl --proto '=https' -fsSL \
     'https://github.com/agent-grid/agentsmith/releases/download/<new version>/install.sh' | AGENTSMITH_VERSION='<new version>' sh
   ```

CI's `release-snapshot` job builds a snapshot the same way, on this line for pull requests that touch the release or installer files and for runs started by hand, and runs `sh scripts/check-release.sh dist` on it: the six raw binaries, the installers, their checksums, and an install through a local HTTP server.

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
