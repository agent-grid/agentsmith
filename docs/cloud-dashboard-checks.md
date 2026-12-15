# Check the hosted dashboard in Chromium

Run the browser checks from the repository root with Node and an installed
Chromium browser. No running service, account or repository access is
needed. The script creates a temporary browser profile outside the checkout
and connects through a private pipe. Page requests, including provider
navigation, are intercepted using synthetic responses.

Use the first command for the full browser pass. Use the other commands
to reproduce a focused failure or to select a browser executable.

```sh
node scripts/cloud-ui.mjs
node scripts/cloud-ui.mjs --case=plan
node scripts/cloud-ui.mjs --browser=/opt/chromium/chrome --case=agentgrid
```

Require a zero exit status and a pass line for every selected case.
Run the browser pass on the reviewed revision. The ordinary repository
workflow checks embedded assets and route boundaries. It does not run
the Chromium scenarios.

Use `--case=plan-sizes` to exercise mobile and desktop layouts in both
themes, including hover and keyboard focus. The `errors` case holds the
loading state for five seconds. A misspelled case must fail. All data
and endpoint responses come from `scripts/cloud-ui-fixture.mjs`.

## Focused regressions

Use one `--case=NAME` at a time. The tab cases create a second Chromium
target in the same temporary profile. Both tabs use the same synthetic
session and intercepted API. A foreground switch exercises real visibility
events. A background change lets the first tab submit an older version.

| Cases | Expected result |
| --- | --- |
| `account-scope`, `account-tabs` | Opening deletion reads the current list, including memberships. A changed scope closes the dialog. A conflict requires a new review and fresh typed confirmation. |
| `github-tabs`, `github-foreground` | A competing save invalidates the old selection. Stale replacement and owner disconnect never replay. |
| `missing-versions` | An unverified list cannot authorize deletion or owner repository changes. Viewers can still revoke their own grant. |
| `read-switch`, `plan-switch`, `login-tabs` | Drop the previous account's data and load the signed-in account. Recheck the login page on return and follow a stale login redirect. |
| `pair-lost`, `plan-pair-reauth`, `pair-lookup-approved` | Drop a response after committing approval or withdrawal. Offer inspection and withdrawal. After verification, re-enter the code without approving again, even at the device limit. |
| `manual-stale`, `mixed-access` | Preserve filters and the original timestamp on transient failure. Clear private data on access denial even when another read fails first. |
| `disclosures`, `theme-focus`, `empty-action`, `narrow` | Keep the right details open and the selected theme focused. Check the owner setup action and touch targets at narrow widths. |

### Access changes and uncertain writes

Each case below reproduced a failure before the corresponding fix and passed
individually in headless Chromium with the updated dashboard. The fixture
holds a copy of an intercepted response when an older request must finish
last. A dropped response can follow a completed operation. Count writes
independently of the messages on screen.

| Case | Observed result after the fix |
| --- | --- |
| `disconnect-capacity` | During transfer pressure the owner sees a limited status and a single disconnect action. Confirming submits one versioned removal. |
| `restricted-siblings`, `restricted-success` | A successful, narrower GitHub result clears old jobs, repository filters and device mappings despite a failed list or detail read. A provider denial hides leftover data. |
| `viewer-return`, `overlap-return` | Returning from another tab drops obsolete viewer choices and dismisses an invalid disconnect dialog. A delayed older result cannot restore the old job list. |
| `repository-denial` | The picker disappears on denial. A fresh Cloud account gets a GitHub reconnect action. Expired Cloud verification gets the linked sign-in method. |
| `session-tabs`, `session-overlap` | Three tabs rotate the same account's session twice. Obsolete confirmations close. Submission during a held session check sends zero account deletions. An existing pairing can still be withdrawn after entering the code again. |
| `uncertain-account` | Failed reconciliation retries inventory reads. A new confirmation starts empty. The first attempt and the separately confirmed second attempt each issue one deletion. Losing the session proves no deletion outcome. |
| `uncertain-github` | A lost save and an unreadable disconnect response each cause a fresh read. One write of each kind reaches the fixture. |
| `uncertain-revoke`, `uncertain-recovery` | Recheck the device list, account sessions, workspace inventory and sign-in state after uncertain responses. Each requested write occurs once. |
| `named-history`, `unknown-scope` | The removal dialog names both affected repositories even with a search filter. Unknown roles, ambiguous repository names, invalid IDs and missing tracking state block destructive edits. |
| `pair-rejected`, `pair-deny-lost`, `withdraw-lost` | A denial in another tab produces a rejected approval. Lost decisions clear obsolete match controls. An unavailable approval offers no withdrawal retry. |
| `keyboard-return`, `warning-shape` | Escape restores visible focus to the initiating control. Manual refresh keeps keyboard focus. The GitHub warning uses an icon and an announced message. |
| `ci-guidance` | Isolation and first-workflow precautions precede the copyable command. The guard accepts a 42-character neutral alias, explains the rejection at 43 consecutive identifier characters and also rejects a long repository component. |

