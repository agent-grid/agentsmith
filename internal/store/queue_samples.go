package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// QueueSample is one queue sample (SPEC.md §6 "Waiting jobs").
type QueueSample struct {
	T             time.Time
	Waiting       int
	OldestWaitS   *int64 // nil when nothing waited
	IdleCantTake  int    // fleet-wide only
	BurstWanted   *int   // fleet-wide only: VMs burst called for (SPEC.md §3.7); nil while it was off
	BurstUnserved int    // with BurstWanted: jobs a limit left without a VM
}

// AddQueueSample stores one sample: the fleet row and one row per repo in
// perRepo (repos with jobs waiting; a repo without a row had none). A
// second sample in the same second replaces the first.
func (s *Store) AddQueueSample(ctx context.Context, fleet QueueSample, perRepo map[string]QueueSample) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := Unix(fleet.T)
	if _, err := tx.ExecContext(ctx, `DELETE FROM queue_samples WHERE t = ?`, t); err != nil {
		return err
	}
	put := func(repo string, q QueueSample) error {
		var oldest sql.NullInt64
		if q.OldestWaitS != nil {
			oldest = sql.NullInt64{Int64: *q.OldestWaitS, Valid: true}
		}
		var burst, unserved sql.NullInt64
		if q.BurstWanted != nil {
			burst = sql.NullInt64{Int64: int64(*q.BurstWanted), Valid: true}
			unserved = sql.NullInt64{Int64: int64(q.BurstUnserved), Valid: true}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO queue_samples (t, repo, waiting, oldest_wait_s, idle_cant_take, burst_wanted, burst_unserved) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			t, repo, q.Waiting, oldest, q.IdleCantTake, burst, unserved)
		return err
	}
	if err := put("", fleet); err != nil {
		return err
	}
	for repo, q := range perRepo {
		q.IdleCantTake, q.BurstWanted, q.BurstUnserved = 0, nil, 0
		if err := put(strings.ToLower(repo), q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// QueueSamples returns one sample per fleet row in [from, to], oldest
// first. With repos (a project filter), Waiting is the sum of their rows at
// that time and OldestWaitS the longest; IdleCantTake stays fleet-wide.
// The burst counts are BurstSamples'.
func (s *Store) QueueSamples(ctx context.Context, from, to time.Time, repos ...string) ([]QueueSample, error) {
	return queueSamples(ctx, s.DB, from, to, repos...)
}

func queueSamples(ctx context.Context, db queryer, from, to time.Time, repos ...string) ([]QueueSample, error) {
	rows, err := db.QueryContext(ctx, `SELECT t, repo, waiting, oldest_wait_s, idle_cant_take FROM queue_samples
		WHERE t >= ? AND t <= ? ORDER BY t`, Unix(from), Unix(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := map[string]bool{}
	for _, r := range repos {
		want[strings.ToLower(r)] = true
	}
	var out []QueueSample
	byT := map[int64]int{}
	type part struct {
		t       int64
		waiting int
		oldest  sql.NullInt64
	}
	var parts []part
	for rows.Next() {
		var t int64
		var repo string
		var waiting, idle int
		var oldest sql.NullInt64
		if err := rows.Scan(&t, &repo, &waiting, &oldest, &idle); err != nil {
			return nil, err
		}
		if repo == "" {
			q := QueueSample{T: Time(t), IdleCantTake: idle}
			if len(want) == 0 {
				q.Waiting = waiting
				if oldest.Valid {
					v := oldest.Int64
					q.OldestWaitS = &v
				}
			}
			byT[t] = len(out)
			out = append(out, q)
		} else if want[repo] {
			parts = append(parts, part{t, waiting, oldest})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, p := range parts {
		i, ok := byT[p.t]
		if !ok {
			continue
		}
		q := &out[i]
		q.Waiting += p.waiting
		if p.oldest.Valid && (q.OldestWaitS == nil || p.oldest.Int64 > *q.OldestWaitS) {
			v := p.oldest.Int64
			q.OldestWaitS = &v
		}
	}
	return out, nil
}

// BurstSamples returns the fleet rows in [from, to], oldest first, with only
// T and the burst counts set.
func (s *Store) BurstSamples(ctx context.Context, from, to time.Time) ([]QueueSample, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT t, burst_wanted, burst_unserved FROM queue_samples
		WHERE t >= ? AND t <= ? AND repo = '' ORDER BY t`, Unix(from), Unix(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueueSample
	for rows.Next() {
		var t int64
		var wanted, unserved sql.NullInt64
		if err := rows.Scan(&t, &wanted, &unserved); err != nil {
			return nil, err
		}
		q := QueueSample{T: Time(t)}
		if wanted.Valid {
			v := int(wanted.Int64)
			q.BurstWanted, q.BurstUnserved = &v, int(unserved.Int64)
		}
		out = append(out, q)
	}
	return out, rows.Err()
}
