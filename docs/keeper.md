# The keeper: hold runners before a stop

When the dashboard stops an Azure VM that nobody needs, GitHub could give one of its runners a job in the last second, and that job would be lost. `agentsmith keeper` prevents this: it takes the labels off the machine's runners before the stop and puts them back afterwards. It also moves the VM's daily shutdown time in Azure on while the dashboard is alive.

It is a program apart from the dashboard, with its own account and its own rights, so that nobody who gets into the dashboard can change runners. It decides nothing by itself: the dashboard says which machine is to be held. The exact rules are in SPEC.md §3.12.

**It is off until you switch it on, and today it can't move shutdown times with the rights below:** Azure refuses the write (see "What it may do"). So don't set `act` yet, and leave on whatever moves these times today.

Every name and id on this page is a placeholder.

## What it may do

| Where | Right | Nothing else |
|---|---|---|
| GitHub | an App of its own with the organization permission **Self-hosted runners: read and write** | it only lists runners, reads one and sets its labels, and only for runners in its list |
| Azure VMs | an app registration of its own, for the listed VMs only: `Microsoft.Compute/virtualMachines/read`, `Microsoft.Compute/virtualMachines/instanceView/read` (is it on?), `Microsoft.DevTestLab/schedules/read` and `Microsoft.DevTestLab/schedules/write` | no start, no stop: not the role of [azure-power.md](azure-power.md). Assign the first two on each VM and the last two on each VM's **schedule**, which is a resource of its own (`…/providers/Microsoft.DevTestLab/schedules/shutdown-computevm-build-1`) |
| Azure Key Vault | the same app registration: **sign** with the one key of the GitHub App | it can't read the key |
| Dashboard | a read-only API token | |

Never give these rights to an identity that can start or stop machines, and never use one that something else uses.

**These rights are not enough to move a shutdown time.** Azure also asks for `Microsoft.Compute/virtualMachines/write` on the VM that the schedule belongs to, and without it refuses the write with 403 (`LinkedAuthorizationFailed`). The log then says `shutdown_failed`, the time stays as it is and the outside alarm gets no request. Don't give the keeper that right: with it, it could change the VM itself. There is no way around it yet. A smaller write (`PATCH`) doesn't help: in our trial Azure answered 200 and the time stayed the same, even with full rights. So after any write, also one by hand, only the time you read back counts.

## Before you begin

The keeper only helps beside a dashboard that has the MCP tool `scaler_holds` and whose scaler decides. Without a decision in the last 15 minutes it moves no shutdown time, and Azure turns the machines off at the time they have. So whatever moves these times on today stays on until section 5 says to stop it.

**The lead must fit the dashboard's start guard.** If `guard_lead_s` is set in the scaler's settings ([azure-power.md](azure-power.md)), the dashboard starts no machine with less time left than that. The keeper moves the time to `lead_s` from now, about every 15 minutes, so `lead_s` must be at least `guard_lead_s` plus 1800. With a guard of `19800` that is `21600`, the 6 hours of the loop described there. `lead_s` is at most `43200`, so a guard above `41400` doesn't fit. When you replace such a loop, take over its lead. A shorter one looks fine at first, because the old times are still far away, and hours later no machine starts any more (`guard_short`).

**Two rules while you change something.** They count in every step below, also while you wait for the check to fit.

- **No shutdown time runs out.** Azure doesn't wait, and a machine that is off now can be started a minute before its time and get a job. So look at the clock for every machine you are working on, on or off. When one has less than 30 minutes left, set its time in Azure by hand to about `lead_s` from now (in UTC), and look a minute later which time is there. You can do that at any moment, also while the keeper runs: if the two of you write at once, either time can stand, and both are far away.
- **Only the log proves that the keeper moves a time:** the line `shutdown time moved` with the `machine_id`, from after the last time that you or another program set it. The check only says that Azure has a usable time, not how far away it is. The outside alarm says that a time was read and is far enough away, and the dashboard says that it changed. None of them knows who did it. The line comes when the time is over 5 minutes nearer than `lead_s`, so normally within 20 minutes.

## 1. The account

Create a new account for it on the management host, never one that a dashboard or an agent has or had, without administrator rights and without a login. It must not be the dashboard's or the agent's account. `service install` refuses the ones it can recognize: root, your own, one with a dashboard's or an agent's files in its home, one that their system service runs as. On Linux it asks systemd which accounts are in effect, also for the keeper's own service. It can't see what comes later: never install the dashboard or an agent under this account. See for yourself that the account is in no administrator group (`id keeper`), and that it can't read the dashboard's data directory if that is somewhere else.

