# Packaging and releases

Releases are built by [GoReleaser](https://goreleaser.com) from `.goreleaser.yaml`. An operator starts `release.yml` on `main` by hand; pushing a tag starts nothing. Its tests, its publishing job and its signing job each run on a new Azure VM that is made for that one job and deleted afterwards. The tests can't write to the repository.

## What a release contains

| Artifact | Used by |
|---|---|
| `agentsmith-<os>-<arch>` for darwin and linux, amd64 and arm64 (standalone binaries built without cgo) | `scripts/install.sh`, which downloads exactly these names, and the dashboard's `/dl` |
| `agentsmith-windows-<arch>.exe` and `agentsmith_<version>_windows_<arch>.zip` for amd64 and arm64 | The dashboard serves the executables to Windows agents. The ZIP is for manual downloads. |
| `checksums.txt` (`<sha256>  <file>` lines for every artifact) | The installers refuse to run an executable whose hash is missing or different |
| `checksums.txt.sig` (the version, the commit and the SHA-256 of `checksums.txt`, signed) | `release-sign verify`, and later the server's own updates (SPEC.md §9.2). The installers don't check it |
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

The `v0.1.*` versions are released from the branch `release/v0.1`, all others from `main`. The workflow refuses a tag on the wrong one, and a `v0.1.*` tag on a commit that is also on `main`, such as any from before the branch was made.

Three rights are needed: organization admin for the runner registration, repository admin for the tag, and write access for `gh`, which starts and cancels runs and publishes the draft. `CONF` is your settings file ([Release VMs](#release-vms)), `VM` stands for `python3 scripts/release-vm/release_vm.py --config "$CONF"`, and `TOKEN` for a command that prints the token, so that it is in no argument.

The order matters. A tag push runs the `release.yml` of the *tagged* commit, and older commits have one that starts on tag pushes. So **the Release workflow stays disabled except while you use it**, and the tag is pushed while it is disabled.

1. **Before.** The commit is green in CI. `VM status` exits 0. Don't merge `release/v0.1` back into `main` before a release from it: its commits would then be on `main` too, and the workflow refuses them. The runner group `agentsmith-release` admits only this repository, and only `release.yml` at `refs/heads/main`. Read that list again after every change to the group, because a change can clear it:

   ```sh
   gh api orgs/ORG/actions/runner-groups/GROUP_ID \
     --jq '{visibility, allows_public_repositories, restricted_to_workflows, selected_workflows}'
   gh api orgs/ORG/actions/runner-groups/GROUP_ID/repositories --jq '.repositories[].full_name'
   gh api orgs/ORG/actions/runner-groups/GROUP_ID/runners --jq .total_count      # 0
   ```

   Whoever may register runners in the organization could add one with our labels. So `VM run` reads the group again while the job waits, and goes on only when it is empty. It registers our runner and checks that it is alone, until the job has ended. As soon as the job starts, it compares the runner's name and id with ours. It also looks at the run's other jobs. If another runner is in the group or had a job, it cancels the run at once and says so. Nothing looks between two commands, so start each one right after the one before: it finds out what happened in between. Give each command once per run: a job that has had a runner looks to a second one like a job that was taken. **If another runner had a job, treat all that the job could read as exposed, and stop: no second try before that is cleared up. For the job `sign` that is the release key: [change it](#the-release-key).** If it says that the run is not cancelled, run the command that it prints.

2. **Trial**, before there is a tag:

   ```sh
   gh workflow enable release.yml
   gh workflow run release.yml --ref main -f release_commit='<sha>'
   gh run list --workflow release.yml --limit 1          # the RUN_ID
   TOKEN | VM run build --run RUN_ID
   ```

   It runs the tests, builds a snapshot, and prints the proof for each binary. The snapshot has the release's configuration, targets and flags. Only the version differs: the binaries say what `git describe` says (`v0.1.2-4-g…`), and the packages have the next patch version with `-snapshot`. The files stay a day as the artifact `release-trial-…`. On a public repository anyone signed in to GitHub can download them. Start the workflow with no inputs to try the current commit of `main`.
3. **Upgrade test** with the files of that trial. `SHA256` is the last line under `checksums.txt` in the trial's log. The token here is an ordinary one that can read the repository:

   ```sh
   gh auth token | VM run --upgrade --run RUN_ID --checksums SHA256
   ```

   A new VM installs the previous release with the public installer, as a dashboard and an agent, upgrades both to the trial's files, and checks the version, the services and the database.
4. **Tag**, while the workflow is disabled:

   ```sh
   gh workflow disable release.yml
   git tag -a '<new version>' -m '<new version>' '<sha>' && git push origin '<new version>'
   gh run list --commit '<sha>' --event push             # no Release run
   ```

   Tag and push in one line, so that a failed tag pushes nothing, such as one left from an earlier try.
5. **Build the release as a draft, and sign it.** Start each command only once the one before is through; the script refuses before that. `publish` here only uploads: nothing becomes public in this step. `NUMBER` is the one that `run build` printed: "the job test runs on NAME, runner NUMBER". `NUMBER2` is the one that `run publish` printed. With a wrong one the run is cancelled.

   ```sh
   gh workflow enable release.yml
   gh workflow run release.yml --ref main -f release_tag='<new version>' -f release_commit='<sha>' -f publish=true
   gh run list --workflow release.yml --limit 1
   TOKEN | VM run build --run RUN_ID
   TOKEN | VM run publish --run RUN_ID --tested-by NUMBER
   TOKEN | VM run sign --run RUN_ID --tested-by NUMBER --built-by NUMBER2 \
     --tag '<new version>' --commit '<sha>' --checksums SHA256
   gh workflow disable release.yml
   ```

   The release job uploads a draft, proves its files and compares them with what GitHub holds. If anything fails, it deletes the draft. `run sign` takes the release run when it has ended, and `SHA256` from the last line under `checksums.txt` in the log of the `release` job. It makes the VM first and starts a second run of the workflow, "Sign …", once its runner is online and the only one in the group. **Never start that run yourself:** its job has the release key, and must not wait for a runner. It adds `checksums.txt.sig` to the draft. If that fails, the draft stays without it and can't be published: give the `run sign` command again. If the job succeeded and only something after it failed, such as deleting the VM, the draft is signed: don't sign again, clean up (step 7) and go on. If anything goes wrong, the script looks for that run and cancels it. If it says that a run may be waiting for a runner, cancel it at once. If the VM dies in between, the draft stays: only people with write access see it, and the next run for the tag deletes it. To delete it by hand (this never deletes a published release):

   ```sh
   GITHUB_TOKEN=$(gh auth token) GITHUB_REPOSITORY=ORG/REPO RELEASE_TAG='<new version>' python3 scripts/release-draft.py delete
   ```

6. **Make it public.** Only if all three `VM run` commands exited 0. Compare the runner of each job with the name and number that `VM run` printed:

   ```sh
   gh api repos/ORG/REPO/actions/runs/RUN_ID/jobs --jq '.jobs[] | [.name, .conclusion, .runner_name, .runner_id]'
   ```

   Do the same for the run that signed (`run sign` printed its number), and check that no other run of the workflow had a `sign` job.

   Then download the draft to a new directory, check the signature and publish it. `SHA256` is the last line under `checksums.txt` in the log of the `release` job:

   ```sh
   gh release download '<new version>' --repo ORG/REPO --dir proven
   go run ./scripts/release-sign verify proven '<new version>' '<sha>' &&
   GITHUB_TOKEN=$(gh auth token) GITHUB_REPOSITORY=ORG/REPO RELEASE_TAG='<new version>' RELEASE_COMMIT='<sha>' \
     python3 scripts/release-draft.py publish proven SHA256
   ```

   It refuses unless the files are exactly those that the job proved and the draft holds, and unless there is a signature for them. Whether that signature is good only the line before says, so don't leave it out.

   **Without a key** the sign job fails on purpose. Only then is this step allowed although `VM run sign` did not exit 0: the other two must have, and the release job must have succeeded. Leave out the line with `release-sign verify`, and add `--unsigned` after `SHA256`. No server will install such a release by itself.

   It reads the tag from GitHub once more: when that is no longer the released commit, it deletes the draft. `releases/latest` (the README's one-line install) moves only to the highest version, and never to a pre-release such as `v0.2.0-rc.1`.

7. **After.** `VM status` exits 0. If not, `VM sweep`, and `TOKEN | VM sweep --registrations` after a killed run.
8. Check the exact tag you cut, not "latest" (which skips pre-releases). Download it as in step 6, to a new `proven` directory, verify it, and install from it on a scratch machine through a local server:

   ```sh
   (cd proven && sha256sum -c --ignore-missing checksums.txt)   # shasum -a 256 on macOS
   python3 -m http.server 8000 --bind localhost --directory proven &
   AGENTSMITH_BASE_URL=http://localhost:8000 AGENTSMITH_INSTALL_DIR="$(mktemp -d)" sh proven/install.sh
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

### The release key

One Ed25519 key signs every release. Its private half is only in the secret `RELEASE_SIGNING_KEY` of the environment `release-signing`, its public half in `keys` in [`internal/release`](../internal/release/release.go). SPEC.md §9.2 has the rules.

1. **The environment first.** It admits the branch `main` only and has no reviewer. Until it exists, start no release: GitHub makes a missing environment by itself when a job names it, without any rule.

   ```sh
   printf '%s' '{"deployment_branch_policy":{"protected_branches":false,"custom_branch_policies":true}}' |
     gh api -X PUT repos/ORG/REPO/environments/release-signing --input -
   gh api -X POST repos/ORG/REPO/environments/release-signing/deployment-branch-policies -f name=main -f type=branch
   gh api repos/ORG/REPO/environments/release-signing/deployment-branch-policies --jq '[.branch_policies[] | [.name, .type]]'   # [["main","branch"]]
   ```

2. **The key**, in one step straight into the secret. The private half is shown nowhere and there is no copy. The public half is printed.

   ```sh
   go run ./scripts/release-sign keygen | gh secret set RELEASE_SIGNING_KEY --repo ORG/REPO --env release-signing
   ```

3. **The public half** goes into `keys` with a pull request. Until it is merged, the sign job refuses: nobody could check what it signs.

**To change the key:**

1. Make the new one as above, but into the secret `RELEASE_SIGNING_KEY_NEXT` of the same environment.
2. Add its public half to `keys`, beside the old one, and release that. The old key signs this release.
3. Once every server runs it, let the `sign` job read the new secret, and take out the old public half and the old secret. A server that missed step 2 refuses what comes after, and needs one version by hand.

**If the key is lost or stolen:** switch off automatic updates, delete the secret, make a new key with its public half in place of the old one, and install the next version by hand once.

### Release VMs

[`release_vm.py`](../scripts/release-vm/release_vm.py) makes one VM for one job. SPEC.md §11 (Releases) has the rules it keeps.

| Command | What it does |
|---|---|
| `run build --run ID`, `run publish --run ID --tested-by NUMBER`, `run sign --run ID --tested-by NUMBER --built-by NUMBER --tag TAG --commit SHA --checksums SHA256` | One VM for the job that waits in that run. For `sign`: for a new run that it starts itself, after the release `ID`. Deletes it, prints the VM-minutes used, and exits 0 only if the job succeeded and everything is gone. A disk that is left without our tag is named, for you to delete by hand. Don't leave the terminal paused with Ctrl-S: that can hold up the deletion. |
| `run --upgrade --run ID --checksums SHA256` | The upgrade test. No runner, no secret on the VM. |
| `run --probe` | Sends a harmless marker the way the registration is sent, and reports where the VM can still find it. Run it after every change to the script or the Azure setup, and look for the marker in the activity log and the deployment history yourself. |
| `sweep` | Deletes what is past its end time, for when `run` was killed. `--all` takes running VMs too, `--registrations` also removes runners without a VM from GitHub. |
| `status` | Lists the resource group. Exits 0 only when nothing but the fixed network is there. |

**Settings.** Copy [`example.env`](../scripts/release-vm/example.env) to a place outside the repository. The resource group holds nothing else, is tagged `agentsmith-role=release`, and has one virtual network whose subnet has a security group with a rule that denies all inbound traffic. The script checks both.

**Tokens.** `run build`, `run publish`, `run sign` and `sweep --registrations` need a fine-grained token with only the organization permission *Self-hosted runners: read and write*. Pass it on standard input or with `--token-fd N`. It can't start or cancel a run: for that the script uses the login of `gh`. Azure access is the login of `az`.

**A newer runner.** `run` refuses to start when GitHub has released a newer runner than the pinned one, and says which two lines to change.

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

4. In `.github/workflows/release.yml`, pass the secret to the GoReleaser step of the release job:

   ```yaml
   env:
     GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}
     HOMEBREW_TAP_GITHUB_TOKEN: ${{ secrets.HOMEBREW_TAP_GITHUB_TOKEN }}
   ```

5. Cut a release. Users then install with `brew install --cask agent-grid/tap/agentsmith`.

## Before publishing .deb and .rpm

`nfpms.maintainer` in `.goreleaser.yaml` is the project's public contact address. A hosted apt or yum repository is out of scope for v0 (SPEC.md §12); attach the packages to the GitHub release and install them by file.
