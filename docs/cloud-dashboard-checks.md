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
