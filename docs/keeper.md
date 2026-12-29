# The keeper: hold runners before a stop

When the dashboard stops an Azure VM that nobody needs, GitHub could give one of its runners a job in the last second, and that job would be lost. `agentsmith keeper` prevents this: it takes the labels off the machine's runners before the stop and puts them back afterwards. It also moves the VM's daily shutdown time in Azure on while the dashboard is alive.

It is a program apart from the dashboard, with its own account and its own rights, so that nobody who gets into the dashboard can change runners. It decides nothing by itself: the dashboard says which machine is to be held. The exact rules are in SPEC.md §3.12.

**It is off until you switch it on.** Every name and id on this page is a placeholder.

## What it may do

| Where | Right | Nothing else |
|---|---|---|
| GitHub | an App of its own with the organization permission **Self-hosted runners: read and write** | it only lists runners, reads one and sets its labels, and only for runners in its list |
| Azure VMs | an app registration of its own, for the listed VMs only: `Microsoft.Compute/virtualMachines/read`, `Microsoft.Compute/virtualMachines/instanceView/read` (is it on?), `Microsoft.DevTestLab/schedules/read` and `Microsoft.DevTestLab/schedules/write` | no start, no stop: not the role of [azure-power.md](azure-power.md) |
| Azure Key Vault | the same app registration: **sign** with the one key of the GitHub App | it can't read the key |
| Dashboard | a read-only API token | |

Never give these rights to an identity that can start or stop machines, and never use one that something else uses.

Azure's documentation doesn't say whether writing a shutdown schedule also needs a right on the VM. Try it on one test VM with only the rights above. If Azure refuses, stop there: don't give the keeper the right to write VMs.

## Before you begin

The keeper only helps beside a dashboard that has the MCP tool `scaler_holds` and whose scaler decides. Without a decision in the last 15 minutes it moves no shutdown time, and Azure turns the machines off at the time they have. So whatever moves these times on today stays on until step 5 is done.

## 1. The account

Create an account for it on the management host, without administrator rights and without a login. It must not be the dashboard's or the agent's account. `service install` refuses the ones it can recognize: root, your own, one with a dashboard's or an agent's files in its home, one that their system service runs as. See for yourself that the account is in no administrator group (`id keeper`), and that it can't read the dashboard's data directory if that is somewhere else.

Its home directory must exist and belong to it: on macOS the service writes its log there, so `/var/empty` doesn't do. In that directory (mode `0700`) it needs these files, owned by it, mode `0600`:

