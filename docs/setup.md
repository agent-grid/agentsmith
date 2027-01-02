# Full setup and reference

Every step, flag and caveat: the cost math, the full dashboard setup, the security model, the CLI and building from source.

Short version: [README](../README.md). New to self-hosted runners: [Self-hosted runners in 5 minutes](self-hosted-runners-in-5-minutes.md). How the pieces fit: [How AgentSmith works](how-it-works.md).

## 🧭&nbsp;What it is

`agentsmith` is one standalone binary, built without cgo, with two roles:

- **On each CI machine** it supervises GitHub Actions self-hosted runners and reports machine stats.
- **On one machine** it hosts the fleet dashboard.

GitHub's own runner still executes the jobs. The dashboard shows fleet health, every runner, the jobs from watched repos, benchmarks and a capacity estimate: see [What the dashboard shows](#what-the-dashboard-shows).

## 📝&nbsp;Why

Hosted CI is billed per minute, and with AI agents merging all day, minutes grow with merges, not headcount. We watched a CI bill go from under $100 to over $1,000 in one week.

A month has 43,800 minutes (730 hours × 60). A machine at a flat $10 a month costs:

| Utilization | Busy minutes per month | Cost per busy minute | Same minutes at $0.006 per minute |
|---|---:|---:|---:|
| 100 % | 43,800 | $0.0002 | $262.80 |
| 50 % | 21,900 | $0.0005 | $131.40 |
| 10 % | 4,380 | $0.0023 | $26.28 |

$0.006 is the list price of GitHub's standard two-core Linux x64 hosted runner at the time of writing ([current pricing](https://docs.github.com/en/billing/reference/actions-runner-pricing)).

The catch is capacity. About 100 merges a day is one every 14 minutes or so. Two numbers decide whether a fleet keeps up:

1. **CI wall-clock under 10 minutes**, so each merge's checks finish before the next one lands.
2. **Fleet headroom**: spare runner time at your merge rate, including the busiest hour.

## 🔧&nbsp;Full setup

One dashboard machine, one or more CI machines; one machine can be both. CI machines install from the dashboard.

**Setup in five moves**

```mermaid
flowchart LR
  A[Install the dashboard] --> B[Connect GitHub]
  B --> C[Add a machine]
  C --> D[Give it a runner]
  D --> E[Check it takes a job]
```

**What the dashboard machine needs.**

