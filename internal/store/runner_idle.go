package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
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

// RunnerReports is every runner that an agent reports, and those that went
// missing from the machines there are, oldest first, also the settled ones. In
// one transaction: a runner that goes or comes back meanwhile is in one of them.
func (s *Store) RunnerReports(ctx context.Context) ([]RunnerReport, []GoneRunner, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	reports, err := runnerReports(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	gone, err := readGone(ctx, tx)
	return reports, gone, err
}

func runnerReports(ctx context.Context, tx *sql.Tx) ([]RunnerReport, error) {
	rows, err := tx.QueryContext(ctx, `SELECT machine_id, root_hash, name, scope, COALESCE(github_runner_id, 0), listener, busy,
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

// GoneRunner is a runner that its machine's agent no longer reports, and what
// is known of it since.
type GoneRunner struct {
	MachineID string    `json:"machine_id"`
	RootHash  string    `json:"root_hash"`
	Name      string    `json:"name,omitempty"`
	Scope     string    `json:"scope,omitempty"`
	ID        int64     `json:"id,omitempty"`
	At        time.Time `json:"at"`

	ListedAt time.Time `json:"listed_at,omitzero"` // the last read of a list of GitHub's that had it
	InRepo   bool      `json:"in_repo,omitempty"`  // its repository's list had it, before or since
	NoRepo   bool      `json:"no_repo,omitempty"`  // the last read of that list since did not
	NoOwner  bool      `json:"no_owner,omitempty"` // nor did that of its owner's list
	Back     bool      `json:"back,omitempty"`     // an agent reports it again, or another runner in its folder
}

// goneRunnerFor is how long a runner counts as missing after it was last
// reported or listed, when no list can say that it was removed.
const goneRunnerFor = 24 * time.Hour

// Missing reports whether g may still exist: it may only be down. An entry
// from a time to come, as after the clock was set back, is not old.
func (g GoneRunner) Missing(now time.Time) bool {
	last := g.At
	if g.ListedAt.After(last) {
		last = g.ListedAt
	}
	return !g.settled() && now.Sub(last) <= goneRunnerFor
}

// settled reports whether g is reported again or removed at GitHub. A
// repository's list never has an organization's runner, which an agent can
// report under a repository: alone it proves only that a runner it had is gone.
func (g GoneRunner) settled() bool {
	if strings.Contains(g.Scope, "/") {
		return g.Back || g.NoRepo && (g.InRepo || g.NoOwner)
	}
	return g.Back || g.NoOwner
}

// is reports whether GitHub's runner id, name is g. Two that have an id each
// must agree on it, and on the name when both are known: the ids of a
// repository and of its organization can coincide.
func (g GoneRunner) is(id int64, name string) bool {
	if g.ID != 0 && id != 0 {
		return g.ID == id && (g.Name == "" || name == "" || strings.EqualFold(g.Name, name))
	}
	return g.Name != "" && strings.EqualFold(g.Name, name)
}

// isReport reports whether a machine's report of a runner is of g. Another
// machine's must have its id: a name alone can be there twice.
func (g GoneRunner) isReport(machineID, scope string, id int64, name string) bool {
	return strings.EqualFold(g.Scope, scope) && (g.MachineID == machineID || g.ID != 0 && id != 0) && g.is(id, name)
}

// goneRunnersMax is how many are kept for each machine.
const goneRunnersMax = 100

const stateGoneRunners = "gone_runners"

func readGone(ctx context.Context, tx *sql.Tx) ([]GoneRunner, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM state WHERE key = ?`, stateGoneRunners).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []GoneRunner
	err = json.Unmarshal([]byte(raw), &out)
	return out, err
}

// editGone changes that list; edit reports whether it did.
func editGone(ctx context.Context, tx *sql.Tx, now time.Time, edit func([]GoneRunner) ([]GoneRunner, bool)) error {
	all, err := readGone(ctx, tx)
	if err != nil {
		return err
	}
	all, changed := edit(all)
	if !changed {
		return nil
	}
	if all, err = keptGone(ctx, tx, all); err != nil {
		return err
	}
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO state (key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`, stateGoneRunners, string(b), Unix(now))
	return err
}

// noteGone adds runners that a machine's report no longer has. came is those
// that it has now and did not have before, or not as they are.
func noteGone(ctx context.Context, tx *sql.Tx, now time.Time, machineID string, gone []GoneRunner, came []api.RunnerState) error {
	if len(gone) == 0 && len(came) == 0 {
		return nil
	}
	for i, g := range gone {
		listed, err := listedRunners(ctx, tx, g.Scope)
		if err != nil {
			return err
		}
		gone[i].InRepo = slices.ContainsFunc(listed, func(l GitHubRunnerRow) bool { return g.is(l.ID, l.Name) })
		// It can have come first: to another folder, or to another machine.
		if gone[i].Back, err = reportedNow(ctx, tx, now, g); err != nil {
			return err
		}
	}
	return editGone(ctx, tx, now, func(all []GoneRunner) ([]GoneRunner, bool) {
		changed := len(gone) > 0
		for i, g := range all {
			if g.Back || !slices.ContainsFunc(came, func(r api.RunnerState) bool {
				return g.MachineID == machineID && g.RootHash == r.RootHash || g.isReport(machineID, r.Scope, r.GitHubRunnerID, r.Name)
			}) {
				continue
			}
			all[i].Back, changed = true, true
		}
		return append(all, gone...), changed
	})
}

// reportedNow reports whether a machine whose reports are current has g.
func reportedNow(ctx context.Context, tx *sql.Tx, now time.Time, g GoneRunner) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.machine_id, r.scope, COALESCE(r.github_runner_id, 0), r.name FROM runners r
		JOIN machines m ON m.id = r.machine_id AND m.revoked_at IS NULL WHERE r.scope = ? COLLATE NOCASE AND r.last_seen_at BETWEEN ? AND ?`,
		g.Scope, Unix(now.Add(-OnlineAfter)), Unix(now.Add(ClockSlack)))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var machineID, scope, name string
		var id int64
		if err := rows.Scan(&machineID, &scope, &id, &name); err != nil {
			return false, err
		}
		found = found || g.isReport(machineID, scope, id, name)
	}
	return found, rows.Err()
}

