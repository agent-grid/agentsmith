# Operating AgentSmith Cloud

Run a single Linux writer behind a trusted TLS edge. Keep the private
dashboard, its storage and its installer separate. Before public access,
verify release provenance independently of the download channel and pass
the login, attestation, device, job, deletion, restore and rollback drills
in SPEC.md §14. Keep ingress closed if any prerequisite is unverified.

## Railway deployment

Follow [the image build and QA recipe](cloud-image.md) on an isolated
builder using a clean reviewed checkout and the Dockerfile-specific
ignore file. Build the two targets from the same revision without secrets,
build arguments, credential mounts or deployment variables. Use prebuilt
Linux images pinned by independently verified registry manifest digest.
Do not connect a Railway source build to this service. Sealed variables
could reach a build step. Record the two digests and keep the previous
service digest and matching configuration schema available for rollback.

Use one encrypted persistent volume mounted at `/data`. It must support
SQLite WAL, advisory locks, atomic renames and directory sync. Require
Linux `statx` mount-root reporting. An ordinary directory in the container
layer fails startup. Keep the mount free of untrusted writers and nested
mounts. The service owns `/data/private` (UID:GID 65532:65532, `0700`),
including `control.db`, SQLite sidecars and `fleets/`.

Use an empty private directory for first startup. On restart, the writer
validates the control schema, ownership and fleet inventory under the
directory lock before applying upgrades or finishing deletions. Each live
workspace needs exactly one owner with a valid stored login identity.
An owner can have multiple linked providers. A viewer identity cannot
stand in for the owner's login. A workspace can have no fleet until first
use. A registered device requires its fleet. A missing workspace row
never authorizes file removal. Only an explicit deletion marker permits
cleanup, even for a lone journal.

The writer prepares a new database in memory and publishes it by atomic
rename. After an interrupted first write, restart with the same binary.
It can finish a private `.db.init` file only if its bytes exactly match
the start of the expected empty database and there is no competing main
file or SQLite sidecar. An empty or unversioned `.db` file is ambiguous.
Never rename a file to `.init` or create a marker by hand.

Each fleet records its workspace and owner. On upgrade, an older fleet
without this binding needs a nonempty set of device IDs matching the
workspace's control records exactly. An empty fleet, GitHub data alone
or a filename cannot prove ownership. Startup checks all fleets before
writing any missing bindings. Backup validates the same evidence without
upgrading the source. Unmatched history or credentials stop recovery
unless a device journal proves the interrupted change. This includes
disabled restore records, which still protect device history.

If startup refuses storage, stop automatic restarts, fence writers and
preserve the entire volume including journals. Compare it offline with
the latest independently protected authority. Do not create a replacement
control store, delete unrecognized files or add rows to make a check pass.
Retry with a consistent copy or follow the recovery procedure below.

1. For a **root-owned** volume, provide a traversable mount such as
   `0755` with no group or other write access. Before adding any sealed
   variables, attach it to the isolated `prepare` image with no network,
   automatic restart, health probe, command or user override. Its fixed
   entry point `/cloud-bootstrap prepare` runs as `0:0`. It needs chown,
   setgid and setuid privileges. It creates and assigns only a new
   `private` child, clears supplementary groups, drops all IDs to 65532
   and checks access again. The image has no server. Require exit 0,
   stop the job and detach the volume. Never attach it to two jobs at once.
   For a **service-owned** mount, provision `65532:65532` and `0700` and
   skip this job. The service can create the child itself.
2. A non-traversable parent, symlink, wrong child owner or unsafe mode
   must stop deployment. Inspect offline. Do not recursively change
   ownership, adopt unrecognized data or initialize a replacement store
   to get past a failed check.
3. Attach the volume at `/data` to exactly one replica of the default
   `service` image. Leave its `USER 65532:65532` and `/cloud-bootstrap`
   entry point intact. No UID override, command, shell or supplementary
   groups. Disable overlapping deployments. Supply writable, private,
   ephemeral `/tmp`, ideally a fresh memory filesystem per start. Never
   share, snapshot or back up this directory.
4. Set the following runtime variables only on the service. Seal sensitive
   values. Keep them out of command lines, logs, diagnostic dumps, image
   metadata and version control. Use fresh independent credentials for
   each security domain.