- the dashboard's read-only API token,
- the certificate and key of its Azure app registration (made as in [azure-power.md](azure-power.md), with the keeper's account),
- the address of the outside alarm.

## 2. The outside alarm

A keeper that is dead can't tell you. Use a service that expects a regular request and tells you when it stops coming, at a secret `https` address. The keeper sends one once a minute, and only while everything is in order; a request that is refused is sent again after 15 seconds. A grace time of ten minutes is a good start. The secret must be in the path or the query of the address, not after a `#`.

## 3. The list

`/etc/agentsmith/keeper.json`, on macOS `/Library/Application Support/agentsmith/keeper.json`. It says which machines and runners may be touched and which labels are normal for them. The file and every folder above it must belong to root and be writable by nobody else, or the keeper refuses it. The keeper's account must be able to read the file and its folder: it locks that folder, so that only one keeper changes labels on the host.

```json
{
  "act": false,
  "hold_label": "stop-hold",
  "max_held": 1,
  "lead_s": 7200,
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
- While the keeper runs with `act`, nobody else edits the shutdown schedules of these machines: stop it before you change, turn off or delete one. Azure would lose an edit made in the moment between its read and its write.
- List **every** runner of a machine. If one is missing, the machine is never held.
- A runner whose labels include GitHub's own (`self-hosted`, `Linux`, `X64`) can't be held, because GitHub doesn't let anyone take those off. Register it with `--no-default-labels`.
- No workflow may ask for the hold label, or for a runner group without a label: such jobs would still reach a held runner.
- Each VM needs a daily shutdown in UTC in Azure. The keeper never makes one.

## 4. Try it without changing anything

As the keeper's account:

```sh
agentsmith keeper check --online
agentsmith keeper run --watch-only
```

The first compares the list with GitHub, Azure and the dashboard, and names what doesn't fit. The second does everything but write, and says what it would write. Both also work while `act` is false. Go on only when

- the check ends with exit 0, and doesn't say that the dashboard has decided nothing (with `--json`: `"deciding": true`),
- the preview ran for half an hour and reports nothing that stays, and what it would write is what you expect.

## 5. Switch it on

There must be only one program that moves the shutdown times, and only one that sets labels. The times reach `lead_s` ahead, so there is time for the change:

1. See that the shutdown times are at least an hour away.
2. Stop whatever moved them until now. Don't remove it yet.
3. Set `"act": true` in the list, then:

   ```sh
   sudo agentsmith service install keeper --user keeper
   ```

4. Wait for the first request at the outside alarm. It comes after the first good round, within a few minutes, and proves that the keeper runs, that the dashboard decides and that every shutdown time was confirmed. An address that is only valid proves nothing.
5. If it doesn't come within ten minutes, set `act` to false, uninstall the service as below and start the old program again. The log says why.
6. Only now rely on the keeper, and switch automatic stops on at the dashboard.

After a change of the switch, an organization, a sign-in or an address, or after `agentsmith upgrade`, run the install command again: the running keeper doesn't take those up by itself. When it sees such a change in the list it writes nothing more until then. Changed machines, runners, `max_held` and `lead_s` count from the next round.

## 6. Switch it off

A machine must not be left held, and labels must not come back while a stop is under way. So:

1. Switch automatic stops off at the dashboard, so that it asks for no new hold.
2. As the keeper's account run `agentsmith keeper check --online` until it ends with **exit 0** and says `Held now: none. Holds open for: none.` Anything else, also an error, means: wait, or look at what it names.
3. Set `"act": false` in the list. The running keeper sees that and writes nothing more.
4. Wait a minute and check again as in step 2. If something is held or open now, set `act` back to true, install the service again and begin at step 2.
5. `sudo agentsmith service uninstall keeper`. This removes the service only. The list, the secrets and the logs stay.
6. See that something else moves the shutdown times on, or Azure turns the machines off at the time they have. Then pause the outside alarm.

If a runner has only the hold label after that, don't set its labels by hand yet: first see at the dashboard that no hold is open for its machine, and in Azure that the machine is running or deallocated and has been for some minutes. A job that starts on a machine that is being stopped is lost.

## Taking a machine out of the list

Only while it is not held and no hold is open for it, as `agentsmith keeper check --online` says: otherwise nobody puts its labels back. The keeper reports such a runner as `still_held`. Put the machine back into the list, with exactly its runners and labels, and it is released when its hold ends, or as `held_alone` below. A runner that was never in the list has to be put right by hand, with the care of step 6.

## What the log says

One line when something begins, one when it is over.

| Code | Meaning | What to do |
|---|---|---|
| `no_answer` | the dashboard gives no whole, recent list of holds, or its clock is over 30 seconds from ours | look at the dashboard, and at both clocks. After 20 minutes held machines get their labels back, when Azure says that they are on or off |
| `bad_answer`, `hold_label` | the dashboard answers something this version doesn't know, or uses another hold label | use the same version on both sides |
| `no_decision` | the dashboard has decided nothing for 15 minutes | look at the dashboard: Azure will turn the machines off |
| `github_failed`, `not_read` | GitHub gave no complete list of runners | look at the App's rights and GitHub's status |
| `roster_differs` | the runners of a machine are not those of the list | correct the list |
| `labels_changed` | a runner has labels that are neither normal nor the hold label alone | set the normal ones by hand, but on a machine with an open hold only after its stop is over |
| `default_label` | a runner has a label that can't be taken off | register it again without default labels |
| `not_listed`, `still_held` | something is held that is not in the list | `agentsmith keeper check --online` names the hold or the runner; put its machine back into the list |
| `held_alone` | a machine is held and no hold explains it | nothing at first: it is released after 20 minutes, when Azure said for at least a minute that it is running or deallocated. One that is stopped but not deallocated waits for ever: start or deallocate it. After 25 minutes the outside alarm hears nothing more |
| `cloud_not_read` | the same, but Azure can't be read | look at the Azure sign-in |
| `held_enough`, `hold_old` | a hold waits for its turn, or came too late | nothing |
| `shutdown_unfit` | a VM has no daily shutdown in UTC, or it is off | stop the keeper, set it in Azure, start the keeper |
| `shutdown_failed`, `write_failed` | a change was not confirmed; it is tried again | look when it stays |
| `list_refused` | the list can't be used, nothing is changed | `agentsmith keeper check` says why |
| `restart_needed` | the switch, the organization, a sign-in or an address changed | install the service again |
| `alarm_failed` | the outside alarm did not take the request; over when it took one | look at its address |
