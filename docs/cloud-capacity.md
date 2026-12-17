# Cloud capacity and recovery

Keep one writer. The initial settings assume half a CPU and 500,000,000 bytes
of RAM. The Go runtime targets 320 MiB in Railway mode. This soft target
leaves room for other allocations. Verify peak memory under concurrent
reporting, repository refresh, webhook and export load on an isolated
instance. Check process restarts and out-of-memory events.

The application admits at most 48 simultaneous handlers after ingress
checks, including one export and one webhook at a time. Two slots are
reserved for API deletions, logout and pairing withdrawal. These share a
separate allowance of eight requests per source and 32 in total per
second. Other traffic can use up to 120 per source and 480 in total per
second. Both pools retain authorization and origin checks. A distributed
burst can saturate either pool. Test removal and recovery during overload
and monitor aggregate rejections without logging addresses. Apply edge limits
too, including connection limits and timeouts. Rate-limited requests return
429. Capacity pressure returns 503 with a 30-second retry hint.
Reporters should back off and send fresh readings after recovery.
Repository refresh checks storage and dashboard transfer capacity before
each upstream request and again before committing poll writes. A request
already in flight can finish. If pressure interrupts a run update, the
previous jobs remain intact and the repository sync time stays unchanged.
Polling can resume on the next scheduled pass after pressure clears.
Revocation and deletion remain available.

## Storage

Set `CLOUD_STORAGE_BUDGET_BYTES` to 900000000 initially. The service
measures regular files under its private data directory at startup and
every 30 seconds, including SQLite journals, snapshots and any misplaced
archives. Growth pauses at 90% or on a measurement error. The reserve
helps keep authentication, revocation, webhook processing and deletion
available. Measurements cannot guarantee free disk space. Concurrent
writes, in-flight work and files outside this directory may exceed it.

The service checks workspace creation in the same transaction that records
ownership. Each owner can create five in a rolling minute and 30 in a
rolling day. Both include the initial workspace. Deletion does not undo a
creation. Check the Retry-After header on a 429 response. The windows
apply equally to Free and Pro. They do not constrain the total number of
workspaces or membership in other workspaces. Viewing an unconnected
empty fleet uses temporary read-only storage. The first enrollment or
GitHub link can allocate persistent storage. Monitor aggregate growth
and registrations as many independent accounts can still exhaust the
shared volume.

### Control operations under storage pressure

New accounts and identity links pause. Existing accounts can still sign
in, verify again, sign out, revoke access and delete data. Direct recovery
continues to replace all sessions for the recovered account. The following
limits apply while the storage alarm is active.

| Record | Reserve | Behavior when full |
| --- | ---: | --- |
| Pending sign-ins | 1,024 per service | Replace the oldest unclaimed sign-in |
| Pending fresh verifications | 256 per service | Replace the oldest unclaimed verification, with one pending per session |
| Sessions | 2 per existing account | A successful sign-in replaces that account’s oldest session |
| GitHub webhook receipts | 4,096 per service | Apply the withdrawal before replacing the oldest receipt |

These are thresholds for new writes. Larger sets already present when
pressure starts rotate one record at a time. No bulk eviction runs.
Challenges expire after ten minutes. Anonymous starts cannot consume
the verification reserve. A callback already exchanging a code keeps
its claimed record until completion or expiry. If an older pending
request was displaced, restart sign-in or verification. Verification
rotates the initiating session and retains its original expiry.

Only signed lifecycle notifications capable of withdrawing access
need replay receipts. Failed withdrawals remain eligible for redelivery.
While polling is paused, the usual 30-day receipt cleanup can also pause.
Rotation can shorten replay protection under sustained removal traffic.
A signed event repeated after its receipt rotates out can withdraw
access again. It cannot grant access. Monitor failed deliveries, retry
them and verify repository selection after recovery.

These limits bound record growth. SQLite indexes and journals still
require free space. Keep the storage reserve available even during
recovery. A full filesystem can prevent a control transaction from
committing.

### When deletion leaves the storage alarm active

SQLite can keep pages freed by row deletion on its free list for reuse
by the same database. These pages still count toward the file size and
the storage budget. Expiring jobs or samples may leave the alarm active
even after cleanup succeeds. A journal checkpoint alone may also leave
the main database just as large.

Check for measurement errors and compare file sizes with actual free
volume space. On a stopped, private copy, compare SQLite’s
`PRAGMA freelist_count` with `PRAGMA page_count` for each database.
Do not subtract free pages from measured usage or remove SQLite journals.
Provide additional volume capacity if needed and approve a budget that
keeps the reserve intact. Confirm a successful measurement below 90%
and a fresh repository sync after recovery.

