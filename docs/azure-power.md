# Azure: start and stop existing VMs

The dashboard can read, start and deallocate Azure VMs that already exist, so that runner machines cost nothing while no job needs them. It signs in to Azure as an app registration with a certificate. This page is for the operator who sets that up: the certificate, and the rights the app needs.

It can never create, delete, resize or reconfigure a VM, nor change its shutdown time: the dashboard has no code for it, and the role below gives no right to it.

Every name and id on this page is a placeholder.

## What the dashboard asks Azure

These requests, each for one VM named by its full resource id, and one sign-in:

| Request | Why |
|---|---|
| `GET` the VM with its instance view | power state, tags and optional VM size for timing history |
| `POST …/start` | start it |
| `POST …/deallocate` | stop it and give up its hardware, which ends the compute bill |
| `GET` the operation that a `deallocate` or an enrolled `start` began | whether Azure still works on it |
| `GET` the VM's shutdown schedule, only with `guard_lead_s` set | whether Azure would turn it off by itself |

It never sends `powerOff`: a VM stopped that way keeps its hardware and keeps costing. Disks and a static public address are billed while a VM is deallocated.

When Azure gives no clear answer, the dashboard reads the VM instead of asking again. Before enrollment in the owner inventory, a start that had no effect after a minute is sent again, at most three times. After enrollment a start is sent only once. Check the operation in Azure using the request id in `agentsmith server scaler handsoff show`. An unresolved start raises an alert after 15 minutes. Verify that the request failed before using `handsoff settle-start` as described in SPEC §3.10. A saved operation must be readable and failed, and Azure must show the VM off. **A deallocate is sent once and never again:** a second one that comes late could turn off a machine that is on again and works.

So a stop with a lost answer stays open until Azure says that the VM is deallocated. Until then the machine gets no other start or stop, and after 15 minutes an alert says so (`stop_slow`). If the VM still runs, check it in Azure and deallocate it there: that ends the stop.

## 1. The app registration

Use an app registration of its own, with no other role and no client secret. Note its tenant id and client id (both are ids, not secrets).

```sh
az ad app create --display-name agentsmith-power
az ad sp create --id <client-id>
```

## 2. The certificate

Make the key **on the dashboard machine, as the account the dashboard runs as**. The key never leaves that machine: only the certificate, which holds no secret, is uploaded.

```sh
umask 077
mkdir -p /home/agentsmith/azure-power          # mode 0700
cd /home/agentsmith/azure-power
openssl req -x509 -newkey rsa:3072 -sha256 -days 90 -nodes \
  -subj "/CN=agentsmith-power" -keyout key.pem -out cert.pem
chmod 600 key.pem
```

Upload `cert.pem` to the app registration (**Certificates & secrets → Certificates → Upload certificate**), or:

```sh
az ad app credential reset --id <client-id> --cert @cert.pem --append
```

The dashboard refuses the key file unless all of this is true, and says which part is not:

- it is a regular file, not a symbolic link,
- it is owned by the account the dashboard runs as,
- group and others have no access to it (mode `0600` or `0400`),
- its directory is owned by that account or by root, and group and others can't write to it (use `0700`),
- it is an unencrypted RSA key of 2048 bits or more, in PEM, and belongs to the certificate.

The dashboard runs on macOS and Linux; on Windows every key file is refused.

No CI runner may run as that account, and no runner account may be able to read that directory or become that account.

**Renewal.** The certificate above ends after 90 days. Once it has ended the dashboard no longer signs in and neither starts nor stops anything. To renew:

1. Make a new key and certificate the same way in a new directory, and upload the new certificate with `--append`.
2. Move both new files over the old ones, at the paths in the settings. The dashboard needs no restart and no change of its settings: it reads the files again from 14 days before the end, and whenever Azure refuses the sign-in. Until both are replaced and fit together it keeps the certificate it has, and the warning says what is wrong with the files.
3. If you renew earlier than that, before the warning shows, restart the dashboard. Until then it uses the old certificate, and the next step would check the wrong one.
4. Check that the warning about the certificate is gone and the dashboard can read the machines. Then remove the old certificate from the app registration.

You can also point the settings at the new files instead. While a machine is being started or stopped that is refused, unless Azure can't be read.

## 3. The rights, per machine

