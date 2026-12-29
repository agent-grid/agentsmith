package store

// The schema is shared by every server package. Migrations are append-only:
// each feature adds exactly one migration at the end of the list and never
// edits an earlier one or another feature's columns. #77 (version drift) is
// v2; drain (#78) takes v3. A number is a place in the list, so if two
// features land the other way round, the second renumbers before it merges.
//
// Conventions: every timestamp is INTEGER unix seconds (UTC); NULL means
// "unknown / not yet", never 0. Booleans are INTEGER 0/1. JSON columns end in
// _json and hold a JSON array or object.
var migrations = []string{
	// v1
	`
CREATE TABLE machines (
  id            TEXT PRIMARY KEY,
  display_name  TEXT NOT NULL,
  token_hash    TEXT UNIQUE,              -- sha256 hex of the asa_ credential; NULL once revoked
  hostname      TEXT NOT NULL DEFAULT '',
  os            TEXT NOT NULL DEFAULT '',
  arch          TEXT NOT NULL DEFAULT '',
  cpu_model     TEXT NOT NULL DEFAULT '',
  cores         INTEGER NOT NULL DEFAULT 0,
  mem_total     INTEGER NOT NULL DEFAULT 0,
  kernel        TEXT NOT NULL DEFAULT '',
  uptime_s      INTEGER NOT NULL DEFAULT 0,
  agent_version TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL,
  last_seen_at  INTEGER,                  -- server receipt time of the last heartbeat
  runners_sent_at INTEGER,                -- sent_at of the heartbeat whose runner snapshot is stored
  revoked_at    INTEGER
);

CREATE TABLE runners (
  machine_id       TEXT NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
  root_hash        TEXT NOT NULL,
  name             TEXT NOT NULL DEFAULT '',
  scope            TEXT NOT NULL DEFAULT '',
  github_runner_id INTEGER,
  listener         INTEGER NOT NULL DEFAULT 0,
  busy             INTEGER NOT NULL DEFAULT 0,
  managed          INTEGER NOT NULL DEFAULT 0,
  failing          INTEGER NOT NULL DEFAULT 0,
  version          TEXT NOT NULL DEFAULT '',
  labels_json      TEXT NOT NULL DEFAULT '[]',
  first_seen_at    INTEGER NOT NULL,
  last_seen_at     INTEGER NOT NULL,
  PRIMARY KEY (machine_id, root_hash)
);
CREATE INDEX runners_by_github_id ON runners(github_runner_id);
CREATE INDEX runners_by_name ON runners(name);

CREATE TABLE samples (
  machine_id     TEXT NOT NULL,
  t              INTEGER NOT NULL,
  cpu_pct        REAL NOT NULL,
  load1          REAL NOT NULL,
  load5          REAL NOT NULL,
  load15         REAL NOT NULL,
  mem_used       INTEGER NOT NULL,
  swap_used      INTEGER NOT NULL,
  disk_total     INTEGER NOT NULL,
  disk_used      INTEGER NOT NULL,
  runners_online INTEGER,                 -- NULL when discovery failed at that tick
  runners_busy   INTEGER,
  PRIMARY KEY (machine_id, t)
) WITHOUT ROWID;

-- Poll state per watched repo. The watch list itself is the "watched_repos" setting.
CREATE TABLE repos (
  full_name       TEXT PRIMARY KEY,
  default_branch  TEXT NOT NULL DEFAULT '',
  first_polled_at INTEGER,
  last_polled_at  INTEGER,
  last_error      TEXT NOT NULL DEFAULT ''
);

CREATE TABLE runs (
  id                 INTEGER PRIMARY KEY,  -- GitHub run id
  repo               TEXT NOT NULL,
  workflow_id        INTEGER,
  workflow_name      TEXT NOT NULL DEFAULT '',
  event              TEXT NOT NULL DEFAULT '',
  head_branch        TEXT NOT NULL DEFAULT '',
  head_sha           TEXT NOT NULL DEFAULT '',
  status             TEXT NOT NULL DEFAULT '',
  conclusion         TEXT NOT NULL DEFAULT '',
  run_attempt        INTEGER NOT NULL DEFAULT 1,
  actor              TEXT NOT NULL DEFAULT '',
  html_url           TEXT NOT NULL DEFAULT '',
  created_at         INTEGER NOT NULL,
  run_started_at     INTEGER,
  updated_at         INTEGER NOT NULL,
  -- Set only after every page of the run's jobs was stored. The run needs a
  -- jobs sync while either differs from updated_at / run_attempt.
  jobs_synced_updated_at INTEGER,
  jobs_synced_attempt    INTEGER
);
CREATE INDEX runs_by_repo_created ON runs(repo, created_at);
CREATE INDEX runs_by_status ON runs(status);

CREATE TABLE jobs (
  id                INTEGER PRIMARY KEY,   -- GitHub job id
  run_id            INTEGER NOT NULL,
  run_attempt       INTEGER NOT NULL DEFAULT 1,
  repo              TEXT NOT NULL,
  workflow_name     TEXT NOT NULL DEFAULT '',
  name              TEXT NOT NULL,
  head_branch       TEXT NOT NULL DEFAULT '',
  head_sha          TEXT NOT NULL DEFAULT '',
  event             TEXT NOT NULL DEFAULT '',
  status            TEXT NOT NULL,
  conclusion        TEXT NOT NULL DEFAULT '',
  created_at        INTEGER NOT NULL,
  started_at        INTEGER,
  completed_at      INTEGER,
  runner_id         INTEGER,
  runner_name       TEXT NOT NULL DEFAULT '',
  runner_group_name TEXT NOT NULL DEFAULT '',
  labels_json       TEXT NOT NULL DEFAULT '[]',
  html_url          TEXT NOT NULL DEFAULT '',
  ran_on            TEXT NOT NULL DEFAULT '',  -- fleet | hosted | other | '' (not picked up yet)
  machine_id        TEXT                       -- NULL unless attributed to a machine
);
CREATE INDEX jobs_by_identity ON jobs(repo, workflow_name, name);
CREATE INDEX jobs_by_machine ON jobs(machine_id, started_at);
CREATE INDEX jobs_by_created ON jobs(created_at);
CREATE INDEX jobs_by_status ON jobs(status);
CREATE INDEX jobs_by_run ON jobs(run_id);

-- Runners as GitHub lists them for a watched repo (needs Administration: read).
CREATE TABLE gh_runners (
  repo        TEXT NOT NULL,
  id          INTEGER NOT NULL,
  name        TEXT NOT NULL,
  os          TEXT NOT NULL DEFAULT '',
  status      TEXT NOT NULL DEFAULT '',
  busy        INTEGER NOT NULL DEFAULT 0,
  labels_json TEXT NOT NULL DEFAULT '[]',
  seen_at     INTEGER NOT NULL,
  PRIMARY KEY (repo, id)
);

CREATE TABLE join_tokens (
  hash             TEXT PRIMARY KEY,       -- sha256 hex of the asj_ token
  created_at       INTEGER NOT NULL,
  expires_at       INTEGER NOT NULL,
  uses_left        INTEGER NOT NULL,
  runner_spec_json TEXT NOT NULL DEFAULT ''  -- api.RunnerSpec or ''
);

CREATE TABLE sessions (
  hash       TEXT PRIMARY KEY,             -- sha256 hex of the session id
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);

CREATE TABLE secrets (
  key        TEXT PRIMARY KEY,
  value      TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE settings (
  key        TEXT PRIMARY KEY,
  value_json TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);

-- Small pieces of server state that are not settings (e.g. GitHub poll status).
CREATE TABLE state (
  key        TEXT PRIMARY KEY,
  value_json TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);
`,

	// v2: version handshake (#77, SPEC.md §9.1). Existing rows read as
	// protocol 1 (legacy) with no refusal.
	`
ALTER TABLE machines ADD COLUMN protocol_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE machines ADD COLUMN rejected_reason  TEXT NOT NULL DEFAULT '';  -- agent_too_old | agent_too_new | ''
ALTER TABLE machines ADD COLUMN rejected_since   INTEGER;                   -- first refusal of the current run; NULL when not refused
ALTER TABLE machines ADD COLUMN rejected_last_at INTEGER;                   -- latest refusal; NULL when not refused
`,

	// v3: drain (#78, SPEC.md §3.4). Existing machines serve at rev 0, with
	// no report and no ready streak. Rows of audit_log have no cascade, so
	// they outlive the machine.
	`
ALTER TABLE machines ADD COLUMN drain_desired          TEXT NOT NULL DEFAULT 'serve'; -- serve | drain: the intent
ALTER TABLE machines ADD COLUMN drain_until            TEXT NOT NULL DEFAULT '';      -- reboot | undrain | '' while serving
ALTER TABLE machines ADD COLUMN drain_rev              INTEGER NOT NULL DEFAULT 0;    -- Unix ms of the last change of drain_desired; increases per machine
ALTER TABLE machines ADD COLUMN drain_requested_at     INTEGER;
ALTER TABLE machines ADD COLUMN drain_requested_by     TEXT NOT NULL DEFAULT '';      -- dashboard | cli
ALTER TABLE machines ADD COLUMN drain_until_changed_at INTEGER;
ALTER TABLE machines ADD COLUMN drain_boot             TEXT NOT NULL DEFAULT '';      -- boot baseline of this rev
ALTER TABLE machines ADD COLUMN drain_acked            INTEGER NOT NULL DEFAULT 0;    -- a heartbeat acknowledged this rev
ALTER TABLE machines ADD COLUMN drain_silence_at       INTEGER;                       -- when the last 30 s silence ended
ALTER TABLE machines ADD COLUMN drain_capable          INTEGER NOT NULL DEFAULT 0;    -- the last heartbeat carried a drain report
ALTER TABLE machines ADD COLUMN drain_reported_rev     INTEGER;                       -- the agent's last stored report; NULL until one
ALTER TABLE machines ADD COLUMN drain_reported_state   TEXT;
ALTER TABLE machines ADD COLUMN drain_reported_at      INTEGER;
ALTER TABLE machines ADD COLUMN drain_reported_flags   INTEGER NOT NULL DEFAULT 0;    -- 1 override, 2 limited_view, 4 rebooted, 8 launcher
ALTER TABLE machines ADD COLUMN drain_reported_boot    TEXT NOT NULL DEFAULT '';      -- the boot of the last report for any rev
ALTER TABLE machines ADD COLUMN drained_at             INTEGER;
ALTER TABLE machines ADD COLUMN drain_ready_rev        INTEGER;                       -- the ready streak (SPEC.md §3.4)
ALTER TABLE machines ADD COLUMN drain_ready_scans      INTEGER NOT NULL DEFAULT 0;
ALTER TABLE machines ADD COLUMN drain_ready_sent_at    INTEGER;                       -- the agent's sent_at of the last scan counted
ALTER TABLE machines ADD COLUMN drain_ready_at         INTEGER;                       -- when the server received it

ALTER TABLE runners ADD COLUMN drain        TEXT NOT NULL DEFAULT '';
ALTER TABLE runners ADD COLUMN signalled_at INTEGER;
ALTER TABLE runners ADD COLUMN interrupted  INTEGER NOT NULL DEFAULT 0;

-- One row per drain, from request to end. At most one open row per machine.
CREATE TABLE drains (
  id           INTEGER PRIMARY KEY,
  machine_id   TEXT NOT NULL,
  rev          INTEGER NOT NULL,
  requested_at INTEGER NOT NULL,
  until        TEXT NOT NULL,
  drained_at   INTEGER,
  ended_at     INTEGER,                   -- NULL while the drain lasts
  end_reason   TEXT NOT NULL DEFAULT ''   -- undrain | reboot | local_undrain | revoke
);
CREATE UNIQUE INDEX drains_open ON drains(machine_id) WHERE ended_at IS NULL;
CREATE INDEX drains_by_machine ON drains(machine_id, requested_at);

-- A stop outlives its runner row.
CREATE TABLE drain_stops (
  drain_id         INTEGER NOT NULL REFERENCES drains(id),
  root_hash        TEXT NOT NULL,
  name             TEXT NOT NULL DEFAULT '',
  github_runner_id INTEGER,
  signalled_at     INTEGER NOT NULL,
  uncertain        INTEGER NOT NULL DEFAULT 0,
  interrupted      INTEGER NOT NULL DEFAULT 0,
  time_uncertain   INTEGER NOT NULL DEFAULT 0,  -- the agent's clock was corrected around the stop
  PRIMARY KEY (drain_id, root_hash)
);

-- Every real drain transition. Fixed fields; detail_json holds a fixed set
-- of keys, never free text, a token or a request body.
CREATE TABLE audit_log (
  id          INTEGER PRIMARY KEY,
  at          INTEGER NOT NULL,
  actor       TEXT NOT NULL,              -- dashboard | cli | agent
  action      TEXT NOT NULL,              -- drain | until_changed | undrain | reboot_return | local_undrain | revoke
  machine_id  TEXT NOT NULL,
  detail_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_by_machine ON audit_log(machine_id, at);
`,
	// v4: short join codes (asc_) for `curl … /join/<code> | sh`. A code is a
	// join token row of kind short: single use, at most 60 minutes. Its rowid
	// is the id the dashboard shows; the code itself is never stored.
	`
ALTER TABLE join_tokens ADD COLUMN kind    TEXT NOT NULL DEFAULT 'long';  -- long (asj_) | short (asc_)
ALTER TABLE join_tokens ADD COLUMN revoked INTEGER NOT NULL DEFAULT 0;
ALTER TABLE join_tokens ADD COLUMN used_by TEXT NOT NULL DEFAULT '';      -- machine id that spent it
ALTER TABLE join_tokens ADD COLUMN used_ip TEXT NOT NULL DEFAULT '';      -- client IP of that enroll
ALTER TABLE join_tokens ADD COLUMN used_at INTEGER;
`,
	// v5: the agent reports whether it runs as root (observe-only, §4), so
	// Add machine can say so when the machine joins.
	`
ALTER TABLE machines ADD COLUMN runs_as_root INTEGER NOT NULL DEFAULT 0;
`,
	// v6: read-only API tokens (ask_) for the MCP endpoint (SPEC.md §5.5).
	// Only the SHA-256 hex of a token is stored. Every token expires: the
	// longest expiry is one year. A password reset revokes them all.
	`
CREATE TABLE api_tokens (
  id           TEXT PRIMARY KEY,           -- "tk_" + 16 hex; what the dashboard shows
  name         TEXT NOT NULL,
  scope        TEXT NOT NULL,              -- read (operate is reserved)
  token_hash   TEXT NOT NULL UNIQUE,
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL,
  revoked_at   INTEGER,
  last_used_at INTEGER,
  last_used_ip TEXT NOT NULL DEFAULT ''
);
CREATE INDEX api_tokens_created ON api_tokens(created_at);
`,
	// v7: a run from a fork's pull request (SPEC.md §5.5). NULL for runs
	// polled before v7: unknown until the run is polled again.
	`
ALTER TABLE runs ADD COLUMN fork_pr INTEGER;
`,
	// v8: when the poller last read a job's state from GitHub (SPEC.md
	// §3.1). NULL for jobs read before v8: an open one is unconfirmed until
	// the poller reads it again.
	`
ALTER TABLE jobs ADD COLUMN synced_at INTEGER;
`,
	// v9: run a repo on the fleet (SPEC.md §3.5). provision_allow_json is
	// the allowlist the agent last advertised (NULL: it sent no provision
	// capability). Orders never hold a token: registration and removal
	// tokens live in server memory only.
	`
ALTER TABLE machines ADD COLUMN provision_allow_json TEXT;

CREATE TABLE provision_requests (
  id           TEXT PRIMARY KEY,           -- 32 hex
  repo         TEXT NOT NULL,              -- owner/repo, lower case
  created_at   INTEGER NOT NULL,
  created_by   TEXT NOT NULL,              -- dashboard
  labels_json  TEXT NOT NULL DEFAULT '[]',
  dismissed_at INTEGER
);
CREATE INDEX provision_requests_by_repo ON provision_requests(repo, created_at);

CREATE TABLE provision_orders (
  id                TEXT PRIMARY KEY,      -- 32 hex, the id sent to the agent
  request_id        TEXT NOT NULL,
  repo              TEXT NOT NULL,
  machine_id        TEXT NOT NULL,
  kind              TEXT NOT NULL,         -- add | remove
  count             INTEGER NOT NULL DEFAULT 0,
  labels_json       TEXT NOT NULL DEFAULT '[]',
  runner_name       TEXT NOT NULL DEFAULT '',
  state             TEXT NOT NULL,         -- waiting | accepted | creating | registered | waiting_idle | removed | failed | refused | expired | cancelled
  runner_names_json TEXT NOT NULL DEFAULT '[]',
  runner_ids_json   TEXT NOT NULL DEFAULT '[]',
  error             TEXT NOT NULL DEFAULT '',
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL,
  expires_at        INTEGER NOT NULL,
  delivered_at      INTEGER,               -- first response that carried it
  reported_at       INTEGER                -- first report from the agent
);
CREATE INDEX provision_orders_by_machine ON provision_orders(machine_id, state);
CREATE INDEX provision_orders_by_request ON provision_orders(request_id);
`,
	// v10: queue samples (SPEC.md §6 "Waiting jobs"): after each GitHub sync
	// cycle that read the live runs, how many jobs waited for a runner and
	// the longest wait so far, fleet-wide (repo '') and per repo with jobs
	// waiting (so a project filter can sum its repos), and, on the fleet
	// row only, how many idle runners could take none of them. Kept like
	// machine samples (SampleRetention). Nothing before the first sample is
	// filled in: the chart shows "No queue data" there.
	`
CREATE TABLE queue_samples (
  t              INTEGER NOT NULL,        -- unix seconds
  repo           TEXT NOT NULL DEFAULT '', -- '' fleet-wide, else owner/repo (lower case)
  waiting        INTEGER NOT NULL,        -- confirmed jobs no runner has started
  oldest_wait_s  INTEGER,                 -- NULL when none waited
  idle_cant_take INTEGER NOT NULL DEFAULT 0, -- fleet row: idle runners that match none of them
  PRIMARY KEY (t, repo)
) WITHOUT ROWID;
`,
	// v11: capability runner names (SPEC.md §3.2, §3.5). An add order holds
	// the n the server assigned to each runner it asks for; the agent names
	// them <os>-<arch>-<n> from its own platform. '[]' on older orders.
	`
ALTER TABLE provision_orders ADD COLUMN runner_indexes_json TEXT NOT NULL DEFAULT '[]';
`,
	// v12: role labels (SPEC.md §3.5). The role labels the machine's
	// root-owned allowlist accepts from orders, per allow entry, as its last
	// heartbeat reported them. NULL: an agent from before role labels.
	`
ALTER TABLE machines ADD COLUMN provision_roles_json TEXT;
`,
	// v13: Windows service evidence is stored separately from canonical runner identity.
	`
ALTER TABLE runners ADD COLUMN identity_source TEXT NOT NULL DEFAULT '';
ALTER TABLE runners ADD COLUMN service_scope_hint TEXT NOT NULL DEFAULT '';
CREATE INDEX jobs_by_repo_runner ON jobs(repo, runner_id, runner_name, machine_id) WHERE runner_id IS NOT NULL;
CREATE INDEX gh_runners_by_repo_name ON gh_runners(repo, name);
`,
	// v14: runner inventory distinguishes a current snapshot from retained
	// labels after a failed discovery heartbeat. Preserve receipt and scan precision.
	`
ALTER TABLE machines ADD COLUMN heartbeat_received_ns INTEGER;
ALTER TABLE machines ADD COLUMN runners_sent_subsec_ns INTEGER NOT NULL DEFAULT 0;
ALTER TABLE machines ADD COLUMN runner_snapshot_current INTEGER NOT NULL DEFAULT 0;
`,
	// v15: one complete organization runner group snapshot per watched owner.
	`
CREATE TABLE github_runner_groups (
  owner            TEXT PRIMARY KEY,
  attempt_at_ns    INTEGER NOT NULL,
  credential       TEXT NOT NULL,
  watched_json     TEXT NOT NULL,
  last_ok          INTEGER NOT NULL,
  groups_json      TEXT
) WITHOUT ROWID;
`,
	// v16 (SPEC.md §3.1): runs.jobs_read_at is when the poller last read a
	// run's jobs from GitHub, so an open run GitHub shows unchanged can
	// confirm its jobs without reading them again every cycle. GitHub sends
	// started_at = created_at on a job no runner has started: never a start,
	// so it is cleared on jobs still waiting.
	`
ALTER TABLE runs ADD COLUMN jobs_read_at INTEGER;
UPDATE jobs SET started_at = NULL WHERE status IN ('queued', 'waiting', 'pending', 'requested');
`,
	// v17: load averages are nullable (SPEC.md §3.3): Windows has none, and
	// its agent sends null, stored as NULL, never 0. SQLite can't drop NOT
	// NULL in place, so the table is rebuilt with the same rows.
	`
CREATE TABLE samples_v17 (
  machine_id     TEXT NOT NULL,
  t              INTEGER NOT NULL,
  cpu_pct        REAL NOT NULL,
  load1          REAL,                    -- NULL when the OS has no load average (Windows)
  load5          REAL,
  load15         REAL,
  mem_used       INTEGER NOT NULL,
  swap_used      INTEGER NOT NULL,
  disk_total     INTEGER NOT NULL,
  disk_used      INTEGER NOT NULL,
  runners_online INTEGER,                 -- NULL when discovery failed at that tick
  runners_busy   INTEGER,
  PRIMARY KEY (machine_id, t)
) WITHOUT ROWID;
INSERT INTO samples_v17 (machine_id, t, cpu_pct, load1, load5, load15, mem_used, swap_used, disk_total, disk_used, runners_online, runners_busy)
  SELECT machine_id, t, cpu_pct, load1, load5, load15, mem_used, swap_used, disk_total, disk_used, runners_online, runners_busy FROM samples;
DROP TABLE samples;
ALTER TABLE samples_v17 RENAME TO samples;
`,
	// v18: an observed Windows runner's exposure codes (SPEC.md §3.6), from
	// the last complete snapshot: comma-joined RunnerState.exposed, '' when clear.
	`
ALTER TABLE runners ADD COLUMN exposed TEXT NOT NULL DEFAULT '';
`,
	// v19: latest heartbeat admission conditions.
	`
ALTER TABLE machines ADD COLUMN admission_closed TEXT NOT NULL DEFAULT '';
ALTER TABLE machines ADD COLUMN degraded_json TEXT NOT NULL DEFAULT '[]';
`,
	// v20: MCP operate grants. Existing read tokens have no grants.
	`
ALTER TABLE api_tokens ADD COLUMN tools TEXT NOT NULL DEFAULT '[]';
`,
	// v21: retain the dashboard's existing rowids, but never reuse an id
	// after cleanup. A delayed revoke must not target a later invitation.
	`
CREATE TABLE join_tokens_v21 (
  id               INTEGER PRIMARY KEY AUTOINCREMENT,
  hash             TEXT NOT NULL UNIQUE,
  created_at       INTEGER NOT NULL,
  expires_at       INTEGER NOT NULL,
  uses_left        INTEGER NOT NULL,
  runner_spec_json TEXT NOT NULL DEFAULT '',
  kind             TEXT NOT NULL DEFAULT 'long',
  revoked          INTEGER NOT NULL DEFAULT 0,
  used_by          TEXT NOT NULL DEFAULT '',
  used_ip          TEXT NOT NULL DEFAULT '',
  used_at          INTEGER,
  mcp_token_id     TEXT NOT NULL DEFAULT ''
);
INSERT INTO join_tokens_v21 (id, hash, created_at, expires_at, uses_left, runner_spec_json, kind, revoked, used_by, used_ip, used_at)
  SELECT rowid, hash, created_at, expires_at, uses_left, runner_spec_json, kind, revoked, used_by, used_ip, used_at FROM join_tokens;
DROP TABLE join_tokens;
ALTER TABLE join_tokens_v21 RENAME TO join_tokens;
`,
	// v22: burst runners (SPEC.md §3.7), on the fleet row: how many cloud VMs
	// the jobs waiting then called for, and how many jobs a limit left without
	// one. NULL while burst was off.
	`
ALTER TABLE queue_samples ADD COLUMN burst_wanted INTEGER;
ALTER TABLE queue_samples ADD COLUMN burst_unserved INTEGER;
`,
	// v23: burst VMs (SPEC.md §3.8 "Life of a VM"), one row per VM, written
	// before the first outside call. Times are unix seconds, 0 for not yet.
	// Every write names the rev it read.
	`
CREATE TABLE burst_vms (
  id           TEXT PRIMARY KEY,
  name         TEXT NOT NULL UNIQUE,
  org          TEXT NOT NULL,
  repo         TEXT NOT NULL,
  labels_json  TEXT NOT NULL,
  runner_group TEXT NOT NULL,
  state        TEXT NOT NULL,
  state_at     INTEGER NOT NULL,
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL,
  creating_at  INTEGER NOT NULL DEFAULT 0,
  sent_at      INTEGER NOT NULL DEFAULT 0,
  answered_at  INTEGER NOT NULL DEFAULT 0,
  free_since   INTEGER NOT NULL DEFAULT 0,
  deleted_at   INTEGER NOT NULL DEFAULT 0,
  runner_id    INTEGER NOT NULL DEFAULT 0,
  ran_job      INTEGER NOT NULL DEFAULT 0,
  end_reason   TEXT NOT NULL DEFAULT '',
  usd_per_hour REAL NOT NULL DEFAULT 0,
  rev          INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX burst_vms_live ON burst_vms (created_at) WHERE state <> 'deleted';
`,
	// v24: configured swap and every data disk (#510, SPEC.md §3.3). NULL
	// where the agent sent none: older agents, and samples from before.
	`
ALTER TABLE machines ADD COLUMN swap_total INTEGER;
ALTER TABLE samples ADD COLUMN disks_json TEXT;
`,
	// v25: what jobs used (SPEC.md §3.3 "Usage per job"): one busy interval of
	// a runner, times in Unix ms on the server's clock. job_id is NULL until a
	// job matches; NULL swap and disk were not counted by the kernel.
	`
CREATE TABLE job_usage (
  id                INTEGER PRIMARY KEY,
  machine_id        TEXT NOT NULL,
  root_hash         TEXT NOT NULL,
  agent_started_ms  INTEGER NOT NULL,        -- the start on the agent's clock: the dedupe key
  runner_name       TEXT NOT NULL DEFAULT '',
  github_runner_id  INTEGER,
  started_ms        INTEGER NOT NULL,
  ended_ms          INTEGER NOT NULL,
  cpu_s             REAL NOT NULL,
  peak_cores        REAL NOT NULL,
  mem_peak          INTEGER NOT NULL,
  mem_avg           INTEGER NOT NULL,
  mem_peak_sampled  INTEGER NOT NULL DEFAULT 0,
  swap_peak         INTEGER,
  swap_peak_sampled INTEGER NOT NULL DEFAULT 0,
  disk_read         INTEGER,
  disk_written      INTEGER,
  partial           INTEGER NOT NULL DEFAULT 0,
  job_id            INTEGER,                 -- jobs.id
  UNIQUE (machine_id, root_hash, agent_started_ms)
);
CREATE UNIQUE INDEX job_usage_by_job ON job_usage(job_id) WHERE job_id IS NOT NULL;
CREATE INDEX job_usage_unmatched ON job_usage(machine_id, started_ms) WHERE job_id IS NULL;
CREATE INDEX job_usage_by_start ON job_usage(started_ms);
`,
	// v26: what each ended burst VM says about its pool ('' until judged), and
	// the pause of burst: always one row, paused_at 0 while it is not paused.
	`
ALTER TABLE burst_vms ADD COLUMN outcome TEXT NOT NULL DEFAULT '';
ALTER TABLE burst_vms ADD COLUMN judged_at INTEGER NOT NULL DEFAULT 0;
CREATE TABLE burst_pause (
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  paused_at  INTEGER NOT NULL DEFAULT 0,
  reason     TEXT NOT NULL DEFAULT '',
  pool_json  TEXT NOT NULL DEFAULT '',
  resumed_at INTEGER NOT NULL DEFAULT 0
);
INSERT INTO burst_pause (id) VALUES (1);
`,
	// v27: when the agent last reported a runner idle, kept while it is busy
	// again (SPEC.md §3.1 "Probably finished"). Server receipt times: idle_at
	// of the last idle report, idle_since of the first in that idle spell.
	// NULL until one arrives.
	`
ALTER TABLE runners ADD COLUMN idle_at    INTEGER;
ALTER TABLE runners ADD COLUMN idle_since INTEGER;
`,
	// v28: runners an agent stopped reporting (#561, SPEC.md §3.5 "Runners
	// without an agent"), kept for SampleRetention: a GitHub runner list read
	// before dropped_at can still have them. Unknown name '', unknown id 0.
	`
CREATE TABLE dropped_runners (
  name             TEXT NOT NULL COLLATE NOCASE,
  scope            TEXT NOT NULL,
  github_runner_id INTEGER NOT NULL,
  dropped_at       INTEGER NOT NULL,
  PRIMARY KEY (name, scope, github_runner_id)
) WITHOUT ROWID;
`,
	// v29: whether the service of a runner without a listener is disabled, as
	// its agent reports it (#603, SPEC.md §3.2): "enabled", "disabled", or ''
	// when not known, as from an agent that does not send it.
	`
ALTER TABLE runners ADD COLUMN service_state TEXT NOT NULL DEFAULT '';
`,
	// v30: when each machine was on (SPEC.md §3.9), kept after its samples are
	// gone. machine_hours: seconds on, and of those with no busy runner, per
	// UTC hour. machine_tracks: how far a machine's samples are counted, and
	// its vmcost.State then. machine_power: boots, starts and stops. The last
	// boot is known from the stored uptime.
	`
CREATE TABLE machine_hours (
  machine_id TEXT NOT NULL,
  hour       INTEGER NOT NULL,
  on_s       INTEGER NOT NULL,
  idle_s     INTEGER NOT NULL,
  PRIMARY KEY (machine_id, hour)
) WITHOUT ROWID;
CREATE TABLE machine_tracks (
  machine_id TEXT PRIMARY KEY,
  through    INTEGER NOT NULL,
  state      INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TABLE machine_power (
  machine_id TEXT NOT NULL,
  at         INTEGER NOT NULL,
  kind       TEXT NOT NULL,               -- boot | on | off
  PRIMARY KEY (machine_id, at, kind)
) WITHOUT ROWID;
INSERT INTO machine_power (machine_id, at, kind)
  SELECT id, last_seen_at - uptime_s, 'boot' FROM machines WHERE uptime_s > 0 AND last_seen_at > uptime_s;
`,
	// v31: what the scaler decided (SPEC.md §3.10), one row per start or stop
	// and per new refusal. Open ones have ended_at 0; a refusal is never open,
	// but for 'held'. The index on jobs finds the last ended ones.
	`
CREATE TABLE scaler_actions (
  id           INTEGER PRIMARY KEY,
  at           INTEGER NOT NULL,
  machine_id   TEXT NOT NULL,             -- '' for a refusal about no machine
  action       TEXT NOT NULL,             -- start | stop
  kind         TEXT NOT NULL,             -- dry_run | manual | auto
  refused      TEXT NOT NULL DEFAULT '',
  detail       TEXT NOT NULL DEFAULT '',
  requires     TEXT NOT NULL DEFAULT '',
  demand_json  TEXT NOT NULL DEFAULT '[]',
  takes_json   TEXT NOT NULL DEFAULT '[]',
  waited_s     INTEGER,
  idle_s       INTEGER,
  usd_per_hour REAL,                      -- NULL: not known
  steps_json   TEXT NOT NULL DEFAULT '[]',
  ended_at     INTEGER NOT NULL DEFAULT 0,
  ended        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX jobs_by_completed ON jobs(completed_at) WHERE completed_at IS NOT NULL;
CREATE INDEX scaler_actions_by_time ON scaler_actions(at);
CREATE INDEX scaler_actions_open ON scaler_actions(at) WHERE ended_at = 0;
`,
	// v32: the CPU each second (SPEC.md §3.3). NULL where the agent sent none:
	// older agents, and samples from before. The cores are kept for a
	// machine's latest sample only, the one at cpu_cores_t: one byte per core
	// with its average, then one per core with its max.
	`
ALTER TABLE samples ADD COLUMN cpu_seconds       REAL;
ALTER TABLE samples ADD COLUMN cpu_max_pct       REAL;
ALTER TABLE samples ADD COLUMN cpu_saturated_pct REAL;
ALTER TABLE samples ADD COLUMN cpu_user_pct      REAL;
ALTER TABLE samples ADD COLUMN cpu_system_pct    REAL;
ALTER TABLE samples ADD COLUMN cpu_iowait_pct    REAL;
ALTER TABLE samples ADD COLUMN cpu_steal_pct     REAL;
ALTER TABLE samples ADD COLUMN run_queue_max     INTEGER;
ALTER TABLE machines ADD COLUMN cpu_cores   BLOB;
ALTER TABLE machines ADD COLUMN cpu_cores_t INTEGER;
`,
	// v33: machines marked as stopped on purpose (SPEC.md §3.2).
	// stopped_at 0 is not marked; stopped_by is then '', or 'user' once a user
	// cleared a mark, which keeps the runner rule from setting it again.
	`
ALTER TABLE machines ADD COLUMN stopped_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE machines ADD COLUMN stopped_by TEXT NOT NULL DEFAULT '';
`,
	// v34: what a cloud billed per UTC day, service and region (SPEC.md §3.9).
	`
CREATE TABLE cloud_costs (
  day         TEXT NOT NULL,              -- 2026-05-10
  service     TEXT NOT NULL,
  region      TEXT NOT NULL,
  usd         REAL NOT NULL,
  imported_at INTEGER NOT NULL,
  PRIMARY KEY (day, service, region)
) WITHOUT ROWID;
`,
	// v35 (SPEC.md §3.1 "Queue read"): when a read first saw the job waiting
	// for a runner (status queued), and first saw it started. NULL: never
	// seen so, or stored before.
	`
ALTER TABLE jobs ADD COLUMN first_waiting_at      INTEGER;
ALTER TABLE jobs ADD COLUMN first_started_seen_at INTEGER;
`,
	// v36: what the scaler really does (SPEC.md §3.10). stage: '' for a dry run,
	// sent before Azure is asked, starting or stopping while Azure
	// says so, confirmed once it is done. at is when it was decided. off_at is
	// when Azure last said, at the end of the row, that the machine is off.
	// azure_id is what was asked: the machine may leave the settings meanwhile.
	// runners.quiet_since is idle_since over gaps between heartbeats.
	`
ALTER TABLE runners ADD COLUMN quiet_since INTEGER;
UPDATE runners SET quiet_since = idle_since;
ALTER TABLE scaler_actions ADD COLUMN stage TEXT NOT NULL DEFAULT '';
ALTER TABLE scaler_actions ADD COLUMN sent_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN tried_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN confirmed_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN idle_since INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN due_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN tries INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN error TEXT NOT NULL DEFAULT '';
ALTER TABLE scaler_actions ADD COLUMN lost_job TEXT NOT NULL DEFAULT '';
ALTER TABLE scaler_actions ADD COLUMN off_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN azure_id TEXT NOT NULL DEFAULT '';
CREATE INDEX scaler_actions_ended ON scaler_actions(ended_at);
`,
	// v37: pressure (SPEC.md §3.3). NULL where the agent sent none: older
	// agents, samples from before, and what the OS does not have.
	`
ALTER TABLE samples ADD COLUMN psi_cpu_some  REAL;
ALTER TABLE samples ADD COLUMN psi_mem_some  REAL;
ALTER TABLE samples ADD COLUMN psi_mem_full  REAL;
ALTER TABLE samples ADD COLUMN psi_io_some   REAL;
ALTER TABLE samples ADD COLUMN psi_io_full   REAL;
ALTER TABLE samples ADD COLUMN swap_in_bps   INTEGER;
ALTER TABLE samples ADD COLUMN swap_out_bps  INTEGER;
ALTER TABLE samples ADD COLUMN mem_level     INTEGER;
ALTER TABLE samples ADD COLUMN thermal_level INTEGER;
`,
	// v38: Overview history (§6). The histogram keeps the runner counts
	// available for clipping to the current group on a shared machine.
	`
CREATE TABLE runner_hours (
  hour       INTEGER NOT NULL,
  machine_id TEXT NOT NULL,
  online     INTEGER NOT NULL,
  busy       INTEGER NOT NULL,
  seconds    INTEGER NOT NULL,
  PRIMARY KEY (hour, machine_id, online, busy)
) WITHOUT ROWID;
CREATE TABLE runner_hour_cursors (
  machine_id TEXT PRIMARY KEY,
  t          INTEGER NOT NULL       -- last known runner reading, even in a drain
) WITHOUT ROWID;
CREATE TABLE queue_hours (
  hour           INTEGER PRIMARY KEY,
  waiting        INTEGER NOT NULL,
  oldest_wait_s  INTEGER,
  idle_cant_take INTEGER NOT NULL,
  projects       TEXT NOT NULL      -- JSON: simultaneous counts and longest waits
) WITHOUT ROWID;
`,
	// v39: observations for machine timing (§3.10). Older rows only have
	// the original first attempt. A new row has no call until it was made.
	`
ALTER TABLE scaler_actions ADD COLUMN called_at INTEGER;
ALTER TABLE scaler_actions ADD COLUMN vm_size TEXT NOT NULL DEFAULT '';
ALTER TABLE scaler_actions ADD COLUMN skipped_tries INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN unsent_tries INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN timing_reset INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN trigger_json TEXT;
ALTER TABLE scaler_actions ADD COLUMN running_at INTEGER;
ALTER TABLE scaler_actions ADD COLUMN ready_at INTEGER;
ALTER TABLE scaler_actions ADD COLUMN matching_at INTEGER;
-- The Overview window uses the first dispatch, falling back to the first attempt for unknowns.
CREATE INDEX scaler_calls ON scaler_actions(COALESCE(CASE WHEN timing_reset=0 THEN called_at END,sent_at)) WHERE kind='auto' AND stage<>'';
CREATE INDEX scaler_waiting ON scaler_actions(matching_at) WHERE trigger_json IS NOT NULL;
CREATE INDEX scaler_machine_calls ON scaler_actions(machine_id, id) WHERE kind='auto' AND stage<>'';
`,
	// v40: the holds asked for before a stop (§3.10). A row is written before
	// anyone may change a runner, and is all that a restart goes by.
	`
CREATE TABLE scaler_holds (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  machine_id TEXT NOT NULL,
  phase      TEXT NOT NULL,              -- hold, release or closed
  roster     TEXT NOT NULL,              -- JSON: the runners
  since      INTEGER NOT NULL,
  action_id  INTEGER NOT NULL DEFAULT 0, -- the stop that was sent under it
  release_at INTEGER NOT NULL DEFAULT 0,
  reason     TEXT NOT NULL DEFAULT '',   -- why it was released
  closed_at  INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX scaler_holds_open ON scaler_holds(machine_id) WHERE phase <> 'closed';
`,
	// v41: when a read saw an approval or a concurrency group let a run or a
	// job go (§3.1 "Released"). NULL: never held, held now, or not known.
	`
ALTER TABLE runs ADD COLUMN released_at INTEGER;
ALTER TABLE jobs ADD COLUMN released_at INTEGER;
CREATE INDEX jobs_by_released ON jobs(released_at) WHERE released_at IS NOT NULL;
`,
	// v42: the one request of each stop (§3.10 "One request per stop"),
	// written before it is sent.
	`
CREATE TABLE scaler_stops (
  id         TEXT PRIMARY KEY,           -- the request id that Azure gets
  machine_id TEXT NOT NULL,
  azure_id   TEXT NOT NULL,
  hold_id    INTEGER NOT NULL,
  action_id  INTEGER NOT NULL DEFAULT 0, -- its row of scaler_actions, once it may have been sent
  state      TEXT NOT NULL,              -- permit, possibly_sent, off, refused or never_sent
  created_at INTEGER NOT NULL,
  sent_at    INTEGER NOT NULL DEFAULT 0,
  operation  TEXT NOT NULL DEFAULT '',   -- Azure's reference to it
  ended_at   INTEGER NOT NULL DEFAULT 0,
  operation_ended_at INTEGER NOT NULL DEFAULT 0,
  reason     TEXT NOT NULL DEFAULT '',
  ended_by   TEXT NOT NULL DEFAULT ''    -- azure, sender or abort
);
CREATE UNIQUE INDEX scaler_stops_open ON scaler_stops(machine_id) WHERE state IN ('permit', 'possibly_sent');
CREATE INDEX scaler_stops_action ON scaler_stops(action_id) WHERE action_id <> 0;
`,
	// v43: a start under the owner's inventory has a single durable request.
	`
ALTER TABLE scaler_actions ADD COLUMN start_request TEXT NOT NULL DEFAULT '';
ALTER TABLE scaler_actions ADD COLUMN start_state TEXT NOT NULL DEFAULT '';
ALTER TABLE scaler_actions ADD COLUMN start_operation TEXT NOT NULL DEFAULT '';
ALTER TABLE scaler_actions ADD COLUMN start_op_end INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN start_released INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scaler_actions ADD COLUMN start_power TEXT NOT NULL DEFAULT '';
ALTER TABLE scaler_actions ADD COLUMN start_power_since INTEGER NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX scaler_start_request ON scaler_actions(start_request) WHERE start_request<>'';
CREATE INDEX scaler_handsoff_audit ON audit_log(id) WHERE action='scaler_handsoff';
`,
	// v44: the VM read can fail independently of the start request.
	`
ALTER TABLE scaler_actions ADD COLUMN start_read_error TEXT;
`,
	// v45: private, permanent proof bindings. Neither an audit purge nor
	// releasing an exclusion allows the same credential to be used again.
	`
CREATE TABLE scaler_exclusions (
 id TEXT PRIMARY KEY, machine_id TEXT NOT NULL, azure_id TEXT NOT NULL,
 since INTEGER NOT NULL, acquired INTEGER NOT NULL, digest BLOB UNIQUE, request BLOB,
 expected_power TEXT NOT NULL DEFAULT '',
 by_uid INTEGER NOT NULL DEFAULT -1, by_name TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '',
 recorded INTEGER NOT NULL DEFAULT 0,
 ended INTEGER NOT NULL DEFAULT 0, ended_at INTEGER NOT NULL DEFAULT 0,
 ending TEXT NOT NULL DEFAULT '', end_request BLOB
);
CREATE UNIQUE INDEX scaler_exclusions_active ON scaler_exclusions(machine_id) WHERE ended=0;
CREATE INDEX scaler_exclusions_alert ON scaler_exclusions(ended_at) WHERE ending='emergency';
CREATE TABLE scaler_checkpoint (singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 version INTEGER NOT NULL, generation TEXT NOT NULL);
CREATE TABLE scaler_history (
 machine_id TEXT PRIMARY KEY, azure_id TEXT NOT NULL UNIQUE,
 registered_at INTEGER NOT NULL, vm_id TEXT NOT NULL,
 verified_at INTEGER NOT NULL CHECK(verified_at>0), verified_by TEXT NOT NULL, evidence TEXT NOT NULL,
 other_writers TEXT NOT NULL, quiet_until INTEGER NOT NULL, activity_read_at INTEGER NOT NULL
);
`,
	// v46: the alarms that go to a person (§3.11), one open row for each event
	// and machine, and one for each thing that happened once. id is the number in the message.
	`
CREATE TABLE alarms (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  event      TEXT NOT NULL,
  machine_id TEXT NOT NULL,              -- '': one for the whole fleet
  occurrence TEXT NOT NULL,              -- of what happened once: which one; '' for what lasts
  code       TEXT NOT NULL,              -- this and the next two: as last told
  rank       INTEGER NOT NULL,
  act        INTEGER NOT NULL,           -- 1: act now, 0: for information
  items      TEXT NOT NULL,              -- JSON: what it is about (AlarmItem)
  pending    TEXT NOT NULL DEFAULT '',   -- the message not confirmed yet: alarm, repeat, due or over
  tries      INTEGER NOT NULL DEFAULT 0, -- of that message
  first_seen INTEGER NOT NULL,
  last_sent  INTEGER NOT NULL DEFAULT 0, -- the last message that was confirmed
  gone       INTEGER NOT NULL DEFAULT 0, -- 1: not raised at the last look
  changed    INTEGER NOT NULL,           -- since when gone is as it is
  flapping   INTEGER NOT NULL DEFAULT 0, -- 1: its end waits for an hour of quiet
  due_at     INTEGER NOT NULL DEFAULT 0,
  due_told   INTEGER NOT NULL DEFAULT 0, -- the due_at that was announced
  over_at    INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX alarms_open ON alarms(event, machine_id, occurrence) WHERE over_at = 0;
CREATE INDEX alarms_over ON alarms(over_at);
`,
	// v47: which machine a dropped runner was on, '' when not known: from
	// before this version, or two machines had the same one (§3.10, lost jobs).
	`
ALTER TABLE dropped_runners ADD COLUMN machine_id TEXT NOT NULL DEFAULT '';
`,
	// v48: 1 for a managed runner registered without GitHub's default labels
	// (§3.2). 0 from before this version and from an older agent.
	`
ALTER TABLE runners ADD COLUMN no_default_labels INTEGER NOT NULL DEFAULT 0;
`,
	// v49: the first of the reports in a row that had the runner busy, at the
	// server's receipt (§3.1 "Busy without a job"). NULL: not busy, or not known.
	`
ALTER TABLE runners ADD COLUMN busy_since INTEGER;
`,
}