- macOS or Linux, x86_64 or arm64. Only a Windows PC? Use WSL2: [Only a Windows PC](#only-a-windows-pc).
- Root, or an account with `sudo`.
- `curl`, and `sha256sum` or `shasum`.
- [Tailscale](https://tailscale.com) on this machine and every CI machine: by default the dashboard listens only there. Otherwise see [Another address or HTTPS](#another-address-or-https).

**Install the dashboard.** As root or with `sudo`. Safe to re-run:

```sh
curl --proto '=https' -fsSL \
  https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh \
  | sh -s -- --server
```

- It downloads the latest release from GitHub over HTTPS only. A download cut off midway runs nothing.
- `latest` skips pre-releases: the first tag must be a release such as `v0.1.0`, not an `-rc`.
- Anonymous downloads work only once the repository is public.

> [!WARNING]
> Each file is checked against the release's own `checksums.txt`. That catches a damaged or mismatched download, not a tampered release. Releases are not signed yet.

To pin a release, fetch its own `install.sh` and set `AGENTSMITH_VERSION`:

```sh
curl --proto '=https' -fsSL https://github.com/agent-grid/agentsmith/releases/download/v0.1.0/install.sh | AGENTSMITH_VERSION=v0.1.0 sh -s -- --server
```

To script it, or read the installer first, download it. Unlike the pipe, this exits with curl's error code (22 for a 404) when the download fails:

```sh
curl --proto '=https' -fsSL -o install.sh https://github.com/agent-grid/agentsmith/releases/latest/download/install.sh && sh install.sh --server
```

**What it prints.**

```text
AgentSmith: setting up the dashboard on this machine

[1/7] Checking this machine
[2/7] Downloading and verifying the release
[3/7] Preparing the dashboard's account
[4/7] Installing agentsmith
[5/7] Creating the dashboard
[6/7] Staging the release files new machines install from
[7/7] Starting the dashboard service

Done. The AgentSmith dashboard is running.

  Dashboard:  http://dash.example.com:7878
  Password:   (the admin password)

Next: open the dashboard, sign in, and click Connect GitHub.
```

> [!IMPORTANT]
> Save the admin password. It can't be read back later.

The installer checks the requirements above first. If something is missing, it stops before downloading, with one line saying how to fix it:

```text
agentsmith: error: Tailscale is installed but not connected. Nothing was downloaded.
  Connect it (run: sudo tailscale up, or sign in to the Tailscale app), then run this again.
  Or give the dashboard another address: ... | sh -s -- --server --listen ADDR --public-url URL (…/docs/setup.md#another-address-or-https).
```

The dashboard runs as the system account `agentsmith-server` (no login, no password, no sudo; home `/var/lib/agentsmith-server`), bound to the Tailscale address (`--listen <address>:7878 --insecure-http`, the same as `--tailscale`). `server init` runs the first time only, so a re-run never resets the admin password. Release files go to `/var/lib/agentsmith-server/.agentsmith/server/dist/`.

### Install from source

With `git`, `make` and Go (see [Building from source](#building-from-source)):

```sh
umask 022 && git clone https://github.com/agent-grid/agentsmith && cd agentsmith
make dist && sh scripts/install.sh --server --from-dist dist
```

`dist/`, every folder above it and its files must belong to root or you and be closed to group and others, or the installer refuses.

### Another address or HTTPS

Pass `--listen ADDR --public-url URL` instead of the Tailscale default:

- an `https://` public URL for a dashboard behind TLS, or
- `--insecure-http` as well, for plain HTTP on another encrypted overlay network.

`--user NAME` runs the dashboard as an existing account. First install only: a re-run keeps the address. See [Step by step](#step-by-step), step 3, and the [Security model](#security-model).

### Step by step

`sh scripts/install-server.sh` does the same from a clone, as your own account (`--help` lists its options). Steps 1 to 5 do it by hand; steps 6 to 9 follow either way.

**1. Get the release files.** In one directory, `dist/`: the four binaries (`agentsmith-darwin-amd64`, `agentsmith-darwin-arm64`, `agentsmith-linux-amd64`, `agentsmith-linux-arm64`), `checksums.txt` and `install.sh`. Build them from a clone (see [Building from source](#building-from-source)):

```sh
make dist
```

No release is published yet, so `make dist` is the way today. Later, download one; while the repository is private, that needs a signed-in GitHub CLI:

```sh
gh release download --repo agent-grid/agentsmith --dir dist \
  --pattern 'agentsmith-*' --pattern checksums.txt --pattern install.sh
```

**2. Install the binary on the dashboard machine.** Use this machine's file (`darwin` or `linux`, `amd64` or `arm64`). On macOS, use `shasum -a 256 -c` in place of `sha256sum -c`:

```sh
(cd dist &&
  grep ' agentsmith-linux-amd64$' checksums.txt > agentsmith.sha256 &&
  sha256sum -c agentsmith.sha256 &&
  sudo install -m 0755 agentsmith-linux-amd64 /usr/local/bin/agentsmith)
```

**3. Create the dashboard.** As the OS account that will run it. Pick one that no CI job runs as.

```sh
agentsmith server init --tailscale
```

- `--tailscale` binds this machine's Tailscale address only.
- Another private network: `--listen ADDR --public-url URL`, with TLS (`--tls-cert`, `--tls-key` on `agentsmith server`) or, on an encrypted overlay, `--insecure-http`. Without either, `server init` and `server run` refuse.
- Init prints the URL and the admin password, once.

**4. Give the dashboard the files to serve.** It serves `/install.sh`, `/install.ps1` and `/dl/*` from `<data-dir>/dist/`. The data directory is `~/.agentsmith/server` (`/var/lib/agentsmith` as root), unless you passed `--data-dir`:

```sh
mkdir -p ~/.agentsmith/server/dist
cp dist/agentsmith-* dist/checksums.txt dist/install.sh dist/install.ps1 ~/.agentsmith/server/dist/
```

Repeat after each upgrade.

**5. Run it as a service.** From the account that ran `server init`:

```sh
sudo agentsmith service install server --user "$USER"
```

Open the URL `server init` printed (such as `http://dashboard.example.com:7878`) and log in.

**6. Connect GitHub.** We recommend a dedicated GitHub account with access only to the repositories you want to watch. The app acts as the account that approves the code. Other apps, scripts and command-line tools signed in to that account share its hourly request limit. Creating another token for the same account still shares that limit.

In Settings, click **Connect GitHub**. The built-in Agent Smith CI app requests read access to Actions, Administration and Metadata.

1. Click **Copy code and open GitHub**.
2. Check that you’re signed in to the intended account on GitHub, then paste the code and approve.
3. Tick the repos to watch; each tick saves at once.

> [!WARNING]
> Enter only a code you just requested on your own dashboard, never one someone sends you.

If sync pauses, the GitHub card shows the reason and the next retry time in your local time zone. **Retry sync** asks the poller to check again now. It can resume early if the account’s quota has recovered. GitHub’s required wait times and AgentSmith’s own request budget still apply.

**Let the dashboard create runners.** The app never registers runners. That takes a token with **Administration: write** on the repo (for org runners, **Self-hosted runners: write**).

- Add machine asks for one when you tick **Also create a runner**: paste a short-lived [fine-grained token](https://github.com/settings/personal-access-tokens/new) for just that repo. It is used once and forgotten, unless you tick **Remember for next time**.
- Or store one ahead: pipe it to `agentsmith server github set-token --provision`.
- A remembered token shows as "Can create runners" on the GitHub card. **Forget** there (asks for the admin password), or `agentsmith server github clear-token --provision` (or `--poll`) on the host, removes it. Delete it on GitHub too to revoke it.

> [!WARNING]
> The shared Agent Smith CI app: whoever owns an app registration can, by creating a private key, act as any of its installations within the granted read permissions. Install the shared app with "Only select repositories".

**Your own GitHub App.** If your org does not accept that trust in the shared app, register your own app (device flow on, user-token expiration on, no webhook, no callback URL). Then one of:

- GitHub card's ⋯ menu → **Use your own GitHub App**: paste its Client ID and connect.
- Set `github_app_client_id` and `github_app_slug` in `<data-dir>/server.json` and restart. This wins over the others.
- On a first `server init` only: `--github-app-client-id ID --github-app-slug SLUG`. Later, init refuses without `--force`, which also resets the admin password.

Disconnect removes only the dashboard's connection: also revoke the grant under GitHub → Settings → Applications → Authorized GitHub Apps.

**Tokens instead of an app.** Command line only; the card then reads "Connected with a token". Least privilege takes two fine-grained tokens:

- Give the **poll token** from the dedicated account `Actions: read` on watched repos and `Administration: read` for runner labels. With a GitHub App, `Checks: read` too lets the dashboard tell when GitHub gave up on a job because no runner took it.
- Give the optional **provision token** `Administration: write` only on repos where the dashboard may register runners.

Pipe them in on the dashboard host (write-only):

```sh
agentsmith server github set-token < poll-token.txt
agentsmith server github set-token --provision < provision-token.txt
```

**Poll as your own GitHub App.** A GitHub App installation has an hourly limit of its own, instead of sharing a person's. The dashboard gets its one-hour tokens from a command or a URL you name, and never holds the App's key: [Poll GitHub as your own GitHub App](github-app.md).

**Add repos to watch.** With tokens, type `owner/repo` in the GitHub card, or run `agentsmith server watch add acme/web`.

`agentsmith server doctor` prints the settings in effect: join URL, GitHub App Client ID and its source, sync interval, job history import window.

**7. Add a machine.** Machines → **Add machine** shows a short command and the address the new machine must reach. For a runner too, read step 8 first. Run it on the new machine as the account that should own the runners, or as root:

```text
# plain http:// dashboard on an encrypted overlay
curl -fsS --connect-timeout 10 -x '' http://HOST:7878/join/CODE | sh
# https:// dashboard
curl -fsS --connect-timeout 10 https://HOST/join/CODE | sh
```

It downloads `agentsmith` from the dashboard, checks its SHA-256, enrolls the machine and installs the agent service. No GitHub access needed. The machine shows up within 15 seconds.

As root, it creates the system account `agentsmith` (no login, no password, no sudo, no admin group; home `/var/lib/agentsmith-agent`) and runs the agent as it, because managed runners refuse root:

```text
agentsmith: Installed: agent runs as 'agentsmith' (no sudo); runners will run as this account.
```

- **Another account:** `| sh -s -- --user NAME` instead of `| sh`. Refused: an account with sudo or doas rights, an admin or container group, SSH login keys, or the dashboard's own data. An existing `agentsmith` account the installer did not create is never taken over.
- **Enrolled as root by an earlier installer:** the agent stays observe-only. [docs/agents.md](agents.md#move-a-root-agent-to-the-agentsmith-account) moves it to `agentsmith`.
- **Cannot reach the dashboard:** it fails within 10 seconds. The dialog shows how to join a tailnet.

> [!WARNING]
> Runner jobs can write the account's `~/.ssh/authorized_keys`. Add `DenyUsers agentsmith` to `sshd_config` on machines that run sshd.

The code in the link is the join token:

- Single use, valid for 15 minutes (at most an hour; 10 minutes is suggested for one that creates a runner). Fetching the link spends nothing; enrollment does.
- The dialog says which machine joined and from which IP, and revokes an unused code.
- It works only for that dashboard: the script refuses `--join`, `--upgrade`, `--join-token-file`, `--allow-http` and `AGENTSMITH_JOIN_TOKEN` with exit 2.
- "Short link off": the server's `dist/install.sh` is older than the binary. Refresh `dist/`.

A reverse proxy, CDN or `tailscale serve` in front of the dashboard may log full URLs. There, use the full command, which keeps the token out of the URL. The dialog shows it for a token with several uses or a lifetime over an hour, and in the "Short link off" case. For a short link, run `agentsmith server token create --short` on the dashboard's machine: it prints the code on line 1, the short command on line 2 and the full command on line 3:

```sh
# https:// dashboard
if as_sh=$(curl -fsS --connect-timeout 10 --proto '=https' -L --max-redirs 0 -w '%{http_code}' '<server-url>/install.sh'); then case $as_sh in *200) printf '%s\n' "${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=asj_... sh -s -- --join '<server-url>';; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac; else case $? in 6|7|28) echo 'agentsmith: Can'\''t reach the dashboard at <server-url>. Is this machine on the same network (Tailscale)?' >&2;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2;; esac; false; fi
# plain http:// dashboard on an encrypted overlay
if as_sh=$(curl -fsS --connect-timeout 10 --noproxy '*' -L --max-redirs 0 -w '%{http_code}' '<server-url>/install.sh'); then case $as_sh in *200) printf '%s\n' "${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=asj_... sh -s -- --join '<server-url>' --allow-http;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac; else case $? in 6|7|28) echo 'agentsmith: Can'\''t reach the dashboard at <server-url>. Is this machine on the same network (Tailscale)?' >&2;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2;; esac; false; fi
```

It runs the installer only after a complete HTTP 200 from the dashboard you named, with no redirect. For a plain `http://` dashboard it adds `--allow-http`, and `--noproxy '*'` keeps downloads off any configured proxy.

The agent is a system service when the binary is in a root-owned directory (`/usr/local/bin`) and sudo installs the service without a password. Otherwise it is a user service: on Linux, an administrator runs `sudo loginctl enable-linger <runner-user>` once so it survives logout; on macOS it runs while that user is logged in.

> [!WARNING]
> The pasted command leaves the join token in your shell history. A short code is dead once used or expired; the full command's token is single-use and lasts an hour by default.

To keep it out of history, remove only `AGENTSMITH_JOIN_TOKEN=asj_...` from the full command (keep `--allow-http` if it is there). The installer then asks for the token without echo:

```sh
as_sh=$(curl -fsS --proto '=https' -L --max-redirs 0 -w '%{http_code}' '<server-url>/install.sh') && case $as_sh in *200) printf '%s\n' "${as_sh%200}" | sh -s -- --join '<server-url>';; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac
```

**8. Give it a runner.** With the machine: in **Add machine**, open **Options**, tick **Also create a runner**, pick a watched repo, the count and the **Role label** (`size-s` in the examples; blank means `ci`), then click **New command**. The command shown earlier creates no runner.

Without a remembered provision token (step 6), the dialog asks for one. With tokens only and no provision token, the poll token is used.

Or later, on the machine, with a registration token on stdin:

```sh
gh api -X POST repos/acme/web/actions/runners/registration-token --jq .token \
  | agentsmith runner add --repo acme/web --labels size-s --token -
```

**Let the dashboard add runners to this machine later.** A machine takes runner orders only for repos a person at the machine allowed, in a root-owned file the dashboard can't change:

```sh
sudo agentsmith agent provision allow acme/web --labels size-s   # one repo, role size-s (or a whole owner: acme)
agentsmith agent provision list                   # what this machine accepts
sudo agentsmith agent provision deny acme/web
```

**What it allows, and how to undo it.**

- `allow acme/web --labels size-s`: the dashboard may add runners for `acme/web` only, with the role `size-s`. `--labels` lists every role the repo accepts (`ci` if omitted) and replaces the earlier list, so include the roles you want to keep. Nothing else is allowed.
- `deny` takes it back. Runners already added stay.
- Without the allowlist the agent takes no orders, and a root agent never does. Machines shows a "Watch only" badge; its info button says "Watch only: this machine doesn't accept new runners from the dashboard".
- While joining: add `--provision-allow acme/web` (comma-separated) to the install command. New entries accept `ci` only.

> [!WARNING]
> Allowing a whole owner (`acme`) trusts every repo admin in it. Allowing `acme/web` trusts only that repo's admins.

Two failures look alike but are not:

- **The dashboard cannot get a registration token** (none stored, no `Administration: write` on the repo, or the repo is no longer watched). The machine does not join and the code is not spent: fix the token and run the same command again before the code expires, or make a new one.
- **The runner fails to set up after the machine enrolled.** The agent service is installed and the installer exits non-zero: add the runner with the command above.

**9. Check that it takes a job.** The machine shows Online on Machines and picks up the next job that targets its labels.

## 💻&nbsp;Install the Windows agent

**What works on Windows today:** the agent installs from Add machine's **Windows** tab, joins the fleet, and reports the machine's CPU, memory and disk and the runners already on it. Verified on a fresh Windows Server 2025 VM: install, re-run, expired code and uninstall ([#324](https://github.com/agent-grid/agentsmith/issues/324)).

**What doesn't yet:** AgentSmith can't create or manage runners on Windows ([#227](https://github.com/agent-grid/agentsmith/issues/227)), and the dashboard itself runs on macOS or Linux only. Only have a Windows PC? Run the dashboard in WSL2: [Only a Windows PC](#only-a-windows-pc). The dashboard says so on the machine and offers no command for it, and `agent provision allow|deny`, `runner add` and `runner remove` answer with one line and exit 2 there.

Use Windows 11 or Windows Server 2022 or later and an elevated 64-bit Windows PowerShell (5.1 is enough; 7 works). Examples use `https://dash.example.com`. The dashboard's dist must hold `checksums.txt`, the Windows executables and, for the script path, `install.ps1`, all from one release (or `make dist`); the Windows tab says which are missing.

### Only a Windows PC

`agentsmith server` refuses to run on Windows (`run the dashboard on macOS or Linux; Windows supports the agent`). Run it in Ubuntu on [WSL2](https://learn.microsoft.com/windows/wsl/install) instead; Windows reaches it at `http://localhost:7878`, and no Tailscale is needed. In Ubuntu, as your own user (only the install step uses `sudo`; on an Arm PC, use `agentsmith-linux-arm64`):

```sh
curl --proto '=https' -fsSL -o agentsmith \
  https://github.com/agent-grid/agentsmith/releases/latest/download/agentsmith-linux-amd64
sudo install -m 0755 agentsmith /usr/local/bin/agentsmith
```

**Look around with fake data:** `agentsmith server run --demo`, then open the URL it prints in a Windows browser and sign in with `demo`.

**Add this PC to a real dashboard:** stop the demo, then:

```sh
agentsmith server init --public-url http://localhost:7878   # prints the admin password once
mkdir -p ~/.agentsmith/server/dist && cd ~/.agentsmith/server/dist
for f in checksums.txt install.sh install.ps1 \
  agentsmith-darwin-amd64 agentsmith-darwin-arm64 agentsmith-linux-amd64 agentsmith-linux-arm64 \
  agentsmith-windows-amd64.exe agentsmith-windows-arm64.exe; do
  curl --proto '=https' -fsSLO "https://github.com/agent-grid/agentsmith/releases/latest/download/$f"
done
agentsmith server run
```

Open `http://localhost:7878` in Windows, sign in with that password, and paste Add machine's **Windows** command into PowerShell with **Run as administrator**. The machine shows online with its CPU, memory and disk, and any runners already on it. The dashboard runs only while that Ubuntu terminal stays open, and only this PC can reach it: for a fleet, move it to a Mac or Linux machine.

### Install from Add machine

The **Windows** tab of Add machine shares the invitation with **macOS/Linux**: the same single-use code, expiry (15 minutes by default) and Revoke control. Open PowerShell with **Run as administrator** and paste the command.

- **Short command** (`/join/<code>.ps1`) and **full command** (`/install.ps1`, token in `AGENTSMITH_JOIN_TOKEN`) work as in step 7: fetched with redirects disabled, without a proxy for plain HTTP, and run only after a complete HTTP 200. The dialog shows the full command in place of the short one for a token with several uses or a lifetime over an hour, and when the server's `dist/install.sh` is older than short links. For a short link, `agentsmith server token create --short --json` on the dashboard's machine returns it as `powershell_command`.
- **On failure** it prints one line and installs nothing. The line never repeats the command, so it is safe to paste into a ticket. The lines: `Can't reach the dashboard at …` (check the network, or Tailscale), `this machine does not trust the TLS certificate of …`, `the join link was not served as a complete HTTP 200 response (HTTP 404)` (the link expired, was used or was revoked: make a new command), or `installation failed`. The full command checks a join code the same way before it installs anything. If a first install still cannot enroll (`the agent could not enroll; …`), the account, the service and the files it had created are removed again, except the new account's profile folder, which Windows holds until a restart: the line says what to run then. Unless the dashboard itself refused the token, the line also says to look at Machines: the dashboard may have accepted the machine just before the failure, and then it lists one to disconnect. If the line says `the machine is enrolled, but …`, the enrollment succeeded and the installation was kept: fix what it names and start the `agentsmith-agent` service. Constrained language mode fetches nothing: use an unrestricted elevated PowerShell.
- **Already enrolled:** pasting again only restarts the agent service. It does not upgrade (use the Windows upgrade command Machines shows), and the code stays unused. A machine enrolled with another dashboard is left unchanged.
- **No runner from the invitation:** with **Also create a runner** the tab shows no command. Make an invitation without a runner: the machine joins watch-only (above).
- **No token supplied:** an interactive installer asks for it without echo; a non-interactive one fails. The token reaches enrollment on stdin, never as a process argument.

> [!WARNING]
> Treat both commands as secrets until the machine has joined. PowerShell saves each pasted line in its history file (`(Get-PSReadLineOption).HistorySavePath`); script block logging or transcription, where turned on, record it too. A short code is dead once used or expired. A long token (several uses, or longer than an hour) stays valid: revoke it in Add machine when done, and remove the line from the history file if others can read it.

### Manual first install

1. Download `agentsmith-windows-amd64.exe` (or `agentsmith-windows-arm64.exe`) and `checksums.txt` from the dashboard's `/dl/` directory, requiring HTTP 200 with redirects disabled. Continue only if `Get-FileHash -Algorithm SHA256 -LiteralPath .\agentsmith-windows-amd64.exe` matches the single entry for that filename in `checksums.txt`.
2. Place it at `%ProgramFiles%\agentsmith\agentsmith.exe`, directory and executable owned by Administrators, SYSTEM or TrustedInstaller. The service user gets read and execute; only administrators write.
3. Create a join token in a regular local file you own, with one hard link and an ACL granting access only to you, SYSTEM and Administrators. Then register the stopped service and enroll it:

```powershell
$exe = Join-Path $env:ProgramFiles 'agentsmith\agentsmith.exe'
& $exe service install agent --user ci-agent
& $exe join 'https://dash.example.com' --join-token-file '<private-token-file>'
& $exe service status agent
```

`ci-agent` stands for a new local account: the first command creates it and its protected state under `%ProgramData%\agentsmith`. For plain HTTP on an approved encrypted overlay, add `--allow-http` to the `join` line.

### Diagnose a Windows agent

Run `agentsmith doctor` or `agentsmith doctor --json` from a local elevated prompt. The CLI checks the binary, service and GitHub connection; the agent service checks its protected config, server credential and runners over the admin pipe. These service-side checks send no heartbeat and change no runner or admission state. Diagnostics can show the server URL, machine ID, home path and runner roots, never credentials. Guidance for the remote checks is fixed text supplied by the CLI. A timed-out check can keep the single worker occupied until it finishes or the agent service restarts. A failed check, including unavailable or refused pipe access, exits 6 without an elevated read of the agent home. A remote network logon cannot use the admin pipe; run the command on the machine itself.

### Uninstall on Windows

1. Copy `agentsmith.exe` out of the installation directory: uninstall refuses to run from inside it.
2. Run `agentsmith service uninstall agent` from the copy in an elevated PowerShell. It removes the service, the account, the agent's data and the installation directory, and normally exits 8 after about 30 seconds: Windows keeps a service account's profile in use until the next restart, so the profile folder stays for now.
3. Restart Windows.
4. Run `agentsmith service uninstall agent` from the copy once more. It removes the profile folder and the installation record and exits 0.
5. Keep the copy until that run has exited 0. Only then can the agent be installed again: until then `service install agent` refuses, and the pasted install command stops before it places anything.

It also removes what `agentsmith upgrade` leaves there (`agentsmith.prev.exe`, the upgrade lock and journal). It changes nothing while an upgrade is running, or when the directory holds a file it didn't create.

- **Exit 0:** nothing is left. The first run ends this way only when the agent has not run since the last restart.
- **Exit 8:** the agent is uninstalled, with one leftover: the removed account's profile folder (named in the message), which Windows still has in use. The installation record stays with it. This is the normal result of the first run; go on with steps 3 and 4.
- **Exit 1:** something else could not be removed. The message lists each item with its reason.
- **A directory it leaves alone:** if an executable was placed in `%ProgramFiles%\agentsmith` again after a run that exited 8, the next run does not remove that directory: it is not the one the installation recorded. The command says so in one line and finishes; delete the directory yourself if you don't want it.

### Install with PowerShell

Fetch the installer from the dashboard you trust. This runs it in memory only after a complete HTTP 200, and works when the execution policy blocks saved scripts:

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

- Where saved scripts are allowed: save the verified response and run `powershell.exe -File .\install.ps1 -JoinTokenFile '<private-token-file>'`.
- The token can also come from `AGENTSMITH_JOIN_TOKEN`.
- On an approved HTTP overlay, fetch the script without a proxy and pass `-AllowHttp`.

## 🚦&nbsp;Use it in a workflow

Before:

```yaml
jobs:
  test:
    runs-on: ubuntu-latest
```

After, on your Linux x64 runners with the `size-s` role:

```yaml
jobs:
  test:
    runs-on: [self-hosted, linux, x64, size-s]
```

Or another role:

```yaml
    runs-on: [self-hosted, linux, x64, size-m]
```

A job runs on a runner that has every label it lists.

- **Labels:** GitHub's defaults `self-hosted`, the OS (`linux`, `macOS`) and the architecture (`x64`, `ARM64`), plus exactly one role: `ci`, or the one passed with `--labels` (such as `size-m`; `as-<slug>` rule labels too). With `runner add --no-default-labels` on the machine itself a runner has only the labels you name. Jobs reach it only with a `runs-on` that names nothing beyond them, such as `runs-on: size-s`.
- **Roles:** a machine accepts only the roles its allowlist names (step 8). Label design: [Set up your runner fleet](fleet-setup.md#2-labels).

> [!WARNING]
> Always name the role in `runs-on`: the defaults alone also match a release runner of that platform. The role does not keep other jobs off the runner. A job asking for less, such as `[self-hosted, linux]`, lands there too, a release job included.

Check the repo's `runs-on: self-hosted` jobs before adding runners. The dashboard lists those from the last 30 days that could land on them; workflows that haven't run since are missing.

Self-hosted machines lack the hosted images' tools: use `actions/setup-*` steps, or install toolchains once.

## 🔍&nbsp;Existing runners

- **Observed:** runners AgentSmith did not create. The agent shows them with live busy state. It never starts, stops, reconfigures or removes them, or reads their credentials.
- **Managed:** created with `agentsmith runner add` or a join token with a runner spec. The agent keeps their listener running; its own restart never kills a running job.

For a runner owned by another OS user whose files the agent cannot read: `agentsmith runner observe ROOT --name NAME [--repo o/r] [--id N]`.

## 📊&nbsp;What the dashboard shows

- **Utilization**: busy runner-seconds over online runner-seconds, fleet and per machine. Machine samples are kept 7 days, so utilization, available runner minutes and peak hour cover at most 7 days.
- **Queue time**: from GitHub creating a job, or letting it go when an approval or a concurrency group held it, to one of your own runners, with or without an agent, picking it up. A window holds the waits that ended in it; GitHub-hosted jobs, third-party jobs and jobs still waiting are left out. Jobs cancelled while waiting for a self-hosted runner count too, with their wait running until the cancel; that includes jobs held by a concurrency group or an approval, which GitHub's final record does not tell apart. It shows p50 and p95 overall and per label set, p99 overall. The Overview goes back 14 and 30 days (90 once job history reaches back 60 days), with median, p95 and p99 per day from 14 days. Job records are kept indefinitely.
- **Duration**: job start to completion. Skipped jobs and re-run copies are left out; running jobs are shown separately.
- **Benchmarks** shows how many successful runs had a recorded duration for each job and runner. With at least 3 such runs, you can compare medians and see the p90, median queue time and ratio to the fastest in the details. Choose **Scheduled runs only** to keep just jobs triggered by a GitHub schedule. For example, this separates nightly full Storybook sweeps from pushes that check only changed stories. Choose **All runs** to clear the filter, even if no results match.
- **Capacity (an estimate)**: merges per day, runner minutes per merge and available per day, load at a target merge rate, headroom in merges per day before load reaches 70 %, peak-hour utilization, and workflow wall time p95 for your busiest pull request workflow. Merges per day counts distinct commits pushed to each watched repo's default branch, direct pushes included.
- **Minutes**: job minutes that ran on your fleet, beside those on your runners without an agent and on other runners, with their shares. Both of the first two count as your own runners.
- **Your runners without an agent**: jobs that ran on self-hosted runners AgentSmith can't see a machine for. Install the agent to see them. Any self-hosted runner that matches no known service counts as yours; if a service runs it, name it under Jobs → **Manage providers…**
  - GitHub's larger runners can be counted here by mistake: one with its own name, label and runner group looks like a self-hosted runner, so **Minutes** can count time GitHub bills as your own. If you use them, add a provider rule with their label prefix, named "GitHub larger runners".
- **GitHub-hosted, third parties and Other**: each has its own row. GitHub-hosted is a heuristic (GitHub's runner groups and names). "Other" is a runner that can't be identified.
  - A runner of yours lands in "Other" when its job asks for a label that starts with `ubuntu-`, `windows-` or `macos-` (for example `macos-m2`) without `self-hosted`. Add a provider rule with that label or the runner's name as the prefix, named "Your runners without an agent", and it counts as your own.
  - Pick a prefix only those runners have: `ubuntu-` would match GitHub-hosted jobs as well.

## 🔒&nbsp;Security model

The dashboard is meant for a private network: Tailscale, WireGuard or a trusted LAN (a trusted LAN needs TLS). Picture: [How AgentSmith works](how-it-works.md#5-security-model-in-one-picture).

> [!WARNING]
> Never attach runners to public repos that run workflows from fork pull requests, unless you set up the three controls in [Using self-hosted runners on a public repo](public-repos.md) and accept the residual risk it describes.

- **Private by default.** The server listens on loopback port 7878; `--tailscale` binds only the Tailscale address; any other address needs an explicit `--listen`. Plain HTTP beyond loopback needs the admin's opt-in (`--tailscale`, or `--insecure-http` for another encrypted overlay). Without it or TLS the server refuses to start.
- **Agent transport.** `agentsmith join` and the agent refuse a plain `http://` dashboard that is not loopback unless enrolled with `--allow-http`. Over HTTPS the certificate is always verified. The installer downloads from `https://` only with curl, told to refuse any redirect to plain HTTP; wget, which cannot, is used only for a plain `http://` dashboard. Fetch the installer with the dashboard's command: no redirect, and it runs only after a complete download.
- **Login.** One admin account. The password is generated at init and stored as a bcrypt hash; `agentsmith server passwd` resets it. Sessions are `HttpOnly`, `SameSite=Strict` cookies, and logins are rate-limited.
- **Join tokens** expire (default 1 hour) and are single-use by default. The server stores only their hash. The installer takes the token from `AGENTSMITH_JOIN_TOKEN` or a prompt without echo, passes it to `agentsmith join` on stdin and never prints it. A pasted command leaves it in shell history (step 7).
- **The agent credential only sends heartbeats** for its own machine. It cannot read dashboard data or mint GitHub tokens. Revoking a machine in the UI cuts it off.
- **GitHub tokens** live only in the server's database (a `0600` file in a `0700` directory). No API returns them; Settings shows only whether each is configured. Use the two least-privilege tokens from step 6. Runner registration tokens reach `config.sh` through its environment and are never logged or stored.
- **Separate OS accounts.**
  - Run the dashboard under an account no CI job runs as, or a job could read its database. Keep its binary, data directory and service files unwritable by any account that runs CI jobs.
  - The agent and its managed runners share one OS account and one trust domain: a job can read and rewrite the agent's config and interfere with sibling runners. From AgentSmith it gains only forged heartbeats for that machine. Give that account no sudo.
  - A root agent only observes runners and never starts managed ones.
  - The agent refuses to start when its home, or any directory above it, is owned by another account or writable by group or others (so not under `/tmp`).
- **AI agents over MCP** use API tokens (`ask_…`) accepted only on `/mcp`. Read access is the default (30, 90 or 365 days). With operate enabled, an admin can grant individual drain and join command tools for 7 or 30 days. The dashboard asks for the admin password again to create a token. Tokens are shown once, stored as hashes, revocable at once and revoked by a password reset. A token in an agent's config or environment is readable by that agent's tools; the `agentsmith mcp` bridge keeps it in a `0600` file instead. See docs/connect-an-agent.md.
- **One account per repo.** Put managed runners for different repos under separate OS accounts or machines; runners sharing an account can tamper with each other.

Known limits:

- A self-hosted runner runs whatever a workflow tells it to, as the runner's OS user. Treat CI machines as able to run code from anyone who can push to the repos they serve.
- Plain HTTP is acceptable only over an encrypted overlay network. `/install.sh` and `/dl/*` are unauthenticated and exactly as trustworthy as the network path to the dashboard.
- Installing or upgrading an agent from the dashboard (its command, or `agentsmith upgrade`) trusts the server: whoever controls the server host or its `dist/` decides what the agent runs. `agentsmith upgrade --sha256 HEX`, with a digest read from the release's `checksums.txt` somewhere else, is the one check that does not depend on the server. Releases are not signed yet.

## 🧰&nbsp;CLI reference

```
agentsmith server init [--tailscale | --listen ADDR] [--public-url URL] [--insecure-http] [--data-dir DIR]
                       [--password-stdin | --password-file F] [--json]
agentsmith server [run] [--data-dir DIR] [--listen ADDR] [--tls-cert F --tls-key F] [--demo]
agentsmith server passwd [--password-stdin | --password-file F]
agentsmith server token create [--short] [--ttl 1h] [--uses 1] [--runner-repo o/r --runner-labels size-s --runner-count N] [--json]
agentsmith server api-token create --name NAME [--expires 30d|90d|365d] [--json] | list [--json] | revoke ID
agentsmith server github set-token [--provision] [--token-file F]   # else stdin
agentsmith server burst set-credential azure|github | clear-credential azure|github   # set: on stdin
agentsmith server scaler set < settings.json
agentsmith server github token-source set (--url URL [--credential-file F] | -- PROGRAM [ARG...]) [--no-check] | check | clear
agentsmith server github app-token --app-id ID --installation-id ID --key-file F
agentsmith server watch add|remove|list [owner/repo]
agentsmith server doctor [--json]
agentsmith server update run --check | status [--json]   # would a newer signed release go in? It can't install yet
agentsmith join <server-url> [-] [--token-file F] [--allow-http] [--name NAME] [--json] [--re-enroll]
agentsmith join --check <server-url> [--allow-http]
agentsmith mcp <dashboard-url> [--token-file F] [--allow-http] | mcp login <dashboard-url> [--allow-http]
agentsmith agent [run]
sudo agentsmith agent provision allow|deny OWNER|OWNER/REPO; agentsmith agent provision list
agentsmith runner list [--json] | add … [--json] | remove NAME | unobserve ROOT | observe ROOT --name NAME [--repo o/r] [--id N]
agentsmith service install|uninstall|status server|agent [--user USER]
agentsmith status [--json]
agentsmith doctor [--json]
agentsmith upgrade [--server URL [--allow-http]] [--check] [--allow-downgrade] [--sha256 HEX] [--force] | --rollback
agentsmith version [--features | --protocol]
```

| Command | What it does |
|---|---|
| `server init` | Creates the config, data directory and admin password (printed once). `--password-stdin` sets your own; `--password-file F` writes it to a `0600` file instead. |
| `server [run]` | Runs the dashboard. `--demo`: an in-memory database with fake machines and jobs. |
| `server passwd` | Resets the admin password; same `--password-*` flags as init. |
| `server token create` | Creates a join token, optionally with a runner spec. `--short` makes a short join link. |
| `server api-token create\|list\|revoke` | Scoped API tokens for AI agents over MCP (docs/connect-an-agent.md). `create` prints the token once. `server passwd` revokes them all. |
| `server github set-token [--provision]` | Stores the poll token, or with `--provision` the provision token. |
| `server burst set-credential\|clear-credential azure\|github` | Stores or removes a credential for on-demand VMs (SPEC.md §3.8). No request carries them yet: this version can't create VMs. |
| `server scaler set` | Changes the settings for starting and stopping existing machines (SPEC.md §3.10), the fields of the JSON object on stdin. This version only records what it would do. |
| `server github token-source set\|check\|clear` | Where the dashboard gets installation tokens of your own GitHub App to poll with ([docs/github-app.md](github-app.md)). Restart the server after `set` or `clear`. |
| `server github app-token` | Signs with a GitHub App's key file and prints one installation token as JSON. |
| `server watch add\|remove\|list` | Manages the watched `owner/repo`s. |
| `server doctor` | Checks config, data dir modes, listen/TLS policy, health, GitHub token and `dist/`. Read-only. |
| `join` | Enrolls this machine. The token comes from stdin (`-`), `--token-file` or `AGENTSMITH_JOIN_TOKEN`. Already enrolled with that dashboard, it changes nothing; `--re-enroll` makes a new identity. `--check` only prints `none`, `enrolled`, `revoked`, `unverified` or `other`. |
| `mcp` | Stdio bridge from an AI agent's MCP client to the dashboard's `/mcp`. The token comes from `--token-file`, `AGENTSMITH_MCP_TOKEN` or the file `mcp login` saved (`0600`, tied to that dashboard). |
| `agent [run]` | Runs the agent: stats, runner discovery, heartbeats, managed-runner keeper. |
| `agent provision allow\|deny OWNER\|OWNER/REPO`, `agent provision list` | The root-owned allowlist of repos (or whole owners) whose runner orders this machine accepts (SPEC.md §3.5). `allow` and `deny` need root. |
| `runner list` | Lists the runners on this machine, with the labels of the managed ones. |
| `runner add --repo o/r [--labels size-s] [--no-default-labels] [--count N] [--token -]` | Downloads, verifies and registers a managed runner named `<os>-<arch>-<n>`, with GitHub's default labels unless `--no-default-labels` is given. Refuses to run as root. |
| `runner remove NAME [--token -] [--force]` | Stops, unregisters (with a removal token) and deletes a managed runner. Refuses while it is busy unless `--force`. |
| `runner observe ROOT --name NAME [--repo o/r] [--id N]` | Names a runner the agent cannot identify on its own; `--id` is its GitHub runner id. |
| `runner unobserve ROOT` | Removes one observe entry, leaving the runner and its files alone. Keep the entry while the runner's folder exists; remove the folder first. |
| `service install\|uninstall\|status server\|agent [--user USER]` | Manages the launchd or systemd service. As root: a system service running as `USER`; otherwise a per-user service. |
| `status` | Shows enrollment, dashboard reachability, the agent's state (`agent.state`) and runners. |
| `doctor` | Checks install, service, server connectivity and credential, runners and GitHub reachability; prints a fix for each problem. Read-only. |
| `upgrade` | Makes the agent binary the dashboard's own build and restarts only the agent service; runners keep running. `--check` only reports. `--rollback` swaps back to `agentsmith.prev`. |
| `version` | Prints the version. `--features` lists this build's optional features. |

Every command runs without prompts. `--json` prints one JSON object on stdout.

Exit codes: 0 ok, 1 error, 2 usage, 3 not configured, 4 server unreachable, 5 auth refused, 6 doctor found a failing check (SPEC.md §8). `upgrade` differs: 3 means the new binary did not start and the old one is restored, 4 means the upgrade could not be confirmed or restored (SPEC.md §9.1).

## 📦&nbsp;Building from source

Requires Go (the version in `go.mod`). No cgo.

```sh
git clone https://github.com/agent-grid/agentsmith
cd agentsmith
make build      # bin/agentsmith
make test       # go test -race ./...
make lint       # gofmt and go vet
make dist       # dist/: six standalone binaries, checksums.txt, install.sh and install.ps1
```

- `make dist` builds `agentsmith-<os>-<arch>` for darwin and linux, and `agentsmith-windows-<arch>.exe`, on amd64 and arm64. Set the version with `make dist VERSION=v0.1.0`.
- Copy `dist/` into the dashboard's `<data-dir>/dist/` (Full setup, step 4).
- On Windows, `make install-test-windows` runs the PowerShell installer's checks without installing anything.

The installer on its own:

```sh
AGENTSMITH_BASE_URL=http://localhost:8000 AGENTSMITH_INSTALL_DIR="$HOME/bin" sh scripts/install.sh
```

`AGENTSMITH_BASE_URL` is any directory holding the binaries and `checksums.txt`; `AGENTSMITH_VERSION` a GitHub release tag; `AGENTSMITH_INSTALL_DIR` the destination. `sh scripts/install_test.sh` tests the installer against a local HTTP server. Release packaging: [packaging/README.md](../packaging/README.md).

## 🧪&nbsp;Development

A local dev server for the dashboard UI:

```sh
go run ./cmd/agentsmith server run --demo --dev --dev-ui .
```

It prints a one-time sign-in link (`<url>/__dev/signin?t=…`); a restart prints a new one.

- `--dev-signin-file F` also writes the link to a `0600` file.
- `--dev` listens on loopback or `localhost` only, refuses a data dir whose `public_url` is not loopback, never polls GitHub and keeps sessions in memory.
- `--dev-ui DIR` (or `AGENTSMITH_DEV_UI`) serves `web/static` and `docs/diagrams` from disk; the page reloads within a second of a change.
- The CSP and other headers stay as in production.

> [!CAUTION]
> Never use these flags on a real dashboard: `service install` refuses them and `server doctor` warns.

Details in SPEC.md §8, "Development".

## 📋&nbsp;Roadmap

Not in v0, planned or under consideration:

- Webhooks instead of polling
- Whole-org watch and org-scoped runners
- Ephemeral and just-in-time runners, and VM-per-job isolation
- Autoscaling
- Alerts
- A published Homebrew tap and apt repository
- Multiple users and SSO
- Automatic TLS
- Cache and artifact metrics
- Hardware cost inputs

Full list: [SPEC.md](../SPEC.md).