Make a role with only these rights:

```json
{
  "Name": "AgentSmith VM power",
  "Description": "Read, start and deallocate a VM. Nothing else.",
  "Actions": [
    "Microsoft.Compute/virtualMachines/read",
    "Microsoft.Compute/virtualMachines/instanceView/read",
    "Microsoft.Compute/virtualMachines/start/action",
    "Microsoft.Compute/virtualMachines/deallocate/action"
  ],
  "NotActions": [],
  "AssignableScopes": ["/subscriptions/<subscription-id>"]
}
```

```sh
az role definition create --role-definition role.json
```

Assign it **on each VM the dashboard may stop and start, not on the resource group or the subscription**:

```sh
az role assignment create --assignee <client-id> --role "AgentSmith VM power" \
  --scope /subscriptions/<subscription-id>/resourceGroups/<group>/providers/Microsoft.Compute/virtualMachines/build-1
```

The dashboard also reads the operation that a deallocate began, at `/subscriptions/<subscription-id>/providers/Microsoft.Compute/locations/<location>/operations/<id>`. This role is enough for that (tried against Azure). If Azure refuses it all the same, or has no such record any more, the VM's power state decides; when the read fails for another reason, the stop stays open until it works again.

Checked against Azure with a read-only run: the certificate sign-in is accepted, the read with instance view (`GET` on the VM with `$expand=instanceView`) works with this role, and a VM or resource group without the assignment is refused with `403 AuthorizationFailed`. Whether the read also works without the `instanceView/read` right has not been tried, and Microsoft's pages don't say; it is a read-only right, so it stays in the role. Start and deallocate work with it too, tried on a throwaway VM:

- Azure accepts a deallocate also while the VM starts, while another deallocate is under way, and when the VM is off already.
- The VM service repeats our request id, in what it accepts and in what it refuses (`OperationNotAllowed`, `NotFound`). Azure Resource Manager in front of it does not: `AuthorizationFailed`, `InvalidAuthenticationToken` and `ScopeLocked` (a read-only lock) come without it. The dashboard counts these three as refused too; any other refusal without the id leaves the stop open.

`TestLive` in `internal/azurepower` asks these questions again. It is skipped unless its settings are given; use a throwaway VM only.

Don't use `Virtual Machine Contributor`: it can also delete and reconfigure. A machine without the assignment can be listed in the settings, but the dashboard can't read it and so never stops or starts it.

## Start only machines that Azure turns off by itself

When the dashboard is down, nothing stops a machine that is on. Each VM can have a daily shutdown time in Azure ("auto-shutdown") that turns it off without any computer of yours. For that to be a guard and not a nuisance, a loop **outside the dashboard** has to keep moving the time on, for example every 15 minutes to 6 hours ahead. If the loop stops, Azure turns the machine off at the last time that was set, with any job on it.

The dashboard never writes that time. With `guard_lead_s` in the scaler's settings it checks it before every start: the schedule is enabled, for this VM, daily and in UTC, at least `guard_lead_s` seconds are left, and the time was seen to move forward in the last 40 minutes. Set it to the loop's lead less twice its interval, such as `19800` (5½ hours) for 6 hours. The least is 2700.

The loop must also renew machines that are off, since those are the ones to be started.

It needs one more right, on each VM's **schedule** and read-only: `Microsoft.DevTestLab/schedules/read`. Not yet tried with a role that holds only this right. Until it is there, every start is refused with "its shutdown time in Azure can't be read: Azure does not allow it".

```json
{
  "Name": "AgentSmith shutdown time reader",
  "Description": "Read the shutdown schedule of a VM. Nothing else.",
  "Actions": ["Microsoft.DevTestLab/schedules/read"],
  "NotActions": [],
  "AssignableScopes": ["/subscriptions/<subscription-id>"]
}
```

```sh
az role assignment create --assignee <client-id> --role "AgentSmith shutdown time reader" \
  --scope /subscriptions/<subscription-id>/resourceGroups/<group>/providers/Microsoft.DevTestLab/schedules/shutdown-computevm-build-1
```

To undo it: set `guard_lead_s` to 0 first, or no machine is started any more, then run `az role assignment delete` with the same three arguments.

### The alarm when the loop stops

