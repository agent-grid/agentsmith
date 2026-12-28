package store

import (
	"context"
	"database/sql"
	"slices"
)

// closedStartSeconds bounds allocation between a real enrolled request
// and proof of deallocation on that same start. This also covers a VM
// confirmed running that went off before its first guest report. Ordinary
// successful starts have no off_at here. Open requests keep their own bound.
func closedStartSeconds(ctx context.Context, tx *sql.Tx, on []MachineOn, ids []string, from, now int64) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT machine_id, sent_at, off_at FROM scaler_actions
		WHERE kind='auto' AND action='start' AND start_request<>'' AND start_state<>'never_sent'
		AND ended_at>?1 AND off_at>?1 AND sent_at<?2 ORDER BY machine_id, sent_at`, from, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// The unrolled tail has exact dates. Exclude it before combining
	// intervals, so it cannot be charged again.
	until := make(map[string]int64)
	for _, m := range on {
		if slices.Contains(ids, m.ID) {
			until[m.ID] = now - m.tailS
		}
	}
	byHour := make(map[string]map[int64]int64)
	var previous string
	var through int64
	for rows.Next() {
		var id string
		var a, b int64
		if err := rows.Scan(&id, &a, &b); err != nil {
			return nil, err
		}
		if id != previous {
			previous, through = id, from
		}
		a, b = max(a, through), min(b, until[id])
		if b <= a {
			continue
		}
		through = b
		if byHour[id] == nil {
			byHour[id] = make(map[int64]int64)
		}
		for a < b {
			h := a - a%3600
			end := min(h+3600, b)
			byHour[id][h] += end - a
			a = end
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]int64)
	for id, hours := range byHour {
		if err := capStartHours(ctx, tx, id, hours, from, until[id]); err != nil {
			return nil, err
		}
		for _, seconds := range hours {
			out[id] += seconds
		}
	}
	return out, nil
}

// A roll preserves totals, not positions within an hour. Count distinct
// use when possible, never more than the time left in that hour.
func capStartHours(ctx context.Context, tx *sql.Tx, id string, hours map[int64]int64, from, until int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT hour, on_s FROM machine_hours WHERE machine_id=? AND hour>=? AND hour<?`, id, from, until)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var h, recorded int64
		if err := rows.Scan(&h, &recorded); err != nil {
			return err
		}
		hours[h] = min(hours[h], max(0, min(h+3600, until)-h-recorded))
	}
	return rows.Err()
}
