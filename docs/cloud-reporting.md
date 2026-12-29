# Report a device to AgentSmith Cloud

Use `agentsmith report` to share a device's resource use with one workspace.
Start with **personal** for a laptop or desktop. Choose **ci** to include
specific existing GitHub Actions runners. The reporter makes outbound HTTPS
requests directly. It does not use environment proxy settings. Allow direct
HTTPS egress to the configured origin. It accepts no commands, starts no listener and never manages runners.

If the last slot is taken before confirmation, check the owner’s plan or
revoke an unused device, then start a new pairing. If confirmation is
uncertain, inspect the workspace and revoke any new credential first.

## Before you pair

1. Get the exact HTTPS origin from your workspace owner through a trusted
   channel. Replace `https://example.com` below. Omit any trailing slash or path.
   Open this address yourself in a browser and sign in as a workspace owner,
   or arrange for an owner to approve the pairing while you compare the details.
2. Follow the [verified installation guide](cloud-install.md) with an exact
   release tag from a trusted source. The installer verifies the signed
   attestation for the chosen platform and release. Stop on any error.
3. Use the verified binary in the installation directory. The examples use
   `agentsmith` as shorthand for `~/.agentsmith-cloud/agentsmith` on Linux and
   macOS or `& ~/.agentsmith-cloud/agentsmith.exe` in Windows PowerShell.
   The installer leaves your command path unchanged. Check the installation
   with `report --help` before pairing.
4. Use an ordinary account without elevation. On CI hosts use a dedicated
   reporter account separate from runner and job accounts. Keep its profile,
   executable, command path and startup configuration out of job-writable
   locations. Anyone running code as that user could read the credential or
   change the reporting destination. Keep the system clock synchronized.

## Pair and check the first report

Choose an explicit neutral alias. Avoid real machine names or identifying
details. The alias, mode, operating system and architecture go to Cloud when
you start pairing.

```sh
agentsmith report pair --origin https://example.com --alias build-1 --mode personal
```

For a CI machine, substitute this command. Each `--runner` takes
`owner/repository:numeric-registration-ID=absolute-runner-directory`.
Use the repository and registration ID you verified in GitHub, and the
exact directory above the listener's `bin` directory. Repeat the flag for
each additional runner. On Windows use a local drive path such as
`"acme/web:42=C:\ci\runner"`.

If you need a runner, register it separately through GitHub's Actions
settings. Restrict its repository and workflow access to trusted code.
Keep unreviewed fork jobs off persistent runners. Never paste a registration
credential into the reporter. Check the numeric ID against the current
registration before sharing it. The reporter only needs process visibility,
so leave runner files and service permissions alone.

```sh
agentsmith report pair --origin https://example.com --alias build-1 --mode ci --runner "acme/web:42=/srv/actions-runner"
```

1. Enter the short pairing code in the intended workspace. Keep the code
   private. The owner should verify the alias, mode, platform and all six
   match digits against the terminal before approving. Deny unexpected
   requests. Pairing expires after ten minutes.
2. Back at the terminal, compare **both the workspace name and ID** with the
   dashboard. Only type `yes` if both match and you intend to share with that
   workspace's members. Never pipe an automatic answer. Cancel with Ctrl+C
   if unsure. If confirmation was interrupted, check for and revoke any
   newly created device before retrying.
3. Run `agentsmith report status` to check the stored pairing. This is a
   local check. Run `agentsmith report run` and check the dashboard for
   a fresh observation. Stop with Ctrl+C before setting up a background job.

### What leaves the machine

After pairing, a report typically goes out every 15 seconds. It contains
a timestamp and available CPU, memory and disk percentages. Disk usage is
for the volume holding reporter state. Missing measurements stay unknown.
Personal mode skips runner discovery entirely.

CI mode matches the selected directories against the local process list
and, on Windows, service information. Only live matches contribute a
repository, numeric runner ID and busy flag. With no selections, the runner
list is empty. A failed scan reports unknown. Paths, process arguments, runner
names, job content and runner credentials stay off the wire. The reporter
does not read runner files. The association is your local assertion. Check
it again after a move, replacement or re-registration. Treat process-based
activity as an observation, never as authorization or proof a job is safe.