As soon as `guard_lead_s` is set, also with starts off or the scaler in mode `off`, the dashboard watches the shutdown times of all listed machines, on or off. Settings shows how many are renewed.

| The dashboard says | Meaning |
|---|---|
| `guard_ends` | Azure turns off a machine that is on: its time was not renewed for over 40 minutes, or too little is left. Repair the loop, or move the time on in Azure by hand. The dashboard does not do it |
| `guard_silent` | the same for machines that are off now |
| `guard_unread` | the times can't be read, so nobody knows here whether they are renewed. If it says that Azure does not let AgentSmith read them, check the right above |
| `guard_missing` | a machine has no usable shutdown time |

The alarm comes 40 to 50 minutes after the last renewal, so keep the loop's lead well above 50 minutes. Run the loop on another computer than the dashboard, or both go silent together.

**A machine that you set aside** (`handsoff`) may be left out by the loop. Then whoever holds it moves its shutdown time on in Azure. If it is on, the alarm comes when less than half of `guard_lead_s`, or less than an hour, is left. If it is off, there is none, except the warning `guard_missing` when its schedule is on but not a daily one in UTC. The dashboard knows only its own list: a machine that is left out by the loop alone raises the full alarm. So set it aside here too.

**After you first set it, starts are refused for up to about 20 minutes** with "waiting to see its shutdown time in Azure renewed once". That is no fault: one look can't tell a time that is renewed from one that is left over. Turning starts on is refused until then as well. A restart of the dashboard does not begin the wait again.

## What a stop needs besides

Before the dashboard stops a machine, its runners must not be able to get a new job for 5 minutes. Otherwise GitHub could hand one a job in the last second, and that job would be lost. For that, another program has to take the job labels off the machine's runners at GitHub and put them back afterwards. The dashboard only asks for it and checks. **Until you run such a program no machine is stopped,** and the settings card says "Waits until its job labels are off". `agentsmith keeper` is one: [keeper.md](keeper.md) says how to set it up.

Such a program reads the tool `scaler_holds` over [MCP](connect-an-agent.md). It gives the runners of a machine in phase `hold` the single label `stop-hold`, and those in phase `release` their old labels. For the dashboard to accept it:

- **Every runner of the machine has to belong to an organization.** Those of a repository aren't held, so also none added with `agentsmith runner add`.
- **No runner of the machine may have GitHub's own labels** (`self-hosted`, its system, its architecture), because they can't be taken off. Register such a runner again without them, for the organization:
  1. Change the `runs-on` of its jobs to its own labels alone, such as `runs-on: size-s`. A job that asks for `self-hosted` won't reach the new runner.
  2. Take the old runner off GitHub. For one that AgentSmith added, get a removal token on a computer where you are signed in to GitHub, `gh api -X POST repos/acme/web/actions/runners/remove-token --jq .token`, and pipe it on the machine to `agentsmith runner remove NAME --token -`. Without a token only the machine forgets it: the old one stays registered at GitHub with its old labels until you delete it there.
  3. Add a runner to the organization as GitHub describes it in the organization's settings (Actions, Runners, New runner), with `--no-default-labels --labels size-s` added to `config.sh` and `--runnergroup` for its group.

  If the new runner gets the name of the old one, the dashboard goes by what the agent reports until it has read GitHub's runner list again. With an agent too old to report such runners it still counts the default labels for waiting jobs, and suggests no `runs-on` line for that runner. That corrects itself, normally within a few minutes.
- **A runner of an organization** has to be in a group that is limited to selected repositories, and the dashboard has to watch all of them.
- **No workflow may ask for the label `stop-hold`.**
- **The waiting jobs** have to be read at least every 90 seconds (`queue_interval_s`; with a GitHub App it is 60 unless you change it).
- **The program must not act on an answer that is over a minute old.** The dashboard closes a hold 2 minutes after its end at the earliest. A `stop-hold` that is set later belongs to no hold: the runner gets no jobs, and the dashboard doesn't warn.

One machine is held at a time. `max_held` in the scaler's settings allows more; set the same number in the program. With `guard_lead_s` set, no new hold is asked for in the last hour before the machine's shutdown time in Azure. A machine isn't started again before the dashboard has seen its old labels back.

The warning `hold_not_set` means that 2 minutes after the dashboard asked for a hold GitHub still doesn't show `stop-hold` as the only label of its runners: the program isn't running, doesn't know the machine, or allows fewer machines at once than `max_held`.