| Variable | Input |
| --- | --- |
| `CLOUD_ORIGIN` | Canonical HTTPS origin such as `https://example.com` without a path or trailing slash |
| `AGENTGRID_ISSUER` | Trusted AgentGrid issuer |
| `AGENTGRID_CLIENT_ID` | AgentGrid login client ID |
| `AGENTGRID_CLIENT_SECRET` | Sealed login client secret |
| `GITHUB_APP_ID` | Positive decimal GitHub App ID |
| `GITHUB_APP_SLUG` | GitHub App slug |
| `GITHUB_APP_CLIENT_ID` | GitHub App client ID |
| `GITHUB_APP_CLIENT_SECRET` | Sealed GitHub App client secret |
| `GITHUB_APP_PRIVATE_KEY` | Sealed raw multiline PEM with actual newlines, without extra quotes or encoding |
| `GITHUB_WEBHOOK_SECRET` | Independent sealed webhook secret of at least 32 bytes |
| `PORT` | Platform listener port, decimal 1 through 65535 |
| `CLOUD_STORAGE_BUDGET_BYTES` | Optional positive decimal bytes, default `900000000` |
| `CLOUD_TX_BUDGET_BYTES` | Optional positive decimal bytes per 31 days, default `60000000000` |

The service rejects root, checks real, effective and saved IDs, requires
empty supplementary groups, clears capabilities and sets no-new-privileges
before processing settings. Any listed input selects runtime mode. Missing
required inputs or malformed budgets fail closed. The bootstrap sets
`listen` to `:PORT` using the numeric value, `data_dir` to `/data/private`
and `railway_ingress` to `true`. It writes four credential files and
`config.json` with mode `0600` in a new `0700` directory under `/tmp`.
It clears the environment and execs
`/agentsmith cloud serve --config /tmp/agentsmith-cloud/config.json`
with an empty environment. No intermediate shell or subprocess receives
the values. Reserve `/tmp/agentsmith-cloud` exclusively for this handoff.
The bootstrap cleans up failed writes and exec failures and removes
interrupted handoff files before reading new settings. Destroy temporary
storage on shutdown and rotation.

## Ingress and credentials

