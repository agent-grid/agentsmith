# Full setup and reference

The [README](../README.md) has the short version. This page has every step, flag and caveat: the cost math, the full dashboard setup, the security model, the CLI and building from source.

New to self-hosted runners? Start with [Self-hosted runners in 5 minutes](self-hosted-runners-in-5-minutes.md). How the pieces fit: [How Agent Smith works](how-it-works.md).

## What it is

Agent Smith is one standalone binary, `agentsmith` (built without cgo), with two roles. On each CI machine it supervises GitHub Actions self-hosted runners and reports machine stats; on one machine it hosts a dashboard for the whole fleet. GitHub's own runner still executes the jobs: Agent Smith puts runners on your machines and tells you whether they keep up, with utilization, queue time, per-machine speed and remaining capacity.

- Fleet health: machines online, busy and offline; CPU, memory, load and disk per machine.
- Every runner on every machine, live busy state, observed or managed.
- Jobs from the repos you watch, with the machine that ran them, queue time and duration.
- Benchmarks: the same job's median duration on each machine.
- A capacity estimate in merges per day, and the job minutes that ran outside your fleet.
- Add a machine with one pasted command.

## Why

Hosted CI is billed per minute. When AI agents open and merge pull requests all day, CI minutes grow with merges, not with headcount. We watched a CI bill go from under $100 to over $1,000 in one week.

CI does not need five nines or low latency. It needs cheap CPU and RAM, and enough of it to keep up with the merge rate.

A month has 43,800 minutes (730 hours × 60). A machine you pay a flat $10 a month for costs:

| Utilization | Busy minutes per month | Cost per busy minute | Same minutes at $0.006 per minute |
|---|---:|---:|---:|
| 100 % | 43,800 | $0.0002 | $262.80 |
| 50 % | 21,900 | $0.0005 | $131.40 |
| 10 % | 4,380 | $0.0023 | $26.28 |