func listedRunners(ctx context.Context, tx *sql.Tx, repo string) ([]GitHubRunnerRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name FROM gh_runners WHERE repo = ?`, strings.ToLower(repo))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GitHubRunnerRow
	for rows.Next() {
		var r GitHubRunnerRow
		if err := rows.Scan(&r.ID, &r.Name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// listRead notes what a good read at at of GitHub's list of an owner or a
// repository says of the runners that went missing before it.
func listRead(ctx context.Context, tx *sql.Tx, list string, at time.Time, runners []GitHubRunnerRow) error {
	return editGone(ctx, tx, at, func(all []GoneRunner) ([]GoneRunner, bool) {
		changed := false
		for i := range all {
			g := &all[i]
			owner, _, _ := strings.Cut(g.Scope, "/")
			ofRepo := strings.EqualFold(g.Scope, list) && strings.Contains(list, "/")
			if g.settled() || !at.After(g.At) || !ofRepo && !strings.EqualFold(owner, list) || g.ID == 0 && g.Name == "" {
				continue
			}
			has := slices.ContainsFunc(runners, func(r GitHubRunnerRow) bool { return g.is(r.ID, r.Name) || g.ID == 0 && r.Name == "" })
			if has {
				g.ListedAt = at
			}
			if ofRepo {
				g.InRepo, g.NoRepo = g.InRepo || has, !has
			} else {
				g.NoOwner = !has
			}
			changed = true
		}
		return all, changed
	})
}

// keptGone is all without those of machines that are gone too, and without a
// machine's oldest over goneRunnersMax, the settled ones first.
func keptGone(ctx context.Context, tx *sql.Tx, all []GoneRunner) ([]GoneRunner, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM machines WHERE revoked_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	room := map[string]int{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		room[id] = goneRunnersMax
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	keep := make([]bool, len(all))
	for _, settled := range []bool{false, true} {
		for i, g := range slices.Backward(all) {
			if g.settled() == settled && room[g.MachineID] > 0 {
				room[g.MachineID]--
				keep[i] = true
			}
		}
	}
	var out []GoneRunner
	for i, g := range all {
		if keep[i] {
			out = append(out, g)
		}
	}
	return out, nil
}
