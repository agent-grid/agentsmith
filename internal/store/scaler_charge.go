package store

import (
	"context"
	"database/sql"
	"slices"

	"github.com/agent-grid/agentsmith/internal/vmcost"
)

type startHour struct {
	possible int64 // union of closed start intervals in this hour
	overlap  int64 // part positioned in recorded time by the roll
}

// Only enrolled starts have a single request and require proof of
// deallocation. Legacy retries may mark an allocated, stopped VM off.
const enrolledStart = `kind='auto' AND stage<>'' AND refused='' AND action='start'
	AND start_request<>'' AND start_state<>'never_sent'`

// closedStartSeconds bounds allocation between a real enrolled request
// and proof of deallocation on that same start. This also covers a VM
// confirmed running that went off before its first guest report. Ordinary
// successful starts have no off_at here. Open requests keep their own bound.
func closedStartSeconds(ctx context.Context, tx *sql.Tx, on []MachineOn, ids []string, from, now int64) (map[string]int64, error) {
	// A clock correction can move ended_at back for the failure pause.
	// Only the dated power observation bounds the charge.
	rows, err := tx.QueryContext(ctx, `SELECT machine_id, sent_at, off_at FROM scaler_actions
		WHERE `+enrolledStart+` AND ended_at<>0 AND off_at>? AND sent_at<?
		ORDER BY machine_id, sent_at`, from, now)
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
	byHour := make(map[string]map[int64]startHour)
	var previous string
	var through int64
	var counted vmcost.Spans
	for rows.Next() {
		var id string
		var a, b int64
		if err := rows.Scan(&id, &a, &b); err != nil {
			return nil, err
		}
		if id != previous {
			previous, through = id, from
			counted = nil
		}
		a, b = max(a, through), min(b, until[id])
		if b <= a {
			continue
		}
		through = b
		if byHour[id] == nil {
			byHour[id] = make(map[int64]startHour)
			counted, err = startSpans(ctx, tx, id)
			if err != nil {
				return nil, err
			}
		}
		for a < b {
			h := a - a%3600
			end := min(h+3600, b)
			part := byHour[id][h]
			part.possible += end - a
			// The merged requests and the measured spans are both
			// disjoint and ordered. Keep a straddling span for later.
			for len(counted) > 0 && counted[0].Start < end {
				p := counted[0]
				part.overlap += max(0, min(p.End, end)-max(p.Start, a))
				if p.End > end {
					break
				}
				counted = counted[1:]
			}
			byHour[id][h] = part
			a = end
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := make(map[string]int64)
	for id, hours := range byHour {
		if err := capStartHours(ctx, tx, id, hours, from, until[id]); err != nil {
			return nil, err
		}
		for _, part := range hours {
			out[id] += part.possible
		}
	}
	return out, nil
}

// Remove proven overlap before capping unknown positions. The other
// order could erase a separate failed attempt in the same hour.
func capStartHours(ctx context.Context, tx *sql.Tx, id string, hours map[int64]startHour, from, until int64) error {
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
		part := hours[h]
		extra := part.possible - min(recorded, part.overlap)
		part.possible = min(extra, max(0, min(h+3600, until)-h-recorded))
		hours[h] = part
	}
	return rows.Err()
}
