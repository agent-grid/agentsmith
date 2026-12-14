# Cloud capacity and recovery

Keep one writer. The initial settings assume half a CPU and 500,000,000 bytes
of RAM. The Go runtime targets 320 MiB in Railway mode. This soft target
leaves room for other allocations. Verify peak memory under concurrent
reporting, repository refresh, webhook and export load on an isolated
instance. Check process restarts and out-of-memory events.

The application admits at most 48 simultaneous handlers after ingress
checks, including one export and one webhook at a time. Apply edge limits
too, including connection limits and timeouts. Rate-limited requests return
429. Capacity pressure returns 503 with a 30-second retry hint.
Reporters should back off and send fresh readings after recovery.
Repository refresh pauses during pressure. Existing devices and jobs
retain their normal lifecycle. No records are evicted to meet a budget.

## Storage

Set `CLOUD_STORAGE_BUDGET_BYTES` to 900000000 initially. The service
measures regular files under its private data directory at startup and
every 30 seconds, including SQLite journals, snapshots and any misplaced
archives. Growth pauses at 90% or on a measurement error. The reserve
helps keep authentication, revocation, webhook processing and deletion
available. Measurements cannot guarantee free disk space. Concurrent
writes, in-flight work and files outside this directory may exceed it.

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
a shared allowance at that rate over 31 days and permits one hour of burst
traffic. Each metered response costs its payload plus 512 estimated bytes.
In-flight work can take the allowance below zero. A restart resets the
burst. Sign-out, revocation, deletion, authentication and access to signed-in
removal controls remain available. Under sustained pressure a signed-out
owner can start at `/auth/agentgrid/start?intent=login`.

This estimate excludes protocol overhead beyond the allowance, upstream
API traffic, probes and early rejections. Monitor actual provider transfer,
forecast through month end, and alert at 50%, 75% and 90% of the approved
budget or earlier on unusual growth. Apply upstream traffic controls and
reduce optional refreshes before exhaustion. Record aggregate counters
only. Rehearse pressure and recovery with synthetic traffic. Check that
a signed-in owner can still revoke a device and delete an account.