These checks exercise the browser contract with synthetic responses. The
server must independently preserve watched repositories omitted from the
offered choices. The browser cannot establish that storage guarantee.

### Reviewed synthetic captures

The following captures were inspected at the sizes shown. Pair each case
with its capture label using `--case=NAME --capture=LABEL`. The SHA-256
values identify the reviewed PNG bytes. Timestamps and relative ages can
change on another run, so compare the visible state instead of requiring
identical pixels.

| Case | Capture label | Viewport | Visual finding |
| --- | --- | --- | --- |
| `named-history` | `named-history` | 360 × 820 | Both names fit above Cancel and Stop tracking. The close control has a visible focus ring. |
| `warning-shape` | `warning-shape` | 360 × 820 | The sync warning, status icon and last-sync labels are visible together. |
| `repository-denial` | `provider-reauth` | 360 × 820 | Reconnect and Retry share a row beneath the message. No picker remains. |
| `uncertain-github` | `selection-reconciled` | 390 × 940 | The light view shows the uncertainty warning, both unchecked options, a disabled Save control and an unobstructed theme focus ring. |

```text
0fc6a90746a4fed419e7dd04aaa1f50f5069a725baff15c0a8d7e451c390ced7  named-history
e7c90bcea13c4b835923b047acd1ec0f377c31748af44ba420db89512951b7b3  warning-shape
2c0c939c2b9de686317f76ae629769d3b680abd78a2915c601a477d25a3cf082  provider-reauth
c5a9f11cf57bdc74c83439b1dbc4e711090ea0626844228b6d79123e90c79621  selection-reconciled
```

### Other visual checks

For visual review, the following case and capture label pairs exercise
the changed states. Run captures separately from the pass checks.

| Case | Capture label |
| --- | --- |
| `account-scope` | [account-scope-mobile](screenshots/cloud-account-scope-mobile.png) |
| `github-foreground` | [selection-changed](screenshots/cloud-selection-changed.png) |
| `pair-lost` | [approval-uncertain](screenshots/cloud-approval-uncertain.png) |
| `plan-pair-reauth` | [pair-resume](screenshots/cloud-pair-resume.png) |
| `manual-stale` | [jobs-stale-mobile](screenshots/cloud-jobs-stale-mobile.png) |
| `empty-action` | [empty-devices-mobile](screenshots/cloud-empty-devices-mobile.png) |
| `narrow` | [narrow-detail](screenshots/cloud-narrow-detail.png) |

## What to check

- Sign in through AgentGrid, verify again for a sensitive action, cancel
  and sign out. Check the separate direct login view with its own fixture.
- Switch workspaces, open account settings and return to the same team.
  Check owner actions, viewer restrictions and removal during a request.
- Switch accounts with an open confirmation. The old page cannot act as
  the new account. A committed deletion with pending cleanup clears the
  view, including when a viewer loses access during a request.
- Check withdrawal before terminal confirmation and exercise the race
  where the last slot disappears or the device already confirmed.
- Clear the repository filter when access is lost. Check that reconnecting
  never restores an unauthorized name.
- Pair only after matching the displayed details. Exercise limit races,
  plan refresh on return, downgrade and loss of the account grant.
- Exercise startup, populated and empty lists, queue filters, background
  refresh, stale results, retry and loss of access. Confirm that keyboard
  focus and an active filter do not conceal changes to data freshness.
- Verify narrow, intermediate and wide views. Inspect both themes,
  text wrapping, dialog focus, warnings and removal controls.

For visual evidence, supply a matching `--capture=LABEL` from a layout
check in the selected case. Capture lines begin with `PNG:` followed by
base64 data. Decode to private scratch files and inspect each image
before publishing. Keep only synthetic screenshots. Never capture a
personal browser profile or a live workspace. Live provider, installation
and reporting checks remain separate release requirements.