Cloud receives requests directly over HTTPS and can see the network source.
A reporting interruption can mean sleep, loss of connectivity or a stopped
reporter. The reporter retries temporary failures with increasing randomized
delays up to five minutes, sending a fresh sample after each pause. It skips
missed samples. Check the clock for stale reports. For a rejected credential,
check revocation with the owner. For a redirect or unexpected reply, verify
the original address and reporter version before continuing.

## Start in the background as the paired user

Use one of the options below. Change executable paths to the verified
binary. These jobs run in the user's session. A logged-out or sleeping
device may stop reporting. Keep pairing interactive and out of startup
files. Never add a credential to arguments or a service definition.

### Linux with systemd

Save this file as `~/.config/systemd/user/agentsmith-report.service`.
Create the parent directories if needed. Use an absolute executable path.

```ini
[Unit]
Description=AgentSmith Cloud reporter

[Service]
ExecStart=/opt/agentsmith/bin/agentsmith report run
NoNewPrivileges=yes
UMask=0077

[Install]
WantedBy=default.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now agentsmith-report.service
systemctl --user status agentsmith-report.service
```

To remove it, run `systemctl --user disable --now agentsmith-report.service`,
delete only that unit file, then run `systemctl --user daemon-reload`.

### macOS with a LaunchAgent

Save the following as `~/Library/LaunchAgents/com.agentsmith.report.plist`
in the paired user's account. Create the directory if needed.

```xml
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
  <key>Label</key><string>com.agentsmith.report</string>
  <key>ProgramArguments</key>
  <array>
    <string>/opt/agentsmith/bin/agentsmith</string>
    <string>report</string>
    <string>run</string>
  </array>
  <key>RunAtLoad</key><true/>
</dict>
</plist>
```

```sh
plutil -lint ~/Library/LaunchAgents/com.agentsmith.report.plist
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.agentsmith.report.plist
launchctl print "gui/$(id -u)/com.agentsmith.report"
```

To remove it, run `launchctl bootout "gui/$(id -u)/com.agentsmith.report"`
and delete only that plist.

### Windows with Task Scheduler

The reporter checks the local application data directory and its ancestors
before creating any state. Use a private account directory on a local disk.
For offline tests, use a private temporary directory with trusted parents too.
A shared writable ancestor can cause a safe refusal. Do not weaken its ACL.

1. As the paired user, choose **Create Task**. Use the task name
   `Agent Smith Report` and the description **AgentSmith Cloud reporter**.
   Select **Run only when user is logged on**. Leave **Run with highest
   privileges** unchecked.
2. Add an **At log on** trigger for that specific account. For the action,
   select **Start a program**, browse to the trusted `agentsmith.exe`, and put
   `report run` in **Add arguments**. Use a trusted working directory.
3. In **Settings**, clear the execution time limit and select **Do not start
   a new instance**. Review battery conditions on a laptop. Save, choose
   **Run**, and verify a recent observation on the dashboard.

To remove it, disable, end and delete only `Agent Smith Report`.

## Disconnect, change selections or switch workspaces

Stop the background job first. Have an owner revoke the device in Cloud.
Run `agentsmith report forget` as the paired user to remove the local
credential and selections. Forgetting alone cannot revoke a copied
credential. If a device is lost, revoke it from another trusted device.
To change the origin, alias, mode or selected runners, pair again.

The reporter stores `device.json`, an empty coordination file and a private
`delivery` timestamp
in `~/.agentsmith-report` on Unix (directory `0700`, files `0600`) or
`AgentSmithReport` under the Windows account's local application data
directory (private ACL for the account, SYSTEM and Administrators).
Before sending, the reporter durably records the timestamp without storing
any metrics. A lost response or restart cannot replay it. Only a definitive
clock rejection permits reverting to the previous bound. After a clock
rollback it waits for a newer reading. Forgetting the credential also
removes this timestamp. Keep these files local. Never copy them into a machine image, workspace,
log or support bundle. The empty lock file can remain after forgetting.
If storage checks fail, stop the reporter and check ownership, permissions,
links and local filesystem support. Revoke the device before recovering
damaged state. The reporter never imports or modifies a self-hosted
AgentSmith installation.
