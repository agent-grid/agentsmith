# Operating Agent Smith Cloud

Run one `agentsmith cloud serve --config /etc/agentsmith-cloud/config.json`
process on Linux. This service has its own database, login and device reporting
protocol. Keep the private dashboard and its installer off the public route.
Do not share storage between them.

## Ingress and credentials

Choose one HTTPS origin, for example `https://example.com`, without a path or
trailing slash. Terminate TLS at a trusted proxy on a private link to the
service. Preserve the original Host, Origin, cookies, request path and raw
webhook body. Restrict the backend listener to that proxy. Apply request
limits and rate limits by client address at the edge. The service sees the
proxy as the peer. Disable caching and logging of query strings, cookies,
authorization headers, request and response bodies and redirect locations.
These can include short-lived codes.

Register these URLs under the chosen origin.

| Registration | Path |
| --- | --- |
| Google sign-in callback | `/auth/google/callback` |
| GitHub sign-in OAuth callback | `/auth/github/callback` |
| Separate GitHub App authorization callback | `/connect/github/callback` |
| GitHub App setup URL | `/connect/github/setup` |
| Signed GitHub App webhook | `/connect/github/webhook` |

Use separate client credentials for GitHub login and the GitHub App. Grant
the app read-only Actions and Metadata access to selected repositories.
Enable redirect on update and leave the request for user authorization
during installation off. Keep the webhook secret independent of all OAuth
credentials and the app's PEM private key.

Use a private directory owned by the service account with mode `0700`.
Place the configuration and each credential in a separate regular file
with mode `0600`. Mount this directory read-only. Replace the sample
identifiers with the registrations for this origin.

```json
{
  "origin": "https://example.com",
  "listen": ":7878",
  "data_dir": "/var/lib/agentsmith-cloud",
  "google_client_id": "example-google-client",
  "google_client_secret_file": "/etc/agentsmith-cloud/google",
  "github_client_id": "example-login-client",
  "github_client_secret_file": "/etc/agentsmith-cloud/github-login",
  "app_client_id": "example-app-client",
  "app_client_secret_file": "/etc/agentsmith-cloud/github-app",
  "app_id": "123",
  "app_slug": "example-ci",
  "app_private_key_file": "/etc/agentsmith-cloud/app.pem",
  "webhook_secret_file": "/etc/agentsmith-cloud/webhook"
}
```

Provision a persistent local filesystem with SQLite WAL, advisory locks,
atomic renames and directory sync. Use an encrypted volume with a private
`0700` data directory. Keep all ancestors trusted. The service owns
`control.db`, its SQLite sidecars and `fleets/`. Never share a writable
data directory between replicas. Take a verified offline backup before
upgrading. Keep the old binary and configuration for recovery drills.

## Linux container

Build from a clean, reviewed checkout. Use the Dockerfile-specific ignore
file alongside the Dockerfile. Keep all credentials outside the build
context. Build for the target Linux architecture.

```sh
docker build -f Dockerfile.cloud -t agentsmith-cloud:local .
```

The image runs as UID and GID 65532. Precreate the two host directories
and files with the ownership and modes above. Attach the proxy to the
same backend network and allow outbound HTTPS to the login providers and
GitHub. Supply writable temporary storage for SQLite.

```sh
docker run --read-only --cap-drop ALL --security-opt no-new-privileges \
  --network cloud-backend --tmpfs /tmp:rw,noexec,nosuid,nodev \
  --mount type=bind,src=/etc/agentsmith-cloud,dst=/etc/agentsmith-cloud,readonly \
  --mount type=bind,src=/var/lib/agentsmith-cloud,dst=/var/lib/agentsmith-cloud \
  --stop-timeout 60 --name agentsmith-cloud agentsmith-cloud:local
```

Probe `GET /healthz` for process liveness and `GET /readyz` before
routing traffic. Both return 204 on success. Readiness checks control
database connectivity. Separately monitor login, webhook delivery,
repository freshness, disk space, backup age and successful restore
drills. Drain the proxy and send SIGTERM before maintenance. Wait for the
process to exit and suspend automatic restarts.

## Offline backup and verification

Run offline commands as the service account on Linux or macOS. Use clean
absolute paths. Protect all working directories with mode `0700` and
files with `0600`. Provision an independent offline key containing 32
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

Stop the service and all other writers. Use a fresh output filename
on storage that supports hard links. Allow room for a temporary SQLite
snapshot in the data directory and the entire decrypted archive in
private temporary storage on the verification host. Encrypt that storage
too. Never include scratch files in replication to archive storage.

```sh
agentsmith cloud backup --data-dir /var/lib/agentsmith-cloud \
  --out /backup/cloud/snapshot.ascb --key-file /run/offline/cloud-key
agentsmith cloud backup --verify /backup/cloud/snapshot.ascb \
  --key-file /run/offline/cloud-key
```

A zero exit status indicates success. Backup holds the same exclusive
directory lock as serving, uses SQLite `VACUUM INTO` to include committed
WAL changes and skips orphaned and deleted fleets. It includes no external
config or provider key files. It encrypts the control database and live
fleet snapshots with AES-256-GCM using a fresh salt and HKDF-SHA256 per
archive. Authentication binds every chunk to its file and position.
Before publishing, backup reads the archive back and checks the format,
authentication tags, database versions, SQLite integrity and foreign keys.
Verify again after copying offsite. Test a restore periodically.

## Restore into fresh storage

1. Stop writers and isolate the recovery host from public traffic.
   Use the stopped authoritative data directory as `--current-dir`, or
   provide its current, independently preserved control store there.
   The operator is responsible for establishing freshness and provenance.
   Use the version that wrote the backup. Keep the original storage intact.
2. Choose a fresh empty directory on persistent storage, separate from the
   input and current directories. Allow space for the decoded snapshots,
   a private copy of current control state and SQLite journals.

```sh
agentsmith cloud restore --in /backup/cloud/snapshot.ascb \
  --key-file /run/offline/cloud-key --current-dir /var/lib/agentsmith-cloud \
  --data-dir /var/lib/agentsmith-recovered
```

3. Check the exit status. A busy lock, invalid archive, missing authority
   or nonempty target fails the restore. After interruption discard the
   entire incomplete target and retry into fresh storage. Never move
   individual databases or remove a restore marker to force startup.
   Securely dispose of abandoned plaintext scratch storage.
4. Review recovered state in isolation. Only identities and memberships
   present both at backup time and in current state survive. A workspace
   must still be live and retain an owner. Recovery discards sessions,
   challenges, recovery codes, invitations, device tokens, runner mappings,
   GitHub grants, repository caches and old audit data. Only devices still
   authorized in the same workspace retain history, limited to seven days.
   These devices are offline and owners can remove them. Changes after the
   backup are lost.
5. Point the service at the recovered directory, start one instance and
   check both probes. Confirm owner access, deletion and retention before
   reopening ingress. Users must sign in again, regenerate recovery codes,
   re-pair devices and reconnect selected repositories. Resume protection
   of the new control store before accepting changes.

Restrict archive access. A deletion in the running service does not
rewrite an old encrypted archive. Apply the published deletion schedule
to all copies, snapshots, temporary volumes and retained keys. Record
backup and drill outcomes without personal details or credentials.