A job that waits and could run on the machine ends the hold, so with one pool of equal runners machines are stopped only when nothing waits. See SPEC.md §3.10 "The hold before a stop".

**In a busy hour the dashboard may put stops off.** Its checks before a stop get only those GitHub requests that are left when the reads of the waiting jobs and the starts have theirs. When there are none, the settings card says "there is too much to read at GitHub at once" and the 5 minutes begin again. After 15 minutes without a stop the machine gets its old labels back, and its turn comes again later. No job is lost by this, and starts come first; the machine only stays on longer. If the card says so in quiet hours too, another tool may use up the requests of the same GitHub App. The Overview shows how many are left.

**Some machines can never be stopped this way,** because their last check needs more requests in one go than can ever be left. The dashboard then doesn't hold them, and the card says how many requests the check needs at least and how many it can have at most. Any of these helps, without a restart:

- **Let fewer repositories use the machine's runner group.** The check asks GitHub 7 times for each. With the default setting a machine with up to 40 is stopped, with 2,000 requests an hour one with up to 27, with 1,000 one with up to 13. With up to 42, 31 or 15 it is stopped only when the check happens to run on past a full minute, and with more never.
- **Have fewer runs open in those repositories.** The check asks once for each run that waits or is in progress, even if these runners can't take its jobs. With the default setting a machine with two repositories is stopped with up to about 270 runs open in them.
- **Raise the limit if it was lowered** (Settings → GitHub → **GitHub App: requests per hour**). With fewer than about 510 an hour no machine is stopped. More than 3,000 doesn't help here: the checks get no more than that.

**Slow answers from GitHub lower these limits,** because the last check has only 14 seconds. When an answer takes 0.3 seconds, the limit is about 24 repositories, or about 144 open runs in two repositories. A machine with more is held again and again and not stopped, and the card says "GitHub answered too slowly".

All these limits are for waiting jobs that are read every 60 seconds, the default with a GitHub App (`queue_interval_s`). Read every 30 seconds with 1,000 requests an hour, no machine is stopped at all.

**The warning `stop_unproven`** comes when a machine should be off, but for 2 hours no check could prove that its runners have no job. It costs money meanwhile. The warning names the cause and what helps. A single failed check raises none. If you turn the machine off yourself, stop its runners first: one could get a job at any moment.

## Limit starts on a shared Linux machine

In its entry in the scaler's `machines` list, set `"os":"linux"` and add a nonempty list such as `"linux_wake_labels":["docs","linux-checks"]`. A matching runner must have access to the repository and every requested label. Platform labels can narrow a match. They cannot start the machine on their own. Read them back from the scaler settings in the API.

An observed service disabled on purpose cannot start a shared machine. Keep its registration available for the final offline and assignment checks. An unexplained missing listener prevents a stop.

Leaving out the field lets any matching job request a start under the ordinary rules. Removing it or adding labels requires the admin password while either switch is on. An empty array is rejected. To prevent all starts for one machine, take it off the list. Do this before rolling back to a server that predates this setting. See SPEC.md §3.10 for the checks before sending and after a start.

The scaler checks jobs and runners again before stopping. If these checks take too long, the machine stays on and the warning shows how long it has waited. A job assigned after the final read can still be interrupted. Use the job ID in the alert to check the run before retrying it.

## What can go wrong

| The dashboard says | Meaning |
|---|---|
| `credential` | No sign-in: the certificate has ended or is not yet valid, is not the one uploaded to the app registration, or the tenant or client id is wrong |
| `forbidden` | Signed in, but the role is not assigned on this VM |
| `not_found` | No VM with this resource id |
| `conflict` | The VM is busy with another operation, or in a state that does not allow this one |
| `locked` | A read-only lock is on the VM, its resource group or the subscription, so a stop is refused |
| `rate_limited` | Azure asks for fewer requests |
| `unavailable` | No usable answer from Azure. A start or stop may have happened all the same: the dashboard reads the VM to find out |
| `invalid` | Not the full resource id of one VM (`/subscriptions/…/resourceGroups/…/providers/Microsoft.Compute/virtualMachines/…`), so nothing was sent; or Azure called the request itself wrong |
