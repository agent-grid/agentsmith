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
}