Its home directory must exist and belong to it: on macOS the service writes its log there, so `/var/empty` doesn't do. In that directory (mode `0700`) it needs these files, owned by it, mode `0600`:

- the dashboard's read-only API token,
- the certificate and key of its Azure app registration (made as in [azure-power.md](azure-power.md), with the keeper's account),
- the address of the outside alarm.

## 2. The outside alarm

A keeper that is dead can't tell you. Use a service that expects a regular request and tells you when it stops coming, at a secret `https` address. The keeper sends one once a minute, and only while everything is in order; a request that is refused is sent again in the next good round. A grace time of ten minutes is a good start. After each start the keeper first looks at every shutdown time, about eight a minute when Azure is slow. So with more than 50 machines take twenty minutes, with more than 100 forty. The secret must be in the path or the query of the address, not after a `#`.

## 3. The list

`/etc/agentsmith/keeper.json`, on macOS `/Library/Application Support/agentsmith/keeper.json`. It says which machines and runners may be touched and which labels are normal for them. The file and every folder above it must belong to root and be writable by nobody else, or the keeper refuses it. The keeper's account must be able to read the file and its folder: it locks that folder, so that only one keeper changes labels on the host.

```json
{
  "act": false,
  "hold_label": "stop-hold",
  "max_held": 1,
  "lead_s": 21600,
  "alarm_url_file": "/var/lib/agentsmith-keeper/alarm",
  "server": {"url": "https://agentsmith.example.com", "token_file": "/var/lib/agentsmith-keeper/token"},
  "github": {"app_id": "123", "installation_id": 456,
    "vault_key_id": "https://example-vault.vault.azure.net/keys/keeper/0123456789abcdef0123456789abcdef"},
  "azure": {"tenant_id": "00000000-0000-4000-8000-000000000002", "client_id": "00000000-0000-4000-8000-000000000003",
    "cert_file": "/var/lib/agentsmith-keeper/cert.pem", "key_file": "/var/lib/agentsmith-keeper/key.pem"},
  "machines": [
    {"machine_id": "m1",
     "azure_id": "/subscriptions/00000000-0000-4000-8000-000000000001/resourceGroups/ci/providers/Microsoft.Compute/virtualMachines/build-1",
     "runners": [{"github_id": 11, "name": "build-1-a", "scope": "acme", "labels": ["linux", "x64"]}]}
  ]
}
```

- `hold_label` is always `stop-hold`; any other is refused.
- While the keeper runs with `act`, nobody else edits the shutdown schedules of these machines: stop it before you change, turn off or delete one. Azure would lose an edit made in the moment between its read and its write. There are two exceptions: a time may be moved on by hand, by the first rule above, and one that doesn't fit may be repaired (`shutdown_unfit` below).
- List **every** runner of a machine. Count them on the machine itself: a runner that is missing in this list and in the dashboard shows up nowhere as missing, and goes on taking jobs while its machine is "held".
- A runner whose labels include GitHub's own (`self-hosted`, `Linux`, `X64`) can't be held, because GitHub doesn't let anyone take those off. Register it for the organization with GitHub's own `config.sh --no-default-labels --labels …`: `agentsmith runner add` only does repositories, and their runners can't be held. Jobs then reach it only when their `runs-on` names nothing beyond those labels, so not `self-hosted`.
- Nobody else may use the hold label, also not to set a runner aside by hand: the keeper would put that runner back after 20 minutes. No workflow may ask for it, or for a runner group without a label: such jobs would still reach a held runner.
- Each VM needs a daily shutdown in UTC in Azure. The keeper never makes one.

## 4. Try it without changing anything

As the keeper's account:

```sh
agentsmith keeper check --online
agentsmith keeper run --watch-only
```

The first compares the list with GitHub, Azure and the dashboard, and names what doesn't fit. The second does everything but write, and says what it would write. Both also work while `act` is false. Go on only when

- the check ends with exit 0, and doesn't say that the dashboard has decided nothing (with `--json`: `"deciding": true`),
- the preview ran for half an hour and reports nothing that stays, and what it would write is what you expect,
- `lead_s` fits `guard_lead_s`, as said above.

Neither command tries a write, so both look fine even though Azure refuses it.

## 5. Switch it on

**Stop here for now.** With the rights of this page Azure refuses to move the shutdown times (see "What it may do"), so whatever moves them today must go on running. The steps below are for the day when there is another way.

Automatic stops are still off at the dashboard, and the check says `Held now: none. Holds open for: none.` There must be only one program that moves the shutdown times, and only one that sets labels. The times reach hours ahead, so there is time for the change:

1. See that the shutdown times are at least an hour away, and keep an eye on them until the last step here is done.
2. Stop whatever moved them until now. Don't remove it yet.
3. Set `"act": true` in the list, then:

   ```sh
   sudo agentsmith service install keeper --user keeper
   ```

4. Wait for the first request at the outside alarm. It comes after the first good round, when every shutdown time was looked at once: within a minute or two for a few machines, up to 15 minutes for a hundred and 25 for two hundred. It proves that the keeper runs, that the dashboard decides and that every shutdown time was looked at. An address that is only valid proves nothing.
5. If it doesn't come within that time, switch the keeper off with all of section 6 and start the old program again. The log says why.
6. Wait until the log says `shutdown time moved` for every machine. If the old program had a longer lead, that comes only when its times are nearer than `lead_s`. If it doesn't come, go back as in step 5.
7. If `guard_lead_s` is set, wait until the dashboard's settings say that all listed machines are renewed, and no alert names the guard. That takes up to 40 minutes. Look again once the time of the old program is over (its lead after you stopped it): only then the new lead alone counts.
8. Only now remove the old program, rely on the keeper, and switch automatic stops on at the dashboard.

After a change of the switch, an organization, a sign-in or an address, or after `agentsmith upgrade`, run the install command again: the running keeper doesn't take those up by itself. When it sees such a change in the list it writes nothing more until then. Changed machines, runners, `max_held` and `lead_s` count from the next round.

## 6. Switch it off

A machine must not be left held, and labels must not come back while a stop is under way. The two rules of "Before you begin" count here too. The check has to fit for this, so first repair what it names, such as `shutdown_unfit` or the address of the alarm; both can be done while the keeper runs. So:

1. Switch automatic stops off at the dashboard, so that it asks for no new hold.
2. As the keeper's account run `agentsmith keeper check --online` until it ends with **exit 0** and says `Held now: none. Holds open for: none.` Anything else, also an error, means: wait, or look at what it names.
3. Set `"act": false` in the list. The running keeper sees that and writes nothing more.
4. Wait a minute and check again as in step 2. If something is held or open now, set `act` back to true, install the service again and begin at step 2.
5. `sudo agentsmith service uninstall keeper`. This removes the service only. The list, the secrets and the logs stay.
6. See that something else moves the shutdown times on, or Azure turns the machines off at the time they have. Then pause the outside alarm.

If a runner has only the hold label after that, don't set its labels by hand yet: first see at the dashboard that no hold is open for its machine, and in Azure that the machine is running or deallocated and has been for some minutes. A job that starts on a machine that is being stopped is lost. A hold of which the dashboard says "Waits until its job labels are back" is over and doesn't count: it closes only once they are back.

## Taking a machine out of the list

**The last one:** the list can't be empty. Switch the keeper off instead (section 6), with the list as it is.

A hold can come at any moment, also between your look and your edit. And a machine that the dashboard still starts needs somebody who moves its shutdown time on: with `guard_lead_s` it is not started otherwise. So the dashboard lets go of it first. The two rules of "Before you begin" count here too.

1. Switch automatic stops off at the dashboard.
2. As the keeper's account run `agentsmith keeper check --online` until it ends with **exit 0** and says `Held now: none. Holds open for: none.`
3. Take the machine out of the scaler's settings at the dashboard, or set it aside in the owner's record (`agentsmith server scaler handsoff` on the dashboard's host: `show`, then `set --apply` with the new record; SPEC.md §3.10, "Owner exclusions"). Without `--apply` it is only a preview, and a record that was never made (version 0) can't be begun while starts are on: then take the machine out of the settings. Look that `show` or the settings say what you want. From now on the dashboard neither stops nor starts it. If the dashboard refuses because a machine is being started, wait until that is over. A start that was already sent can also still come after the change: wait until the dashboard shows none under way for this machine; for the owner's record, until `show` says `protected_clear`.
4. Take the machine out of the keeper's list. Keep a copy of its entry.
5. Wait a minute and check again as in step 2. If it names a held runner or a hold for a machine that is not in the list, put the entry back exactly as it was: the keeper then releases the machine. Begin at step 2.
6. Now nobody moves this machine's shutdown time on: Azure turns it off at the time it has, also under a job. Let something else move it on if the machine is to stay on.
7. Switch automatic stops on again, if they were on.

Leave the machine's schedule in Azure on as long as the dashboard has the machine in its settings and not set aside. With starts on and `guard_lead_s` set, the dashboard doesn't start a machine without a usable shutdown time, and doesn't let you switch stops on again while there is one.

### Putting it back

**Not for now either,** for the same reason as section 5: the keeper would have to move the time, and Azure refuses that.

First the keeper takes over its shutdown time, then the dashboard gets it back. The two rules of "Before you begin" count in each step.

1. Stop whatever moved its shutdown time on meanwhile. Then set that time in Azure to half an hour less than `lead_s` from now, or a little earlier, but never to less than an hour from now. The keeper leaves a later one alone, and you could not see whether it works.
2. Put the machine into the keeper's list, and wait until `agentsmith keeper check --online` ends with exit 0 and doesn't say that the dashboard has decided nothing.
3. Wait until the log says `shutdown time moved` for this machine, from after step 1 and after any time you set by hand since, and Azure shows that time. A few minutes are enough for a small list, or 20 after a time you set by hand. If it hasn't come by then, go back: take the machine out of the keeper's list again, let the old program go on and see that it moves the time. The log says why, with `shutdown_failed`, `shutdown_unfit` or `no_decision`.
4. Note whether automatic starts and stops are on, and switch both off at the dashboard. The scaler itself stays on, or the keeper moves no time. From here to the last step no machine is started or stopped for anybody: jobs can wait and idle machines cost money, so don't stop halfway.
5. Put the machine back into the scaler's settings, or end its exclusion in the owner's record (`handsoff release --apply`).
6. **Without `guard_lead_s`** (it is 0 unless you set it) switch back on what was on before, at once: the dashboard then watches no shutdown times and says nothing of them. **With it** first wait until the dashboard's settings say that all listed machines are renewed and no alert names the guard. If that takes longer than 40 minutes, take the machine out of the settings again or set it aside again, switch back on what was on before, and look at the keeper's log and at the dashboard's alerts for the reason.

The keeper reports a held runner outside the list as `still_held`. With the machine's old entry back in the list it is released when its hold ends, or as `held_alone` below. A runner that was never in the list has to be put right by hand, with the care of the last paragraph of section 6 above.

## What the log says

One line when something begins, one when it is over.

| Code | Meaning | What to do |
|---|---|---|
| `no_answer` | the dashboard gives no whole, recent list of holds, or its clock is over 30 seconds from ours | look at the dashboard, and at both clocks. After 20 minutes held machines get their labels back, when Azure says that they are on or off |
| `bad_answer`, `hold_label` | the dashboard answers something this version doesn't know, or uses another hold label | use the same version on both sides |
| `no_decision` | the dashboard has decided nothing for 15 minutes | look at the dashboard: Azure will turn the machines off at the time they have. Until it decides again, move the time on by hand for those that must stay on ("Before you begin") |
| `github_failed`, `not_read` | GitHub gave no complete list of runners | look at the App's rights and GitHub's status |
| `roster_differs` | the runners of a machine are not those of the list | correct the list |
| `labels_changed` | a runner has labels that are neither normal nor the hold label alone | set the normal ones by hand, but only when the dashboard has no hold open for the machine, or says "Waits until its job labels are back" about it, and Azure has said for some minutes that it is running or deallocated, as at the end of section 6. After the dashboard was restored from a backup its list of holds can be empty while a stop is still under way |
| `default_label` | a runner has a label that can't be taken off | register it again without default labels (section 3) |
| `not_listed`, `still_held` | something is held that is not in the list | `agentsmith keeper check --online` names the hold or the runner; put its machine back into the list |
| `held_alone` | a machine is held and no hold explains it | nothing at first: it is released after 20 minutes, when Azure said for at least a minute that it is running or deallocated. One that is stopped but not deallocated waits for ever: start or deallocate it. After 25 minutes the outside alarm hears nothing more, whatever changed in the list meanwhile |
| `cloud_not_read` | the same, but Azure can't be read | look at the Azure sign-in |
| `held_enough`, `hold_old` | a hold waits for its turn, or came too late | nothing. If `held_enough` comes again and again, set the same `max_held` here and in the dashboard's scaler settings |
| `shutdown_unfit` | a VM has no daily shutdown in UTC, or it is off, or something else in its schedule doesn't fit: its target, its task, its time or a second recurrence | see what Azure has now; a save that is still under way settles by itself. Otherwise set it right there, in one edit: daily, UTC, on, at a time some hours ahead. The next try comes within minutes. The keeper may go on running, because it never writes one that doesn't fit |
| `shutdown_failed`, `write_failed` | a change was not confirmed; it is tried again | look when it stays. If the log says `shutdown time not confirmed` with `Azure answered HTTP 403`, Azure refused the write or the look right after it. See in Azure which time is there. If it is still the old one, it was the write: see "What it may do" |
| `list_refused` | the list can't be used, nothing is changed | `agentsmith keeper check` says why |
| `restart_needed` | the switch, the organization, a sign-in or an address changed | install the service again |
| `alarm_failed` | the outside alarm did not take the request; over when it took one | look at its address |

## Only watching machines that something else renews

`agentsmith keeper watch` is for Azure VMs that should be on all the time while something else moves their daily shutdown time on. It reads whether each one is on and how far away its shutdown is, and changes nothing. It needs neither the dashboard nor GitHub, and none of the setup above. Like the keeper it is off until you set it up.

1. **Account.** One of its own, as in section 1, neither the dashboard's, an agent's nor the keeper's. It needs the certificate and key of an Azure app registration of its own and the file with the address of the outside alarm, both mode `0600`.
2. **Rights,** for the listed VMs and their schedules only: `Microsoft.Compute/virtualMachines/read` and `Microsoft.Compute/virtualMachines/instanceView/read` on each VM, `Microsoft.DevTestLab/schedules/read` on each VM's schedule. No write, no start, no stop.
3. **Outside alarm.** One of its own, as in section 2. The watch looks every 2 minutes, so ten minutes of grace fit.
4. **List.** `/etc/agentsmith/watch.json`, on macOS `/Library/Application Support/agentsmith/watch.json`, with the same owner rule as the keeper's:

   ```json
   {
     "min_left_s": 64800,
     "max_left_s": 83700,
     "alarm_url_file": "/var/lib/agentsmith-watch/alarm",
     "azure": {"tenant_id": "00000000-0000-4000-8000-000000000002", "client_id": "00000000-0000-4000-8000-000000000004",
       "cert_file": "/var/lib/agentsmith-watch/cert.pem", "key_file": "/var/lib/agentsmith-watch/key.pem"},
     "machines": [
       {"azure_id": "/subscriptions/00000000-0000-4000-8000-000000000001/resourceGroups/ci/providers/Microsoft.Compute/virtualMachines/build-1",
        "should_run": true}
     ]
   }
   ```

   The limits must fit what renews the time. With a renewal to 23 hours from now every 4 hours, at least 19 hours are left, so 18 hours (`64800`) means that one was missed. The upper limit must be above the 23 hours and at most 23 hours and 30 minutes (`84600`): a time that ran out looks almost 24 hours away again, so 23 hours and 15 minutes (`83700`) finds that. When something else renews one of the machines with another lead, give that machine its own `min_left_s` and `max_left_s` beside its `should_run`; they count instead of the list's.
5. **Try it** as the watch's account: `agentsmith keeper watch --once` prints each machine and ends with exit 0 when all is well. It sends nothing to the outside alarm.
6. **Install it:** `sudo agentsmith service install watch --user USER`. Wait until the outside alarm got its first request. Then try the alarm, with at least one machine that has `should_run: true`: set `min_left_s` above what `--once` says is left, but below `max_left_s`, wait until the outside alarm goes off, set it back, and wait until the outside alarm says that all is well again.

**Before planned work on a machine, and before you stop one on purpose,** set its `should_run` to `false`, and back to `true` once it runs again and its time is renewed. Meanwhile the watch says nothing about it. It doesn't look at runners: the dashboard's own alerts about the machine and its runners are apart from this. Limits and machines count from the next look. After a change of the sign-in or of `alarm_url_file`, and after `agentsmith upgrade`, install the service again.

| Code | Meaning |
|---|---|
| `not_running` | a machine that should be on is off, stopping, or has been starting for over 10 minutes |
| `time_too_short` | its shutdown is nearer than `min_left_s`: the renewal has stopped |
| `time_too_long` | its shutdown is further away than `max_left_s`: the time has just passed, or somebody set another one |
| `shutdown_unfit` | it has no daily shutdown in UTC that is on |
| `azure_not_read` | Azure gave no answer, or refused: look at the sign-in and the rights |
| `list_refused` | the list can't be used: `agentsmith keeper watch --once` says why |
| `restart_needed` | the sign-in or `alarm_url_file` changed: install the service again |
| `alarm_failed` | the outside alarm did not take the request: look at its address |