$0.006 per minute is the list price of GitHub's standard two-core Linux x64 hosted runner at the time of writing; the table compares against that runner. Hosted prices change, and other sizes and architectures cost more or less; check [GitHub's runner pricing](https://docs.github.com/en/billing/reference/actions-runner-pricing) for current numbers. Even a box that sits idle 90 % of the time is cheaper per minute of CI than the per-minute rate, and you can run it on a machine you already have.

The catch is capacity. About 100 merges a day is one merge every 14 minutes or so. Two numbers decide whether a fleet keeps up:

1. **CI wall-clock under 10 minutes**, so each merge's checks finish before the next one lands.
2. **Fleet headroom**: spare runner time at your merge rate, including the busiest hour.

Those are the numbers the dashboard puts first.

## Full setup

You need one machine for the dashboard and one or more CI machines. The dashboard machine can also be a CI machine. Each CI machine installs itself from the dashboard, so the dashboard needs the release files first; the installer puts them there.

**What the dashboard machine needs.** macOS or Linux on x86_64 or arm64, root or an account that can use `sudo`, `curl`, and `sha256sum` or `shasum`. By default the dashboard listens only on [Tailscale](https://tailscale.com), a private, encrypted network between your machines: install it on the dashboard machine and on every CI machine. For HTTPS or another private network, see [Another address or HTTPS](#another-address-or-https). You don't need to check any of this by hand: the installer checks it all before it downloads anything, and says what to do when something is missing.

**Install the dashboard.** One line, as root or as an account that can use `sudo`; it is safe to re-run:

```sh
curl --proto '=https' -fsSL \
  https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh \
  | sh -s -- --server
```

`--proto '=https'` keeps curl on HTTPS for the request and every redirect GitHub answers with, and `-f` keeps an HTTP error page out of `sh`. A download cut off midway runs nothing: the installer starts only from its last line. The installer downloads the binary for this machine and the rest of the latest release (the other three binaries and `install.sh`) from GitHub, again over HTTPS only, and checks each file against the release's `checksums.txt` before it changes anything. The checksums come from the same release as the installer: they catch a damaged or mismatched download, not a tampered release. Signed checksums or release attestations are a later step. `latest` skips pre-releases, so the first tag must be a release such as `v0.1.0`, not an `-rc`. To pin a release, fetch its own `install.sh` and set `AGENTSMITH_VERSION`:

```sh
curl --proto '=https' -fsSL https://github.com/agent-grid/agentsmith/releases/download/v0.1.0/install.sh | AGENTSMITH_VERSION=v0.1.0 sh -s -- --server
```

For a script, or to read the installer before it runs, download it first. This form also exits with curl's own error code (22 for a 404) when the download fails, in every shell; the pipe above exits 0 then, after curl's error line:

```sh
curl --proto '=https' -fsSL -o install.sh https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh && sh install.sh --server
```

Anonymous downloads from GitHub work only once the repository is public.

**What it prints.** A header, seven numbered steps, then the URL, the admin password, and the next step. The admin password is shown when it's created and again at the end; it isn't stored anywhere you can read it back, so save it.

```text
Agent Smith: setting up the dashboard on this machine

[1/7] Checking this machine
[2/7] Downloading and verifying the release
[3/7] Preparing the dashboard's account
[4/7] Installing agentsmith
[5/7] Creating the dashboard
[6/7] Staging the release files new machines install from
[7/7] Starting the dashboard service

Done. The Agent Smith dashboard is running.

  Dashboard:  http://dash.example.com:7878
  Password:   (the admin password)

Next: open the dashboard, sign in, and click Connect GitHub.
```

When something is missing it stops before it downloads anything, with one line saying what and how to fix it, for example:

```text
agentsmith: error: Tailscale is installed but not connected. Nothing was downloaded.
  Connect it (run: sudo tailscale up, or sign in to the Tailscale app), then run this again.
  Or give the dashboard another address: ... | sh -s -- --server --listen ADDR --public-url URL (…/docs/setup.md#another-address-or-https).
```

Behind the seven steps, it creates the system account `agentsmith-server` (no login, no password, no sudo; home `/var/lib/agentsmith-server`) and runs `server init` as it, the first time only, bound to this machine's Tailscale address (the installer asks `tailscale ip -4` itself and passes `--listen <address>:7878 --insecure-http`, the same as `--tailscale`), so a re-run never resets the admin password. It puts the release files in the data directory `/var/lib/agentsmith-server/.agentsmith/server/dist/`, installs and starts the system service, and prints the URL and how to sign in.

### Install from source

With `git`, `make` and Go (see [Building from source](#building-from-source)):

```sh
umask 022 && git clone https://github.com/agent-grid/agentsmith && cd agentsmith
make dist && sh scripts/install.sh --server --from-dist dist
```

It takes the binary for this machine and the rest of the release from `dist/` and checks each file against `dist/checksums.txt`. `dist/`, every folder above it and its files must belong to root or you and be closed to group and others, or the installer refuses, since root installs from them.

### Another address or HTTPS

Pass `--listen ADDR --public-url URL` instead of the Tailscale default: an `https://` public URL for a dashboard behind TLS, or `--insecure-http` as well for plain HTTP on another encrypted overlay network. `--user NAME` runs the dashboard as an existing account. All of these apply to the first install only; a re-run keeps the dashboard's address. [Step by step](#step-by-step), step 3, has the details.

### Step by step

`sh scripts/install-server.sh` does the same as the installer from a clone but runs the dashboard as your own account; `--help` lists its options. Steps 1 to 5 are what both do, by hand; steps 6 to 9 come after either.

**1. Get the release files.** You need the four binaries (`agentsmith-darwin-amd64`, `agentsmith-darwin-arm64`, `agentsmith-linux-amd64`, `agentsmith-linux-arm64`), `checksums.txt` and `install.sh` in one directory, `dist/`. Either build them from a clone (Go and `make`, see [Building from source](#building-from-source)):

```sh
make dist
```

No release is published yet, so `make dist` is the way today. Once a release is published, you can download it instead. While the repository is private, that needs the GitHub CLI signed in with access to it:

```sh
gh release download --repo agent-grid/agentsmith --dir dist \
  --pattern 'agentsmith-*' --pattern checksums.txt --pattern install.sh
```

Once the repository is public, anonymous downloads from `https://github.com/agent-grid/agentsmith/releases/latest/download/` work too.

**2. Install the binary on the dashboard machine.** Pick the file for this machine (`darwin` or `linux`, `amd64` or `arm64`). The commands below install it only if its line in `checksums.txt` exists and matches; on macOS, use `shasum -a 256 -c` in place of `sha256sum -c`:

```sh
(cd dist &&
  grep ' agentsmith-linux-amd64$' checksums.txt > agentsmith.sha256 &&
  sha256sum -c agentsmith.sha256 &&
  sudo install -m 0755 agentsmith-linux-amd64 /usr/local/bin/agentsmith)
```

**3. Create the dashboard.** Run this as the OS account that will run the dashboard; pick one that no CI job runs as.

```sh
agentsmith server init --tailscale
```

`--tailscale` binds the dashboard to this machine's Tailscale address only. For another private network use `--listen ADDR` and `--public-url URL`. Plain HTTP beyond loopback needs your explicit opt-in: `--tailscale` records it, and for another encrypted overlay you pass `--insecure-http`. Without that opt-in or TLS (`--tls-cert`, `--tls-key` on `agentsmith server`), `server init` and `server run` refuse: the dashboard does not start. Init prints the dashboard URL and the admin password, once.

**4. Give the dashboard the files to serve.** The dashboard serves `/install.sh`, `/install.ps1` and `/dl/*` from `<data-dir>/dist/`. The data directory is `~/.agentsmith/server` of the account that runs the dashboard (`/var/lib/agentsmith` when it runs as root), unless you passed `--data-dir`:

```sh
mkdir -p ~/.agentsmith/server/dist
cp dist/agentsmith-* dist/checksums.txt dist/install.sh dist/install.ps1 ~/.agentsmith/server/dist/
```

Do the same after each upgrade, so new machines get the current version.

**5. Run it as a service.** Run this from the account that ran `server init`, so the service runs as that account:

```sh
sudo agentsmith service install server --user "$USER"
```

Open the URL that `server init` printed (for example `http://dashboard.example.com:7878`) and log in.

**6. Connect GitHub.** Settings → **Connect GitHub**. The binary ships with the shared read-only "Agent Smith CI" app, so there is nothing to set up: click **Copy code and open GitHub**, paste the code on GitHub and approve, and Settings shows your repos. Tick the ones to watch; each tick saves at once. Enter only a code you just requested on your own dashboard, never one someone sends you. The app is read-only (Actions, Administration and Metadata: read) and never registers runners; the provision token below stays the only way to do that.

**Let the dashboard create runners.** The app only reads, so registering a runner needs a token with **Administration: write** on that repo (for org runners, **Self-hosted runners: write**). Add machine asks for it when you tick **Also create a runner**: create a short-lived [fine-grained token](https://github.com/settings/personal-access-tokens/new) for just that repo and paste it. The dashboard uses it once to register the runner and then forgets it, unless you tick **Remember for next time**. To remember one ahead of time, pipe it to `agentsmith server github set-token --provision`. The GitHub card says whether one is remembered ("Can create runners"), with **Forget** (asks for the admin password). On the dashboard host, `agentsmith server github clear-token --provision` (or `--poll`) removes a stored token; delete it on GitHub too to revoke it.

To use your own GitHub App instead, open the GitHub card's ⋯ menu → **Use your own GitHub App**, paste its Client ID, then connect with it; you confirm the account once, and your current connection stays until you do. A `github_app_client_id` in `server.json` wins over both.

Whoever owns an app registration can, by creating a private key, act as any of its installations within the granted read permissions. Install it with "Only select repositories". If your org does not accept that trust, register your own app (device flow on, user-token expiration on, no webhook, no callback URL). On a dashboard that is already set up, paste its Client ID from the GitHub card's ⋯ menu → **Use your own GitHub App**, or set the `github_app_client_id` and `github_app_slug` keys in `<data-dir>/server.json` and restart the dashboard. On a first `server init` only, `--github-app-client-id ID --github-app-slug SLUG` does the same; once `server.json` exists, init refuses without `--force`, which also resets the admin password. Disconnect removes the connection from the dashboard only: revoke the grant under GitHub → Settings → Applications → Authorized GitHub Apps.

Without an app, use tokens, from the command line only (the card then reads "Connected with a token"). A fine-grained personal access token has one repository selection and one permission set, so least privilege takes two tokens:

- a **poll token**: `Actions: read` on the repos you want to watch, plus `Administration: read` if you want runner labels;
- an optional **provision token**: `Administration: write` on only the repos where the dashboard may register runners.

Pipe them in on the dashboard host (they are write-only):

```sh
agentsmith server github set-token < poll-token.txt
agentsmith server github set-token --provision < provision-token.txt
```

Then add repos to watch: with an app, tick them in the GitHub card; with tokens, type `owner/repo` in the GitHub card, or run `agentsmith server watch add acme/web`.

`agentsmith server doctor` lists the dashboard's facts in one `server.settings` line: the join URL, the GitHub App Client ID in effect and where it comes from, the sync interval and the job history import window.

**7. Add a machine.** Machines → **Add machine** shows a short command at once. To create a runner with the machine, see step 8 before you copy it. The dialog also shows the address the new machine must be able to reach. Run the command exactly as the dialog shows it, on the new machine, either as the regular account that should own the runners, or as root. It has one of these shapes, with `HOST` and `CODE` filled in:

```text
# plain http:// dashboard on an encrypted overlay
curl -fsS --connect-timeout 10 -x '' http://HOST:7878/join/CODE | sh
# https:// dashboard
curl -fsS --connect-timeout 10 https://HOST/join/CODE | sh
```

Run as root, the installer creates a system account `agentsmith` (no login, no password, no sudo, no admin group, home `/var/lib/agentsmith-agent`), enrolls as it and installs the agent's system service for it, so managed runners can run (they refuse root). It ends with:

```text
agentsmith: Installed: agent runs as 'agentsmith' (no sudo); runners will run as this account.
```

Add `| sh -s -- --user NAME` instead of `| sh` to use another existing account; one with sudo or doas rights, an admin or container group, SSH login keys, or the dashboard's own data is refused, and an `agentsmith` account the installer did not create is never taken over. Runner jobs can write the account's `~/.ssh/authorized_keys`, so add `DenyUsers agentsmith` to `sshd_config` on machines that run sshd. A machine enrolled as root by an earlier installer keeps an observe-only agent; [docs/agents.md](agents.md#move-a-root-agent-to-the-agentsmith-account) moves it to `agentsmith` without losing its state; the runners it observes keep running and are never touched (see #122). A machine that cannot reach the dashboard (for example one outside your tailnet) fails within 10 seconds: curl says it could not connect, and the full command and the installer say "Can't reach the dashboard at <url>. Is this machine on the same network (Tailscale)?". For a dashboard on a tailnet, the dialog shows how to join one (`curl -fsSL https://tailscale.com/install.sh | sh`, then `sudo tailscale up`).

The code in the link is the join token: single use, valid for 15 minutes (at most an hour; 10 minutes is suggested for one that creates a runner). Fetching the link spends nothing; only the enrollment does, and the dialog then says which machine joined and from which IP. Revoke an unused code from the same dialog. The script is the dashboard's `install.sh` with the dashboard URL and the code baked into line 2, so it refuses `--join`, `--upgrade`, `--join-token-file`, `--allow-http` and `AGENTSMITH_JOIN_TOKEN` with exit 2 (the code can only go to that dashboard). If the dialog shows the full command with "Short link off", the server's `dist/install.sh` is older than the binary: refresh `dist/`. A reverse proxy, CDN or `tailscale serve` in front of the dashboard may log full URLs; there, use the full command, which keeps the token out of the URL. The dialog shows it for a token with several uses or a lifetime over an hour, and in the older-`install.sh` case above; for a short link, run `agentsmith server token create --short` on the dashboard's machine, which prints the code on line 1, the short command on line 2 and the full command on line 3:

```sh
# https:// dashboard
if as_sh=$(curl -fsS --connect-timeout 10 --proto '=https' -L --max-redirs 0 -w '%{http_code}' '<server-url>/install.sh'); then case $as_sh in *200) printf '%s\n' "${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=asj_... sh -s -- --join '<server-url>';; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac; else case $? in 6|7|28) echo 'agentsmith: Can'\''t reach the dashboard at <server-url>. Is this machine on the same network (Tailscale)?' >&2;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2;; esac; false; fi
# plain http:// dashboard on an encrypted overlay
if as_sh=$(curl -fsS --connect-timeout 10 --noproxy '*' -L --max-redirs 0 -w '%{http_code}' '<server-url>/install.sh'); then case $as_sh in *200) printf '%s\n' "${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=asj_... sh -s -- --join '<server-url>' --allow-http;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac; else case $? in 6|7|28) echo 'agentsmith: Can'\''t reach the dashboard at <server-url>. Is this machine on the same network (Tailscale)?' >&2;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2;; esac; false; fi
```

The command fetches the whole installer into `as_sh` and runs it only after a final HTTP 200, so a failed, cut-off or redirected download runs nothing; any other answer prints one line and leaves your shell open. `-L --max-redirs 0` with the status check means the script can only come from the dashboard you named. For an `https://` dashboard `--proto '=https'` keeps curl on HTTPS; the installer keeps its own downloads on the dashboard's origin with no redirects, accepts only a final 200, and needs curl for them. For a plain `http://` dashboard the command adds `--allow-http`, and `--noproxy '*'` keeps the download on the overlay instead of any configured proxy; the installer does the same for its own downloads (curl `--noproxy '*'`, or wget `--no-proxy`). The new machine needs no GitHub access: the script downloads `agentsmith` from the dashboard, checks its SHA-256, enrolls the machine and installs the agent service. The machine shows up within 15 seconds.

The agent runs as a system service when the binary is in a root-owned directory (`/usr/local/bin`, installed with sudo) and sudo runs the service install without a password. If sudo declines, the installer says so and installs a user service. Otherwise it runs as a user service: on Linux, a machine administrator runs `sudo loginctl enable-linger <runner-user>` once, with `<runner-user>` replaced by the runner account's name, so it survives logout (the runner account itself has no sudo); on macOS it runs while that user is logged in.

The pasted command leaves the join token in your shell history: a short code is dead once the machine has joined, or after 15 minutes. The full command's token is single-use and valid for an hour by default; to keep it out of history, remove only `AGENTSMITH_JOIN_TOKEN=asj_...` from the generated command and keep everything else, including `--allow-http` if it is there. The installer then asks for the token without echoing it:

```sh
as_sh=$(curl -fsS --proto '=https' -L --max-redirs 0 -w '%{http_code}' '<server-url>/install.sh') && case $as_sh in *200) printf '%s\n' "${as_sh%200}" | sh -s -- --join '<server-url>';; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac
```

**8. Give it a runner.** Either create it with the machine, or add it later on the machine itself.

With the machine: in Machines → **Add machine**, open **Options** and tick **Also create a runner**. Pick the repo (it must be watched), and set the count and the **Role label**. Choose `size-s` for the example below. Leaving it blank uses the current default, `ci`. Then click **New command**: the command shown when the dialog opened creates no runner, the new one does. The dashboard registers the runner with GitHub, so it needs a token with `Administration: write` on the repo: without a remembered one, the dialog asks for it (step 6) and uses it once; with tokens only and no provision token, the poll token is used.

Later, on the machine: run this with a registration token on stdin:

```sh
gh api -X POST repos/acme/web/actions/runners/registration-token --jq .token \
  | agentsmith runner add --repo acme/web --labels size-s --token -
```

**Let the dashboard add runners to this machine later.** A machine takes runner orders from the dashboard only for the repos a person at the machine allowed, in a root-owned file the dashboard can't change:

```sh
sudo agentsmith agent provision allow acme/web --labels size-s   # one repo, role size-s (or a whole owner: acme)
agentsmith agent provision list                   # what this machine accepts
sudo agentsmith agent provision deny acme/web
```

**What it allows, and how to undo it.** `allow acme/web --labels size-s` lets the dashboard add runners to this machine for `acme/web` only, each with the role `size-s` (`--labels` lists every role the repo accepts; `ci` when you leave it out). It allows nothing else: the dashboard still can't run commands, change this list or add runners for other repos. `sudo agentsmith agent provision deny acme/web` takes it back; runners already added stay until you remove them. The dashboard shows each machine's state on Machines ("Watch only: this machine doesn't accept new runners from the dashboard"), on the machine page and, when jobs wait for runners an idle machine could host, in the waiting explanation, with the applicable command and instructions.

Allowing a whole owner (`acme`) trusts every repo admin in it; allowing `acme/web` trusts only that repo's admins. To allow it while joining, add `--provision-allow acme/web` (comma-separated entries) to the install command; the installer applies it as root and prints "This machine will accept runner orders for: …". New entries accept `ci`. To allow `size-s` or `size-m`, use the explicit allow command above and include any roles you want to keep. Without the allowlist the agent takes no orders at all. A root agent never takes orders.

Two failures look alike but are not:

- **The dashboard cannot get a registration token** (no provision token with an app connection, or the token lacks `Administration: write` on the repo, or the repo is no longer watched). The join fails before enrolling: the machine does not join and the code is not spent. Fix the token, then run the same command again before it expires, or make a new one.
- **The runner fails to set up on the machine** after the machine enrolled. The installer still installs the agent service, says so, and exits non-zero. Add the runner with the command above.

**9. Check that it takes a job.** Check that the machine shows Online on the dashboard's Machines page and picks up the next job that targets its labels.

## Install the Windows agent

**Preview:** the Windows install path is not yet verified on a fresh machine ([#324](https://github.com/agent-grid/agentsmith/issues/324)).

Use Windows 11 or Windows Server 2022 or later and an elevated 64-bit Windows PowerShell. Use your dashboard URL in place of `https://dash.example.com`. Its dist must contain `checksums.txt`, the Windows executables and, for the script path, `install.ps1`.

### Install from Add machine

Machines > Add machine has **macOS/Linux** and **Windows** tabs sharing one invitation: the same single-use code, expiry (15 minutes by default) and Revoke control. Switching tabs creates no new token. On the Windows machine, open PowerShell with **Run as administrator** and paste the copied command. Windows PowerShell 5.1 is enough; the installer is written for PowerShell 7 as well.

- **The short command** fetches `/join/<code>.ps1` with redirects disabled and, for plain HTTP, no proxy. It runs the script only after an HTTP 200 with a complete body, read into memory first and never piped into evaluation. Fetching spends nothing; enrollment spends the code.
- **The full command** fetches `/install.ps1` the same way and hands it the token in `AGENTSMITH_JOIN_TOKEN`, restored afterwards. The dialog shows it in place of the short command for a token with several uses or a lifetime over an hour, and when the server's `dist/install.sh` is older than short links. Use it when a reverse proxy might log URLs: the short command carries the code in its URL. For a short link, `agentsmith server token create --short --json` on the dashboard's machine returns it as `powershell_command`.
- **When it fails,** it prints one line and installs nothing: `Can't reach the dashboard at …` (check the network, or Tailscale), `this machine does not trust the TLS certificate of …`, `the join link was not served as a complete HTTP 200 response (HTTP 404): it may have expired, been used or been revoked` (make a new command; another status is the dashboard's answer), or `installation failed`. The line never repeats the command, so it is safe to copy into a ticket. A session your organisation has restricted (constrained language mode) answers with one warning and fetches nothing: use an unrestricted elevated PowerShell.
- **Already enrolled:** pasting again on a machine enrolled with this dashboard runs `service enroll agent`, which restarts the agent service and changes nothing else: it does not upgrade the binary, and the code stays unused. To upgrade, run the Windows upgrade command Machines shows for it. A machine enrolled with another dashboard is left unchanged, and the installer says so.
- **No runner from the invitation.** The Windows installer does not prepare managed runners. For an invitation with **Also create a runner**, the Windows tab shows no command and says why. Make an invitation without a runner, then follow step 4 of the manual install below on the machine.
- **Treat both commands as secrets** until the machine has joined. PowerShell saves each pasted line in its history file (`(Get-PSReadLineOption).HistorySavePath`). The command and the installer are written so that PowerShell does not copy them to its event log on its own; where your organisation has turned on script block logging or transcription, those record them, code included. A short code is dead once used or after its expiry. A long token (several uses, or longer than an hour) stays valid: revoke it in Add machine when you are done, and remove the line from the history file if others can read it.

If the Windows executables, `install.ps1` or a verified current installer are missing, the tab says which release files to refresh in the dashboard's `dist` directory. Take them from the same release, `checksums.txt` included (or run `make dist`).

Without a join-link preset or a supplied token, an interactive installer asks for the token without echo; a non-interactive one fails instead of prompting. The token reaches enrollment on stdin, never as a process argument.

### Manual first install

1. Download `agentsmith-windows-amd64.exe` (or `agentsmith-windows-arm64.exe`) and `checksums.txt` from the dashboard's `/dl/` directory. Require HTTP 200 from that origin with redirects disabled. Compare `Get-FileHash -Algorithm SHA256 -LiteralPath .\agentsmith-windows-amd64.exe` with the single entry for that filename in `checksums.txt`. Continue only if they match.
2. Place the verified executable at `%ProgramFiles%\agentsmith\agentsmith.exe`. The directory and executable must be owned by Administrators, SYSTEM or TrustedInstaller. Give the service user read and execute access and reserve writes for administrators.
3. Register the stopped service and enroll it. Create a join token and put it in a regular local file you own with one hard link and an ACL granting access only to you, SYSTEM and Administrators.

```powershell
$exe = Join-Path $env:ProgramFiles 'agentsmith\agentsmith.exe'
& $exe service install agent --user ci-agent
& $exe join 'https://dash.example.com' --join-token-file '<private-token-file>'
& $exe service status agent
```

Use a new local account name in place of `ci-agent`. The first command creates it and its protected state under `%ProgramData%\agentsmith`. The second starts a one-time SCM session that runs `join` as the service account, then starts the regular service. For plain HTTP on an approved encrypted overlay, add `--allow-http` to the enrollment command.

### Uninstall on Windows

Copy `agentsmith.exe` out of the installation directory first, then run `agentsmith service uninstall agent` from that copy in an elevated PowerShell. Windows can't delete a running binary, so uninstall refuses to run from inside the installation directory and changes nothing. Keep the copy until uninstall finishes. Uninstall also removes what `agentsmith upgrade` leaves there (`agentsmith.prev.exe` and the upgrade lock and journal). It stops before changing anything while an upgrade is running, or when the directory holds a file it didn't create. Uninstall retries profile deletion for up to two minutes. If Windows still has the service account profile loaded, the command lists what remains and exits 8. Reboot and run `agentsmith service uninstall agent` again from the copy.

### Install with PowerShell

Fetch the installer from the dashboard you trust. The following HTTPS example runs it in memory only after a complete HTTP 200. This also works when the current execution policy prevents running a saved script.

```powershell
$oldTls = [Net.ServicePointManager]::SecurityProtocol
try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
    $reply = Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -ErrorAction Stop `
        -Uri 'https://dash.example.com/install.ps1'
    if ($reply.StatusCode -ne 200 -or -not $reply.Content) { throw 'Expected HTTP 200 with an installer' }
    & ([ScriptBlock]::Create($reply.Content)) -JoinTokenFile '<private-token-file>'
} finally {
    [Net.ServicePointManager]::SecurityProtocol = $oldTls
}
```

If your execution policy permits saved scripts, save the verified HTTP 200 response and run `powershell.exe -File .\install.ps1 -JoinTokenFile '<private-token-file>'`. You can also supply the token through `AGENTSMITH_JOIN_TOKEN`. On an approved HTTP overlay, fetch the initial script without a proxy and pass `-AllowHttp` when you invoke it.

## Use it in a workflow

Before:

```yaml
jobs:
  test:
    runs-on: ubuntu-latest
```

After, on any of your Linux x64 runners you gave the `size-s` role:

```yaml
jobs:
  test:
    runs-on: [self-hosted, linux, x64, size-s]
```

Or on runners you gave another role:

```yaml
    runs-on: [self-hosted, linux, x64, size-m]
```

A job runs on a runner that has every label it lists. GitHub gives each self-hosted runner the default labels `self-hosted`, its OS (`linux`, `macOS`) and its architecture (`x64`, `ARM64`), plus exactly one role label: `ci`, or the one you pass with `--labels` (such as `size-m`; `as-<slug>` rule labels too). Always name the role in `runs-on`: the defaults alone would also match a release runner of that platform. For runners the dashboard adds, each machine accepts only the roles its allowlist names: `sudo agentsmith agent provision allow acme/web --labels size-s,size-m` (`ci` only by default). New runners are named `<os>-<arch>-<n>`, for example `linux-arm64-3`, never after the machine or the repo, so a job asks for a platform and a role, `runs-on: [self-hosted, Linux, ARM64, size-s]`, and any compatible runner can take it. Any job in the repo that asks for that platform can land on a new runner: check the repo's `runs-on: self-hosted` jobs before adding one. `--no-default-labels` is no longer accepted; runners added before keep their names and labels. The role doesn't keep other jobs off the runner: GitHub gives a runner every job whose labels it all carries, so a job asking for less, such as `[self-hosted, linux]`, lands there too, a release job written that way included. What keeps a repo's jobs off is what they ask for, plus repo scope, so check the repo's `runs-on: self-hosted` jobs before adding runners. The dashboard lists, before you add runners, the repo's jobs from the last 30 days that could land on them; workflows that haven't run in that time aren't in the list.

Self-hosted machines do not have the hosted runner images' preinstalled tools. `actions/setup-*` steps download what they need, or install your toolchains on the machine once.

## Existing runners

If a machine already runs GitHub Actions runners that Agent Smith did not create, the agent finds them and shows them on the dashboard, with live busy state. It never starts, stops, reconfigures or removes them, and never reads their credentials. For a runner owned by another OS user whose files the agent cannot read, name it with `agentsmith runner observe ROOT --name NAME [--repo o/r] [--id N]`.

Runners created with `agentsmith runner add` (or by a join token with a runner spec) are managed: the agent keeps their listener running, and never kills a running job when the agent itself restarts.

## What the dashboard shows

- **Utilization**: busy runner-seconds divided by online runner-seconds over the window, for the fleet and per machine. Machine samples are kept 7 days, so sample-based numbers (utilization, available runner minutes, peak hour) cover at most the last 7 days.
- **Queue time**: from GitHub creating a job to a runner picking it up, p50 and p95 overall and per label set, and p99 overall. The Overview goes back 14 and 30 days (90 once job history reaches back 60 days), and from 14 days shows the queue time per day: median, 95th and 99th percentile, with a gap for a day without jobs. Job records are kept indefinitely; a window that starts before the first job says where job history starts.
- **Duration**: from a job starting to completing; running jobs are shown separately; skipped jobs and re-run copies (finished jobs GitHub copies into a re-run, which keep the original's times) are left out of every count, minute and duration.
- **Benchmarks**: for one job, the median and p90 duration of successful runs on each machine (at least 3 runs), and each machine's ratio to the fastest.
- **Capacity (an estimate)**: merges per day, runner minutes per merge, runner minutes available per day, load at a target merge rate, headroom in merges per day before load reaches 70 %, peak-hour utilization, and workflow wall time p95 (first job created to last job completed) for your busiest pull request workflow. Merges per day is a proxy: distinct commits pushed to each watched repo's default branch, so a direct push counts too.
- **Fleet minutes**: job minutes (start to completion) that ran on your fleet in the window, beside the minutes outside it and their share; fleet + outside is every runner minute of the window.
- **Hosted and other minutes**: job minutes from watched repos that ran outside your fleet, on GitHub-hosted runners or on runners Agent Smith cannot see. "Hosted" is a heuristic (the job ran in GitHub's default hosted runner group; larger hosted runners in custom groups can be missed); "other" means unclassified, such as a runner Agent Smith does not see.

## Security model

The dashboard is meant for a private network: Tailscale, WireGuard or a trusted LAN (a trusted LAN needs TLS).

- **Private by default.** The server listens on loopback port 7878 unless told otherwise; `--tailscale` binds only the Tailscale address. Any other address needs an explicit `--listen`. Plain HTTP beyond loopback needs the admin's explicit opt-in (`--tailscale`, or `--insecure-http` for another encrypted overlay); without it or TLS (`--tls-cert`, `--tls-key`) the server refuses to start.
- **Agent transport.** `agentsmith join` and the agent refuse a plain `http://` dashboard that is not loopback unless enrolled with `--allow-http`. Over HTTPS the certificate is always verified. The installer downloads from an `https://` URL only with curl, which it tells to refuse any redirect to plain HTTP; wget, which cannot refuse that, is used only for a plain `http://` dashboard URL. Fetch the installer itself with the dashboard's command: it follows no redirect and runs the script only after a complete download.
- **Login.** One admin account. The password is generated at init and stored as a bcrypt hash; `agentsmith server passwd` resets it. Sessions are `HttpOnly`, `SameSite=Strict` cookies, and logins are rate-limited.
- **Join tokens** expire (default 1 hour) and are single-use by default. The server stores only their hash. The installer takes the token from `AGENTSMITH_JOIN_TOKEN` or prompts for it without echo, hands it to `agentsmith join` on stdin, and never prints it. The pasted add-machine command puts the token in shell history; use the prompt to avoid that.
- **The agent credential only sends heartbeats** for its own machine. It cannot read dashboard data or mint GitHub tokens. Revoking a machine in the UI cuts it off.
- **GitHub tokens** live only in the server's database (a `0600` file in a `0700` directory). No API returns them; Settings shows only whether each is configured. Use two fine-grained tokens for least privilege, because one token has a single repository selection and permission set: a poll token (`Actions: read` on watched repos, plus `Administration: read` for runner labels) and an optional provision token (`Administration: write` on only the repos where the server may register runners). Registration tokens for new runners go to the runner's `config.sh` through its environment and are never logged or stored.
- **Separate OS accounts.** Run the dashboard under an account that no CI job runs as, or a job could read its database. The agent and its managed runners share one OS account and are one trust domain: a job can read and rewrite the agent's config and interfere with sibling runners on that account, though what it gains from Agent Smith is limited to forged heartbeats for that one machine. Keep that account without sudo, and keep the server under a different account. Keep the dashboard's binary, data directory and service files unwritable by any account that runs CI jobs. Run the installer as the account that should own the agent and its runners, or as root: run as root, it creates the `agentsmith` account (no login, no sudo) and runs the agent as it, because a root agent only observes runners and never starts managed ones. The agent refuses to start when its home, or any directory above it, is owned by another account or writable by group or others (so not under `/tmp`).
- **AI agents over MCP** get read-only API tokens (`ask_…`): shown once, stored as a hash, expiring, revocable at once, revoked by a password reset, and accepted only on `/mcp`. Creating one needs the admin password again. A token in an agent's config or environment can be read by that agent's tools; the `agentsmith mcp` bridge keeps it in a `0600` file instead. See docs/connect-an-agent.md.
- **No fork-PR repos.** Never attach runners to public repos that run workflows from fork pull requests, unless you set up the three controls in [Using self-hosted runners on a public repo](public-repos.md) and accept the residual risk it describes.
- **One account per repo.** Put managed runners for different repos under separate OS accounts or machines; runners sharing an account can tamper with each other.

Known limits:

- A self-hosted runner runs whatever a workflow tells it to, as the runner's OS user. Treat CI machines as able to run code from anyone who can push to the repos they serve.
- Do not attach self-hosted runners to public repos that run workflows from fork pull requests, except as in [Using self-hosted runners on a public repo](public-repos.md).
- Plain HTTP is only acceptable over an encrypted overlay network. The served `/install.sh` and `/dl/*` are unauthenticated and are exactly as trustworthy as the network path to the dashboard.
- Upgrading an agent with the dashboard's command, or with `agentsmith upgrade`, trusts the server exactly as installing does: whoever controls the server host or its `dist/` decides what the agent runs. `agentsmith upgrade --sha256 HEX`, with a digest read from the release's `checksums.txt` somewhere else, is the one check that does not depend on the server. Releases are not signed yet.

## CLI reference

```
agentsmith server init [--tailscale | --listen ADDR] [--public-url URL] [--insecure-http] [--data-dir DIR]
                       [--password-stdin | --password-file F] [--json]
agentsmith server [run] [--data-dir DIR] [--listen ADDR] [--tls-cert F --tls-key F] [--demo]
agentsmith server passwd [--password-stdin | --password-file F]
agentsmith server token create [--short] [--ttl 1h] [--uses 1] [--runner-repo o/r --runner-labels size-s --runner-count N] [--json]
agentsmith server api-token create --name NAME [--expires 30d|90d|365d] [--json] | list [--json] | revoke ID
agentsmith server github set-token [--provision] [--token-file F]   # else stdin
agentsmith server watch add|remove|list [owner/repo]
agentsmith server doctor [--json]
agentsmith join <server-url> [-] [--token-file F] [--allow-http] [--name NAME] [--json] [--re-enroll]
agentsmith join --check <server-url> [--allow-http]
agentsmith mcp <dashboard-url> [--token-file F] [--allow-http] | mcp login <dashboard-url> [--allow-http]
agentsmith agent [run]
sudo agentsmith agent provision allow|deny OWNER|OWNER/REPO; agentsmith agent provision list
agentsmith runner list [--json] | add … [--json] | remove NAME | observe ROOT --name NAME [--repo o/r] [--id N]
agentsmith service install|uninstall|status server|agent [--user USER]
agentsmith status [--json]
agentsmith doctor [--json]
agentsmith upgrade [--server URL [--allow-http]] [--check] [--allow-downgrade] [--sha256 HEX] [--force] | --rollback
agentsmith version [--features]
```

| Command | What it does |
|---|---|
| `server init` | Creates the dashboard's config, data directory and admin password (printed once; `--password-stdin` sets your own, `--password-file F` writes it to a `0600` file instead). `--insecure-http` opts in to plain HTTP beyond loopback on an encrypted overlay. |
| `server [run]` | Runs the dashboard. `--demo` uses an in-memory database with fake machines and jobs. |
| `server passwd` | Resets the admin password (from stdin, or generated; same `--password-*` flags as init). |
| `server token create` | Creates a join token, optionally with a runner spec for the new machine. `--short` makes a short join link (code, short command, full command). |
| `server api-token create\|list\|revoke` | Read-only API tokens for AI agents over MCP (docs/connect-an-agent.md). `create` prints the token once on stdout; every token expires (30, 90 or 365 days). `server passwd` revokes them all. |
| `server github set-token [--provision]` | Stores the poll token, or with `--provision` the provision token, read from stdin or `--token-file`. |
| `server watch add\|remove\|list` | Manages the list of watched `owner/repo`s. |
| `server doctor` | Checks the server's config, data dir modes, listen/TLS policy, health, GitHub token and `dist/`, without changing anything. |
| `join` | Enrolls this machine with a dashboard. The token comes from stdin (`-`), `--token-file` or `AGENTSMITH_JOIN_TOKEN`. On a machine already enrolled with that dashboard it changes nothing; `--re-enroll` makes a new identity. `join --check` prints `none`, `enrolled`, `revoked`, `unverified` or `other` and changes nothing. |
| `mcp` | Stdio bridge from an AI agent's MCP client to the dashboard's read-only `/mcp`. The token comes from `--token-file`, `AGENTSMITH_MCP_TOKEN` or the file `mcp login` saved. `mcp login` checks a token and saves it (`0600`), tied to that dashboard. See docs/connect-an-agent.md. |
| `agent [run]` | Runs the agent: stats, runner discovery, heartbeats, managed-runner keeper. |
| `agent provision allow\|deny OWNER\|OWNER/REPO`, `agent provision list` | The root-owned allowlist of repos (or whole owners) whose runner orders from the dashboard this machine accepts (SPEC.md §3.5). `allow` and `deny` need root; `list` prints it. The installer's `--provision-allow LIST` does the same while joining. |
| `runner list` | Lists the runners on this machine. |
| `runner add --repo o/r [--labels size-s] [--count N] [--token -]` | Downloads, verifies and registers a managed runner named `<os>-<arch>-<n>`, with GitHub's default labels. Refuses to run as root. |
| `runner remove NAME [--token -] [--force]` | Stops, unregisters (with a removal token) and deletes a managed runner. Refuses while it is busy unless `--force`. |
| `runner observe ROOT --name NAME [--repo o/r] [--id N]` | Names a runner the agent cannot identify on its own; `--id` is its GitHub runner id. |
| `service install\|uninstall\|status server\|agent [--user USER]` | Manages the launchd or systemd service. As root it installs a system service running as `USER`; otherwise a per-user service. |
| `status` | Shows this machine's enrollment, dashboard reachability, the agent's state (`agent.state`) and runners. |
| `doctor` | Checks the install, service, server connectivity and credential, runners and GitHub reachability; prints a fix for each problem. Read-only. |
| `upgrade` | Makes the agent binary the dashboard's own build and restarts only the agent service; runners keep running. `--check` only reports. `--rollback` swaps back to `agentsmith.prev`. See SPEC.md §9.1. |
| `version` | Prints the version. `--features` lists optional features this build supports. |

Every command runs without prompts. `--json` prints one JSON object on stdout. Exit codes: 0 ok, 1 error, 2 usage, 3 not configured, 4 server unreachable, 5 auth refused, 6 doctor found a failing check (SPEC.md §8). `upgrade` differs: 3 means the new binary did not start and the old one is restored, 4 means the upgrade could not be confirmed or restored (SPEC.md §9.1).

## Building from source

Requires Go (the version in `go.mod`). No cgo.

```sh
git clone https://github.com/agent-grid/agentsmith
cd agentsmith
make build      # bin/agentsmith
make test       # go test -race ./...
make lint       # gofmt and go vet
make dist       # dist/: six standalone binaries, checksums.txt, install.sh and install.ps1
```

`make dist` builds `agentsmith-<os>-<arch>` for darwin and linux, and `agentsmith-windows-<arch>.exe`, on amd64 and arm64. Copy the files in `dist/` into the dashboard's `<data-dir>/dist/` (Full setup, step 4) and the dashboard serves them to new machines at `/install.sh`, `/install.ps1` and `/dl`. On a Windows machine, `make install-test-windows` runs the PowerShell installer's checks without installing anything. Set the version with `make dist VERSION=v0.1.0`.

The installer on its own:

```sh
AGENTSMITH_BASE_URL=http://localhost:8000 AGENTSMITH_INSTALL_DIR="$HOME/bin" sh scripts/install.sh
```

`AGENTSMITH_BASE_URL` points at any directory holding the binaries and `checksums.txt`; `AGENTSMITH_VERSION` picks a GitHub release tag; `AGENTSMITH_INSTALL_DIR` sets the destination. `sh scripts/install_test.sh` tests the installer against a local HTTP server. Release packaging is described in [packaging/README.md](../packaging/README.md).

## Development

To work on the dashboard UI, run a local dev server against your checkout:

```sh
go run ./cmd/agentsmith server run --demo --dev --dev-ui .
```

It prints a one-time sign-in link (`<url>/__dev/signin?t=…`, on the loopback address); open it to sign in without a password. `--dev-signin-file F` also writes the link to a `0600` file for tooling. A restart prints a new link. If the open page loses its session after a restart, it reloads and points you at the new link.

`--dev` listens on a loopback address or `localhost` only, and refuses a data dir whose `public_url` is not loopback. It never polls GitHub and keeps its sessions in memory under their own cookie. `--dev-ui DIR` (or `AGENTSMITH_DEV_UI`) serves `web/static` and `docs/diagrams` from disk, and the open page reloads itself within a second of a file change. The CSP and other headers stay as in production. Never use these flags on a real dashboard: `service install` refuses them and `server doctor` warns. Details in SPEC.md §8, "Development".

## Roadmap

Not in v0, planned or under consideration: webhooks instead of polling; whole-org watch and org-scoped runners; ephemeral and just-in-time runners, and VM-per-job isolation; autoscaling; alerts; a published Homebrew tap and apt repository; multiple users and SSO; automatic TLS; cache and artifact metrics; hardware cost inputs. See [SPEC.md](../SPEC.md) for the full list.