Forward only from a trusted TLS edge to the private listener. Deny direct
TCP exposure, alternate public routes and private peer access, including
other services in the same environment. Verify in isolation that the edge
overwrites client-supplied forwarding headers. Test duplicates, comma lists,
spoofed addresses, wrong hosts and plain HTTP. See the
[Railway networking specifications](https://docs.railway.com/networking/public-networking/specs-and-limits).
Check the actual path through every proxy before routing production traffic.

- Require `Host` and exactly one `X-Forwarded-Host` to match the configured
  origin host, a single `X-Forwarded-Proto` of `https` and one valid
  `X-Real-IP` supplied by Railway. Never trust `X-Forwarded-For`.
  Preserve Origin, cookies, path and the raw signed webhook body.
- Disable caching. Suppress provider access logs **before launch**.
  Check edge, proxy, application, tracing and error reporting settings.
  Never capture raw URLs, queries, redirect locations, cookies, headers,
  bodies, identities or client addresses. Keep only aggregate metrics.
  If the platform cannot enforce this, keep ingress closed.
- Set source and aggregate request rates, connection and in-flight limits,
  size limits and timeouts at the edge. Include login, recovery, pairing,
  reporting and webhooks. Verify throttling and overload rejection under
  synthetic traffic. The server also limits requests by validated address
  and in aggregate and bounds concurrent work.
- Probe `GET /healthz` for liveness and `GET /readyz` before routing.
  Both allow host-independent probes and return 204 on success. Test the
  real ingress separately. Probes cannot confirm edge isolation or login.

Register these paths under the configured origin.

| Registration | Path |
| --- | --- |
| AgentGrid login callback | `/auth/agentgrid/callback` |
| GitHub App authorization callback | `/connect/github/callback` |
| GitHub App setup URL | `/connect/github/setup` |
| Signed GitHub App webhook | `/connect/github/webhook` |

Use AgentGrid for login. Give the separate GitHub App read-only Actions
and Metadata access to selected repositories. Enable redirect on update
and leave the request for user authorization during installation off.
Use a confidential AgentGrid client with openid only. Verify grant creation and the plan endpoint in SPEC.md §14 before opening ingress. Check upgrade and management links with the same account. Investigate client rejection warnings without logging request details. Allow outbound HTTPS only as needed for AgentGrid and GitHub.

## Verify the shared plan before sign-up

Deploy issuer support for durable grants and the route-specific error
before enabling sign-up. Use disposable authorized accounts on the
actual release candidate. Record only aggregate outcomes.

1. Use a session created before grant support, with an enrolled device.
   A generic 404 must keep the Cloud session and existing reports.
   Plan verification is unavailable and only Free additions are allowed.
2. Complete a fresh AgentGrid sign-in with that same account. Verify
   the Cloud identity, ownership and device history are unchanged and
   the plan reflects AgentGrid. Check that the same device keeps reporting.
3. Verify existing Pro access and the approved test upgrade flow from
   Cloud. Check manual refresh and return to the original tab. Confirm
   the same entitlement in both products without a second purchase.
4. Confirm the plan remains verifiable after short-lived token expiry and
   after independent issuer-side token revocation. Cloud discards login
   tokens. Use provider-side test controls for the revocation check.
5. Remove the durable grant on the disposable account. Verify the exact
   response defined in SPEC §14 ends its previous Cloud sessions. Delay
   the response across a new sign-in and confirm the new session survives.
   Test ambiguous errors on an isolated fixture. A disabled client, missing
   route or provider outage must preserve Cloud sessions and existing work.
6. Verify account-wide counts at 3 and 25, including offline devices.
   Test simultaneous last-slot confirmations in different workspaces.
   After downgrade, verify reporting and jobs continue above the Free
   allowance, additions fail and removal still works.

Keep the entry point closed if the issuer cannot distinguish grant
loss from an unavailable endpoint or any check remains unverified.

## Capacity and upgrades

The two budgets cover the whole service. Device allowances apply separately across each owner’s workspaces.
See [Cloud capacity](cloud-capacity.md) for accounting and enforcement.
Plan for a heartbeat per active device about every 15 seconds and up to
10,080 minute samples per device over seven days. Measure database,
index and WAL growth, temporary snapshots, response traffic and peak
concurrency under representative load. Keep headroom for checkpoints,
backup and recovery. Monitor free space, transfer, throttling, readiness,
login, webhook delivery, repository freshness, backup age and restore
drills. Increase capacity vertically while retaining one writer.

Before upgrades, drain the proxy, suspend restarts, send SIGTERM and
wait for exit. Take and verify an offline backup. Test migration and
rollback on isolated copies before changing the pinned digest. Never
run old and new writers concurrently, even briefly.

## Non-root file mode

Outside Railway, omit every listed runtime variable. The default service
image runs `/agentsmith cloud serve --config /etc/agentsmith-cloud/config.json`.
Explicit Cloud CLI arguments also work in this mode. Mount the configuration
directory read-only. Use trusted ancestors, `0700` directories and separate
`0600` regular files owned by 65532:65532. Replace the example registrations.

```json
{
  "origin": "https://example.com",
  "listen": ":7878",
  "data_dir": "/var/lib/agentsmith-cloud",
  "agentgrid_issuer": "https://example.com",
  "agentgrid_client_id": "example-login-client",
  "agentgrid_client_secret_file": "/etc/agentsmith-cloud/agentgrid",
  "app_client_id": "example-app-client",
  "app_client_secret_file": "/etc/agentsmith-cloud/github-app",
  "app_id": "123",
  "app_slug": "example-ci",
  "app_private_key_file": "/etc/agentsmith-cloud/app.pem",
  "webhook_secret_file": "/etc/agentsmith-cloud/webhook",
  "storage_budget_bytes": 900000000,
  "tx_budget_bytes": 60000000000
}
```

Use an isolated proxy network with the same TLS, logging and rate controls.
Mount a dedicated persistent data directory explicitly. In this example
`CLOUD_IMAGE` is the verified, digest-pinned service image reference.

```sh
docker run --read-only --cap-drop ALL --security-opt no-new-privileges \
  --network cloud-backend --tmpfs /tmp:rw,noexec,nosuid,nodev \
  --mount type=bind,src=/etc/agentsmith-cloud,dst=/etc/agentsmith-cloud,readonly \
  --mount type=bind,src=/var/lib/agentsmith-cloud,dst=/var/lib/agentsmith-cloud \
  --stop-timeout 60 --name agentsmith-cloud "$CLOUD_IMAGE"
```

## Offline backup and verification

Run these commands as 65532:65532 on an isolated Linux recovery host
with both ingress and egress disabled. Use a verified matching binary,
fresh private temporary storage, no deployment variables, no service
credential files and no automatic startup. Use clean absolute paths.
The paths below are local to the recovery host. Never attach backup
storage or the offline key to the serving container.

Protect working directories with mode `0700` and files with `0600`.
Provision an independent offline key containing 32
random bytes encoded as 64 hexadecimal characters, optionally followed by
a newline. Keep it outside the data and archive directories and away
from the running service. Escrow it separately. To rotate, use the new
key for future backups and retain each old key until its last archive
expires.

**Plan for revocations before taking the first backup.** Independently
protect the latest control database, including committed WAL state, with
encrypted, consistent storage replication. Fence writes before promoting
a replica. Check its currency against the last acknowledged changes.
An archive alone cannot prove which users, workspaces and devices were
subsequently deleted. Recovery requires this current authority. If it is
lost or its freshness is uncertain, keep the site offline and do not
substitute an older control database.

Stop the service and all other writers. Work from a consistent,
fenced copy of the whole volume, including committed WAL state, mounted
at `/data`. For file mode substitute its data directory. Use a fresh
output filename on storage that supports hard links. Allow room for a temporary SQLite
snapshot in the data directory and the entire decrypted archive in
private temporary storage on the verification host. Allow additional
temporary space for one database and its journals when replaying WAL
on a copy. Startup can also need this space for the control database
and the largest fleet with outstanding journals at the same time.
Encrypt scratch storage too. Never replicate it to archive storage.

```sh
agentsmith cloud backup --data-dir /data/private \
  --out /backup/cloud/snapshot.ascb --storage-budget-bytes 900000000 --key-file /run/offline/cloud-key
agentsmith cloud backup --verify /backup/cloud/snapshot.ascb \
  --storage-budget-bytes 900000000 --key-file /run/offline/cloud-key
```

A zero exit status indicates success. Backup holds the same exclusive
directory lock as serving, uses SQLite `VACUUM INTO` to include committed
WAL changes and skips tombstoned fleets. Unrecognized fleets, orphan
journals and incomplete control state stop backup. It includes no external
config or provider key files. It encrypts the control database and live
fleet snapshots with AES-256-GCM using a fresh salt and HKDF-SHA256 per
archive. Authentication binds every chunk to its file and position.
Before publishing, backup reads the archive back and checks the format,
authentication tags, database versions, SQLite integrity and foreign keys.
Verify again after copying offsite. Test a restore periodically.

Treat interrupted snapshot, verification and restore directories as
plaintext. The service and offline operations refuse a data directory
containing a `.cloud-snapshot-`, `.cloud-verify-` or `.cloud-restore-`
entry and refuse those staging locations as storage. They leave existing
files in place. Keep the affected copy offline, use fresh private scratch
and repeat the operation on a new fenced copy. After verifying recovery,
securely dispose of abandoned working copies and temporary volumes.

## Restore into fresh storage

1. Stop writers and keep the recovery host offline.
   Use a private working copy of the stopped authoritative data directory
   as `--current-dir`, or provide its current, independently preserved
   control store there, including committed WAL state. For a control-only
   replica omit the fleets directory entirely. A present directory must
   match the control inventory. Empty authority cannot reconcile a
   populated backup.
   The operator is responsible for establishing freshness and provenance.
   Use the version that wrote the backup. Keep the original storage intact.
2. Mount a new encrypted destination volume at `/recovered`. Prepare an
   empty `/recovered/private` owned by 65532:65532 with mode `0700`.
   The destination must support hard links and directory sync.
   Keep the source, current authority and destination separate. Allow
   space for decoded snapshots, a private copy of current control state
   and SQLite journals.

```sh
agentsmith cloud restore --in /backup/cloud/snapshot.ascb \
  --storage-budget-bytes 900000000 --key-file /run/offline/cloud-key --current-dir /data/private \
  --data-dir /recovered/private
```

3. Check the exit status. A busy lock, invalid archive, missing authority
   or nonempty target fails the restore. After interruption discard the
   entire incomplete target and retry into fresh storage. Never move
   individual databases or remove a restore marker to force startup.
   Securely dispose of abandoned plaintext scratch storage.
4. Review recovered state in isolation. Only identities and memberships
   present both at backup time and in current state survive. For each
   workspace live in both copies, the same owner must retain at least
   one identical provider and subject. A changed owner or a complete
   change of login identities stops recovery. The same device ID in
   different workspaces also stops recovery. Recovery discards sessions,
   challenges, recovery codes, invitations, device tokens, runner mappings,
   GitHub grants, pending GitHub changes, repository caches and old audit
   data. Only devices still authorized in the same workspace retain history,
   limited to seven days.
   These devices are offline and owners can remove them. Changes after the
   backup are lost.
5. For a drill, keep the copy offline and discard it securely after the
   checks below. For actual recovery, fence and detach the old volume.
   Detach the clean destination from the recovery host and mount it as
   `/data` on one service. Start with fresh ephemeral storage and current
   sealed variables, keeping public ingress closed. Check both probes.
   Confirm owner access, deletion and retention before reopening ingress.
   Users must sign in again, regenerate recovery codes,
   re-pair devices and reconnect selected repositories. Resume protection
   of the new control store before accepting changes.

Restrict archive access. A deletion in the running service does not
rewrite an old encrypted archive. Apply the published deletion schedule
to all copies, snapshots, temporary volumes and retained keys. Record
backup and drill outcomes without personal details or credentials.

## Restore regression drill and rollback

Exercise these cases on disposable data before every release. The offline
tests in `internal/cloud` cover the corresponding failure modes.

| Case | Required result |
| --- | --- |
| Committed rows still in WAL, deleted workspace, missing fleet with registered device (`TestOpsSnapshot`) | Keep committed live rows, exclude deleted fleets and reject incomplete snapshots |
| Missing, incomplete or mismatched control (`TestControlPreflight`, `TestSweepRequiresEvidence`, `TestControlWALRestart`, `TestFleetBindingWALRestart`) | Refuse before migration or deletion and retry explicit tombstones safely |
| Absent or conflicting owner proof (`TestStorageOwnerProof`, `TestRestoreOwnerContinuity`) | Keep both copies unchanged and refuse recovery |
| Swapped histories or unproven legacy files (`TestFleetBindingPreflight`, `TestLegacyFleetEvidence`, `TestVerifyRejectsMislabelledFleet`, `TestRestoreRejectsSwappedFleets`) | Check each binding before any migration, cleanup or publication |
| Interrupted first creation (`TestInterruptedFirstOpen`, `TestInterruptedImagePrefix`, `TestInterruptedFirstOpenConflicts`) | Resume only a proven empty image and preserve conflicts on repeated restart |
| Pending changes (`TestRestorePendingWork`, `TestDeviceUnknownRowsPreserved`) | Clear pending work in the restored copy and preserve unmatched rows of uncertain origin |
| Conflicting device ownership or orphan journal (`TestRestoreDeviceContinuity`, `TestDeviceOrphanJournalPreserved`) | Refuse before deleting credentials, history or journal entries |
| Abandoned plaintext or partial publication (`TestInterruptedCloudStorage`, `TestRestorePublicationCollision`) | Refuse repeatedly without modifying the interrupted copy |
| Unclaimed files or empty authority (`TestBackupRequiresInventory`, `TestRecoveryRequiresInventory`) | Preserve the source and stage and refuse the operation |
| Wrong key, modified or reordered chunks, truncation or trailing bytes (`TestOpsArchive`) | Verification fails |
| Active writer, nonempty target, unsafe key file or interrupted restore marker (`TestOpsOffline`) | Refuse the operation or startup without overwriting existing data |
| Revoked identity, membership or device and a deleted workspace after backup (`TestOpsReconcile`) | No revoked access returns, no session or device token works and the current authority stays intact |

For a failed release, drain and stop the writer again. Preserve the latest
authoritative state and the failed volume separately. Use the previous
verified digest with its matching configuration only if the schema and
authorization model remain compatible. Otherwise restore the verified
pre-upgrade archive into another fresh volume using the **latest**
authority as above. Rehearse that combination in isolation. If the old
version cannot safely reconcile the current authority, keep traffic off
and fix forward. Never downgrade in place, substitute an old authorization
snapshot or bypass the directory lock. Record the recovery point, lost
write interval, elapsed recovery time and pass or fail results.