Offline backup uses `VACUUM INTO` to omit free pages from the snapshot.
It leaves the source database unchanged. If recovery onto new storage
is necessary, follow the [offline restore procedure](cloud-operations.md#restore-into-fresh-storage)
with verified backups and current authority. Restore discards sessions,
device credentials, GitHub grants and repository caches. Plan for users
to sign in, pair devices and reconnect repositories again.

### Backup and recovery

Alert well before the next backup could fail. For offline backup, verify
and restore, supply `--storage-budget-bytes` explicitly. The preflight
reserves three times the combined source and input archive sizes plus
16 MiB for journals. Count current authority data during restore.
Plan separate encrypted output and scratch capacity. Inspect actual free
space, unrelated files, filesystem overhead and the provider’s reported
volume usage and metadata. Monitor backup age and test restoration.
Raise a budget only after approving the additional resources. Never
discard current authority, recovery copies or history to clear an alert.

## Transfer

Set `CLOUD_TX_BUDGET_BYTES` to 60000000000 initially. The service refills
that many estimated response bytes over 31 days, with one hour of burst
capacity. Four independent pools keep public requests and dashboard
downloads from consuming the reserves for reporting and removal.

| Pool | Share | Traffic |
| --- | ---: | --- |
| Public | 15% | Anonymous assets, pairing protocol, invalid sessions and invalid reporter credentials |
| Dashboard | 40% | Other signed-in traffic including repository reads and history exports |
| Removal controls | 20% | Signed-in dashboard assets, account, workspaces, members and device reads |
| Reporting | 25% | Heartbeats with a live device credential and workspace owner |

Within each pool, any one source and any one authenticated account may
each spend up to a quarter of the pool's rate and burst. Both checks must
pass. Railway uses the validated client address. Other deployments use
the peer address. IPv6 addresses share a source by /64. Sessions across
workspaces share an account allowance. Verified devices share their
owner's reporting allowance. There is no plan-dependent transfer policy.

Each admitted request reserves 512 bytes for headers. At completion the
service counts the response body bytes written. An in-flight response
can exceed the remaining allowance. The source and account each absorb
up to one hour of debt. The shared pool takes at most their remaining
positive allowance, with at most one minute of aggregate debt. Responses
already in progress finish. A depleted bucket pauses new requests in
its scope until it has positive credit again. The retry hint is not a
promise that capacity will have returned. Repository polling checks the
dashboard pool. Restarting resets the in-memory counters and bursts.

Each pool tracks at most 16,384 combined source and account keys. At
capacity it refuses new keys while continuing to serve known keys with
credit. On traffic, at most once a minute, it reclaims fully replenished
keys with no responses outstanding. Never log these keys.

Authentication, provider discovery, direct-mode recovery, sign-out,
pairing denial, deletion, revocation and webhook delivery bypass transfer
accounting. The handlers still enforce their normal authentication and
signature checks. Even when the removal-control reads are throttled,
the revocation and deletion endpoints remain reachable. Under public
asset pressure a signed-out owner can start shared sign-in at
`/auth/agentgrid/start?intent=login`.

### Reporting load

At one heartbeat every 15 seconds, each continuously connected device
sends about 240 reports per hour. A successful empty JSON reply costs
about 515 estimated bytes, or 123,600 bytes per device per hour. Allow
for failures and retries. Each accepted heartbeat also opens and closes
the workspace SQLite database, checks the schema and writes a transaction
with full synchronization. The minute sample is updated even within the
same minute. At steady state this means about 5,760 fleet database opens
per device per day, plus control lookups for metering and authorization.
Measure disk latency, lock contention and CPU with concurrent heartbeats
and dashboard reads before estimating supported fleet size.

### Limits of the estimate

Shared proxies and networks can throttle unrelated users behind the same
source. Many sources or accounts can exhaust a pool or its key table.
Ingress rate limits, concurrent handler slots, CPU, database locks and
network capacity remain shared. A slow request or a flood can still
delay control actions or valid webhook delivery. Large in-flight
responses, repeated restarts, exempt traffic, early rejections, probes,
upstream API calls and protocol overhead can make actual transfer exceed
the estimate. Keep edge rate, connection, response and timeout controls
in place. Monitor actual provider transfer, forecast through month end
and alert at 50%, 75% and 90% of the approved budget or earlier on unusual
growth. Reduce optional refreshes before exhaustion. Record aggregate
counters only. Rehearse pressure and recovery with synthetic traffic,
including independent accounts, device revocation and account deletion.
