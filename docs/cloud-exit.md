# Move from AgentSmith Cloud to a self-hosted dashboard

Keep your existing history as a private, searchable HTML file. The self-hosted dashboard starts collecting its own data when you connect GitHub and enroll machines. The history command runs offline and leaves the dashboard database, agents, and runners untouched.

## 1. Save history while you still have access

1. Sign in to Cloud as the workspace owner. Check the selected workspace, devices, GitHub repositories and last sync. Resolve any missing access or stale sync before taking your final snapshot. The export includes only retained data and repositories you can still access.
2. Go to **Workspaces → Export JSON**. Verify your identity again if prompted. Save the download as `agentsmith-workspace.json` in a private local directory. Use a separate directory for each workspace. On Linux or macOS use mode `0700` for the directory and `0600` for the JSON. On Windows use a private folder on a local fixed drive.
3. Check that only you can read the report folder. On macOS, choose a folder without extended ACLs. On Windows, only your account, SYSTEM and Administrators may have permissions, including inherited permissions. Avoid shared folders and redirected paths.
4. In that directory, run the following command with a verified AgentSmith release that includes Cloud history support.

```sh
agentsmith cloud history --file agentsmith-workspace.json --out history.html
```

Open `history.html` locally. Check the workspace name and UTC export time. Expand **Metric samples** on a device and **Selected repositories** under GitHub. Compare the device counts and jobs with Cloud. A dash means the value was unavailable. Missing job times are allowed. If known times run backwards, the reader rejects the file. Download a new snapshot and keep the original for comparison. Runner counts and job registration IDs are separate because Cloud omits device-to-runner mappings from the export.

The command reads one regular version 1 JSON file up to 32 MiB and creates a **new** HTML file up to 96 MiB, with mode `0600` or a private Windows ACL. Choose a different output name for every snapshot. It refuses an existing destination, invalid input or a size overflow without truncating history. For an unsupported export, keep the original JSON and use a compatible reader before retiring Cloud.

Both files can reveal device aliases, repository names, activity and timestamps. Keep them private and back them up securely. The page contains no scripts or external resources. It works without a Cloud login. Anyone with a copy can read it even after you delete the workspace. Never put either file in a public web directory or use it as a server database or restore archive.

## 2. Start the self-hosted dashboard

1. On a fresh Linux or macOS host, follow [Full setup](setup.md) to install the dashboard with the server installer (`--server`), stage the matching release files and sign in. Use a private address reachable from each machine. If you already have a self-hosted dashboard, sign in there and keep its current data directory.
2. Open **Settings → Connect GitHub** on the self-hosted dashboard. Authorize its own connection and select the repositories listed in the offline page. Check that the sync succeeds. Cloud grants, members, invitations and device credentials do not transfer.
3. Decide which machines should report to this server. The self-hosted agent reports host and runner details beyond the Cloud personal reporter. Review [what the agent reports](setup.md) before enrolling a personal device.

## 3. Enroll each machine

Cloud pairing and self-hosted enrollment are independent. A machine with only a Cloud reporter needs a **new** enrollment.

1. In the self-hosted dashboard, open **Machines → Add machine**. Leave **Also create a runner** off. Check the dashboard address and use a fresh single-use command for this machine only. Keep the command private.
2. On Linux or macOS, run the **macOS/Linux** command as the account that should run the agent. On Windows, run the **Windows** command in elevated 64-bit PowerShell. The installer enrolls the agent and installs its service. Existing runners remain observe-only. Do not register them again.
3. Verify that the machine appears **Online** in **Machines**, with a recent heartbeat. Check the expected runners and the next job for a watched repository. Run `agentsmith doctor` locally if a check fails. Repeat for each machine.

If the machine already has a self-hosted agent, keep its existing identity when it points to the intended dashboard. On Linux or macOS, `agentsmith join --check https://dash.example.com` checks the intended address without changing enrollment. Substitute your dashboard URL. If it reports `other` or `unverified`, stop and resolve that enrollment with its administrator. Moving a self-hosted agent with `--re-enroll` replaces its identity and clears its saved drain. A Cloud-only migration does not require this flag.

## 4. Retire Cloud reporting

After checking the new dashboard, stop `agentsmith report run` on each machine and disable any automatic restart you configured for that reporter. Leave the self-hosted agent service running. Take and verify a final export under a new filename if more history has accrued.

1. As the account that paired the device, use `agentsmith report status` to identify its workspace and device ID. In Cloud, select that workspace, open **Devices**, select the device and choose **Revoke device**. This deletes its Cloud history.
2. On the same machine, run `agentsmith report forget` as that account, then `agentsmith report status` and check for `Not paired.` Forgetting locally alone leaves the Cloud credential valid.
3. When everyone is ready, choose **GitHub → Disconnect GitHub** in Cloud. Remove the Cloud GitHub App installation and authorization in GitHub if no longer needed. Leave the self-hosted connection in place.
4. If you want to permanently remove the workspace for all members, use **Workspaces → Delete workspace** and confirm the workspace name. Check your saved copies first. Account deletion is separate and can affect other workspaces.
