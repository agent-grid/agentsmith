package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// A smaller queue can still have the longest wait. Keep that maximum
// separately so we can discard counts that cannot win for any selection.
type queueProjects struct {
	Oldest map[string]int64 `json:"oldest,omitempty"`
	Counts []map[string]int `json:"counts,omitempty"`
}

func queueDominates(a, b map[string]int) bool {
	for repo, n := range b {
		if a[repo] < n {
			return false
		}
	}
	return true
}

func (p *queueProjects) add(counts map[string]int) {
	if len(counts) == 0 {
		return
	}
	for _, prev := range p.Counts {
		if queueDominates(prev, counts) {
			return
		}
	}
	p.Counts = slices.DeleteFunc(p.Counts, func(prev map[string]int) bool {
		return queueDominates(counts, prev)
	})
	p.Counts = append(p.Counts, counts)
}

func (p *queueProjects) peak(want map[string]bool) (waiting int, oldest *int64) {
	for repo := range want {
		if wait, ok := p.Oldest[repo]; ok && (oldest == nil || wait > *oldest) {
			oldest = &wait
		}
	}
	for _, counts := range p.Counts {
		sum := 0
		for repo, n := range counts {
			if want[repo] {
				sum += n
			}
		}
		waiting = max(waiting, sum)
	}
	return waiting, oldest
}

// archiveQueueHour merges the expiring part of a single hour. The
// caller deletes exactly those samples in the same transaction.
func archiveQueueHour(ctx context.Context, tx *sql.Tx, from, to int64) error {
	hour := Unix(Time(from).Truncate(time.Hour))
	var fleet QueueSample
	p := queueProjects{Oldest: make(map[string]int64)}
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT waiting, oldest_wait_s, idle_cant_take, projects
		FROM queue_hours WHERE hour = ?`, hour).Scan(&fleet.Waiting, &fleet.OldestWaitS, &fleet.IdleCantTake, &raw)
	if err == nil {
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
	} else if err != sql.ErrNoRows {
		return err
	}

	// The fleet row (repo '') starts each sample, including measured zeros.
	rows, err := tx.QueryContext(ctx, `SELECT t, repo, waiting, oldest_wait_s, idle_cant_take
		FROM queue_samples WHERE t >= ? AND t < ? ORDER BY t, repo`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	var at int64
	var counts map[string]int
	for rows.Next() {
		var t int64
		var repo string
		var waiting, idle int
		var oldest *int64
		if err := rows.Scan(&t, &repo, &waiting, &oldest, &idle); err != nil {
			return err
		}
		if repo == "" {
			p.add(counts)
			at, counts = t, make(map[string]int)
			fleet.Waiting = max(fleet.Waiting, waiting)
			fleet.IdleCantTake = max(fleet.IdleCantTake, idle)
			if oldest != nil && (fleet.OldestWaitS == nil || *oldest > *fleet.OldestWaitS) {
				fleet.OldestWaitS = oldest
			}
		} else if counts != nil && t == at {
			if waiting > 0 {
				counts[repo] = waiting
			}
			if oldest != nil {
				p.Oldest[repo] = max(p.Oldest[repo], *oldest)
			}
		}
	}
	if err := rows.Err(); err != nil || counts == nil {
		return err
	}
	p.add(counts)
	raw, err = json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO queue_hours
		(hour, waiting, oldest_wait_s, idle_cant_take, projects) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (hour) DO UPDATE SET waiting = excluded.waiting, oldest_wait_s = excluded.oldest_wait_s,
			idle_cant_take = excluded.idle_cant_take, projects = excluded.projects`,
		hour, fleet.Waiting, fleet.OldestWaitS, fleet.IdleCantTake, string(raw))
	return err
}

// QueueHours returns measured peaks for whole UTC hours in [from, to).
// The hour at the retention cutoff holds just its expired readings.
// As in QueueSamples, a project filter leaves idle runners fleet-wide.
func (s *Store) QueueHours(ctx context.Context, from, to time.Time, repos ...string) ([]QueueSample, error) {
	start, end := wholeHours(from, to)
	return queueHours(ctx, s.DB, start, end, repos...)
}

func queueHours(ctx context.Context, db queryer, start, end int64, repos ...string) ([]QueueSample, error) {
	want := map[string]bool{}
	for _, repo := range repos {
		want[strings.ToLower(repo)] = true
	}
	rows, err := db.QueryContext(ctx, `SELECT hour, waiting, oldest_wait_s, idle_cant_take, CASE WHEN ? THEN projects END
		FROM queue_hours WHERE hour >= ? AND hour < ? ORDER BY hour`, len(want) > 0, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueueSample
	for rows.Next() {
		var hour int64
		var q QueueSample
		var raw []byte
		if err := rows.Scan(&hour, &q.Waiting, &q.OldestWaitS, &q.IdleCantTake, &raw); err != nil {
			return nil, err
		}
		q.T = Time(hour)
		if len(want) > 0 {
			var p queueProjects
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			q.Waiting, q.OldestWaitS = p.peak(want)
		}
		out = append(out, q)
	}
	return out, rows.Err()
}
