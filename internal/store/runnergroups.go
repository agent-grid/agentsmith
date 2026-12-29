package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"
)

type RunnerGroup struct {
	ID      int64
	Name    string
	Repos   []string
	Members map[int64][]string // nil labels are unreported; [] is verified empty
	// Names are the members' runner names, for fleet runners whose agent
	// reports no GitHub runner id. Absent in snapshots saved before #261.
	Names map[int64]string `json:",omitempty"`
	// States are what GitHub said of each member in the same answer. Absent
	// in snapshots saved before #561: then not known.
	States map[int64]RunnerState `json:",omitempty"`
	// VerifiedAt is when GitHub gave this membership: SaveRunnerGroups sets
	// it, and a later failed attempt leaves it. Absent in snapshots saved
	// before #507.
	VerifiedAt *time.Time `json:",omitempty"`
}

// RunnerState is GitHub's word on a runner when its list was read.
type RunnerState struct {
	OS     string `json:",omitempty"`
	Online bool   `json:",omitempty"`
	Busy   bool   `json:",omitempty"`
}

type RunnerGroupSnapshot struct {
	AttemptAt  time.Time
	Credential string
	Watched    []string
	LastOK     bool
	Verified   bool
	VerifiedAt time.Time // when Groups were read from GitHub; zero when not known
	Groups     []RunnerGroup
}

// SaveRunnerGroups publishes a whole owner at once. A failed attempt leaves
// the last verified memberships and repository access in place.
func (s *Store) SaveRunnerGroups(ctx context.Context, owner string, snapshot RunnerGroupSnapshot) error {
	watched, err := json.Marshal(snapshot.Watched)
	if err != nil {
		return err
	}
	var groups any
	if snapshot.LastOK {
		stamped := slices.Clone(snapshot.Groups)
		for i := range stamped {
			stamped[i].VerifiedAt = &snapshot.AttemptAt
		}
		raw, err := json.Marshal(stamped)
		if err != nil {
			return err
		}
		groups = string(raw)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `INSERT INTO github_runner_groups (owner, attempt_at_ns, credential, watched_json, last_ok, groups_json)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(owner) DO UPDATE SET
		attempt_at_ns=excluded.attempt_at_ns, credential=excluded.credential, watched_json=excluded.watched_json,
		last_ok=excluded.last_ok, groups_json=COALESCE(excluded.groups_json, github_runner_groups.groups_json)
		WHERE excluded.attempt_at_ns >= github_runner_groups.attempt_at_ns`,
		owner, snapshot.AttemptAt.UnixNano(), snapshot.Credential, string(watched), snapshot.LastOK, groups)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n > 0 && snapshot.LastOK {
		var listed []GitHubRunnerRow
		for _, g := range snapshot.Groups {
			for id := range g.Members {
				listed = append(listed, GitHubRunnerRow{ID: id, Name: g.Names[id]})
			}
		}
		if err := listRead(ctx, tx, owner, snapshot.AttemptAt, listed); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) RunnerGroupSnapshots(ctx context.Context, owners []string) (map[string]RunnerGroupSnapshot, error) {
	keys, err := json.Marshal(owners)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT owner, attempt_at_ns, credential, watched_json, last_ok, groups_json
		FROM github_runner_groups WHERE owner IN (SELECT value FROM json_each(?))`, string(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]RunnerGroupSnapshot, len(owners))
	for rows.Next() {
		var owner, watched string
		var at int64
		var groups sql.NullString
		var snapshot RunnerGroupSnapshot
		if err := rows.Scan(&owner, &at, &snapshot.Credential, &watched, &snapshot.LastOK, &groups); err != nil {
			return nil, err
		}
		snapshot.AttemptAt = time.Unix(0, at)
		snapshot.Verified = groups.Valid
		if err := json.Unmarshal([]byte(watched), &snapshot.Watched); err != nil {
			return nil, err
		}
		if groups.Valid {
			if err := json.Unmarshal([]byte(groups.String), &snapshot.Groups); err != nil {
				return nil, err
			}
		}
		if snapshot.LastOK {
			snapshot.VerifiedAt = snapshot.AttemptAt
		} else if len(snapshot.Groups) > 0 && snapshot.Groups[0].VerifiedAt != nil {
			snapshot.VerifiedAt = *snapshot.Groups[0].VerifiedAt
		}
		out[owner] = snapshot
	}
	return out, rows.Err()
}
