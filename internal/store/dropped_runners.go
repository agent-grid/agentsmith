package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// DroppedRunner is a runner an agent stopped reporting: gone, renamed, or on
// a machine that was removed. A GitHub runner list read before At can still
// have it.
type DroppedRunner struct {
	Name, Scope string // as the agent reported them
	ID          int64  // the GitHub runner id it reported, 0 when none
	At          time.Time
}

// dropRunners remembers a machine's runners as dropped at now: the one at
// root, or all of them for "". Call it before their rows change. One that two
// machines had is on neither: its machine_id is empty.
func dropRunners(ctx context.Context, tx *sql.Tx, machineID, root string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO dropped_runners (name, scope, github_runner_id, dropped_at, machine_id)
		SELECT name, scope, COALESCE(github_runner_id, 0), ?1, machine_id FROM runners
		WHERE machine_id = ?2 AND (?3 = '' OR root_hash = ?3) AND (name <> '' OR github_runner_id IS NOT NULL)
		ON CONFLICT(name, scope, github_runner_id) DO UPDATE SET dropped_at = MAX(dropped_at, excluded.dropped_at),
			machine_id = CASE WHEN machine_id = excluded.machine_id THEN machine_id ELSE '' END`, Unix(now), machineID, root)
	return err
}

// DroppedRunners is every remembered runner with one of these names, and each
// without a name that has one of these ids. The Janitor forgets one after
// SampleRetention: read no list older than that against them.
func (s *Store) DroppedRunners(ctx context.Context, names []string, ids []int64) ([]DroppedRunner, error) {
	n, err := json.Marshal(names)
	if err != nil {
		return nil, err
	}
	i, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT name, scope, github_runner_id, dropped_at FROM dropped_runners
		WHERE name IN (SELECT value FROM json_each(?))
		UNION ALL SELECT name, scope, github_runner_id, dropped_at FROM dropped_runners
		WHERE name = '' AND github_runner_id IN (SELECT value FROM json_each(?))`, string(n), string(i))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DroppedRunner
	for rows.Next() {
		var d DroppedRunner
		var at int64
		if err := rows.Scan(&d.Name, &d.Scope, &d.ID, &at); err != nil {
			return nil, err
		}
		d.At = Time(at)
		out = append(out, d)
	}
	return out, rows.Err()
}
