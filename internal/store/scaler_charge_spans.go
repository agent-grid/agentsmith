package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/agent-grid/agentsmith/internal/vmcost"
)

const startSpansKey = "scaler_start_spans/"

// startSpans reads positions, never an independent cost. Missing or
// malformed positions prove no overlap. A database error still propagates.
func startSpans(ctx context.Context, tx *sql.Tx, id string) (vmcost.Spans, error) {
	var raw string
	err := tx.QueryRowContext(ctx, "SELECT value_json FROM state WHERE key=?", startSpansKey+id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var spans vmcost.Spans
	if json.Unmarshal([]byte(raw), &spans) != nil {
		return nil, nil
	}
	for i, p := range spans {
		if p.Start <= 0 || p.End <= p.Start || i > 0 && p.Start < spans[i-1].End {
			return nil, nil
		}
	}
	return spans, nil
}

// saveStartSpans runs in the transaction that adds to machine_hours.
// Keep positions only for rolls that could have counted an enrolled
// request, including one still waiting for the provider's answer.
func saveStartSpans(ctx context.Context, tx *sql.Tx, id string, added vmcost.Spans) error {
	if len(added) == 0 {
		return nil
	}
	end := added[len(added)-1].End
	var needed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM scaler_actions
		WHERE machine_id=? AND `+enrolledStart+`
		AND sent_at<? AND (ended_at=0 OR off_at>?))`, id, end, added[0].Start).Scan(&needed); err != nil || !needed {
		return err
	}
	spans, err := startSpans(ctx, tx, id)
	if err != nil {
		return err
	}
	// Keep the preceding day as well, in any time zone and when the clocks
	// change: a day has at most 25 hours. The guest clock can be ahead
	// of the server and a decision may still be reading yesterday.
	from := end - int64(2*25*time.Hour/time.Second)
	var keep vmcost.Spans
	for _, p := range spans {
		keep.Add(max(p.Start, from), p.End)
	}
	for _, p := range added {
		keep.Add(max(p.Start, from), p.End)
	}
	raw, err := json.Marshal(keep)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO state(key,value_json,updated_at) VALUES (?,?,?)
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, updated_at=excluded.updated_at`,
		startSpansKey+id, string(raw), end)
	return err
}
