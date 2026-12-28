package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// RunnerReport is the last that an agent reported of a runner, in the server's
// time.
type RunnerReport struct {
	MachineID, RootHash, Name, Scope string
	ID                               int64 // the GitHub runner id, 0 when none
	Listener, Busy                   bool
	Idle                             bool      // that report proves that it has no job (provesIdle)
	IdleSince                        time.Time // the first of the idle reports in a row, at most OnlineAfter apart
	SeenAt                           time.Time
}

// RunnerReports is every runner that an agent reports.
func (s *Store) RunnerReports(ctx context.Context) ([]RunnerReport, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT machine_id, root_hash, name, scope, COALESCE(github_runner_id, 0), listener, busy,
		COALESCE(idle_at = last_seen_at AND idle_since IS NOT NULL, 0), COALESCE(idle_since, 0), last_seen_at FROM runners`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunnerReport
	for rows.Next() {
		var r RunnerReport
		var since, seen int64
		if err := rows.Scan(&r.MachineID, &r.RootHash, &r.Name, &r.Scope, &r.ID, &r.Listener, &r.Busy, &r.Idle, &since, &seen); err != nil {
			return nil, err
		}
		r.IdleSince, r.SeenAt = Time(since), Time(seen)
		out = append(out, r)
	}
	return out, rows.Err()
}

// GoneRunner is a runner that its machine's agent no longer reports.
type GoneRunner struct {
	MachineID string    `json:"machine_id"`
	RootHash  string    `json:"root_hash"`
	Name      string    `json:"name,omitempty"`
	Scope     string    `json:"scope,omitempty"`
	ID        int64     `json:"id,omitempty"`
	At        time.Time `json:"at"`
}

// GoneRunnerFor is how long one is kept.
const GoneRunnerFor = 24 * time.Hour

const stateGoneRunners = "gone_runners"

// GoneRunners is every runner that went missing in the last GoneRunnerFor.
// Read it after RunnerReports: one that goes between the two is then in both,
// never in neither.
func (s *Store) GoneRunners(ctx context.Context, now time.Time) ([]GoneRunner, error) {
	var out []GoneRunner
	_, err := s.GetState(ctx, stateGoneRunners, &out)
	return recentlyGone(out, now), err
}

func recentlyGone(all []GoneRunner, now time.Time) []GoneRunner {
	return slices.DeleteFunc(all, func(g GoneRunner) bool { return ReadTooOld(g.At, now, GoneRunnerFor) })
}

// noteGone adds runners that a report no longer has.
func noteGone(ctx context.Context, tx *sql.Tx, now time.Time, gone []GoneRunner) error {
	if len(gone) == 0 {
		return nil
	}
	var raw string
	var all []GoneRunner
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM state WHERE key = ?`, stateGoneRunners).Scan(&raw)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &all)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, g := range gone {
		all = slices.DeleteFunc(all, func(o GoneRunner) bool {
			return o.MachineID == g.MachineID && o.RootHash == g.RootHash && o.Name == g.Name && o.ID == g.ID
		})
		all = append(all, g)
	}
	b, err := json.Marshal(recentlyGone(all, now))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO state (key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`, stateGoneRunners, string(b), Unix(now))
	return err
}
