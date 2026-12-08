package store

import (
	"context"
	"database/sql"
	"time"
)

type MachineJobWindow struct {
	Started   int
	Durations []float64
	Recent    []JobRecord
}

// MachineJobHistory reads recent rows and duration samples from one snapshot.
// Only the table's rows need the full job projection and provider enrichment.
func (s *Store) MachineJobHistory(ctx context.Context, machineID string, from, to time.Time, recentLimit int) (MachineJobWindow, error) {
	var out MachineJobWindow
	rules, err := s.ProviderRules(ctx)
	if err != nil {
		return out, err
	}
	fresh, err := s.jobFreshness(ctx)
	if err != nil {
		return out, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT CASE
		WHEN j.status='completed' AND j.completed_at>=j.started_at THEN j.completed_at-j.started_at
		END
		FROM jobs j INDEXED BY jobs_by_machine WHERE j.machine_id=? AND `+countedJob("j.")+jobStartWindow,
		machineID, from.Unix(), to.Unix())
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var duration sql.NullInt64
		if err := rows.Scan(&duration); err != nil {
			return out, err
		}
		out.Started++
		if duration.Valid {
			out.Durations = append(out.Durations, float64(duration.Int64))
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.Recent, err = queryJobs(ctx, tx, JobQuery{Machine: machineID, StartedFrom: from, StartedTo: to, Limit: recentLimit}, rules, fresh, false)
	return out, err
}
