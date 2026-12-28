package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// storePause keeps the last look at a machine's local pause and the last one
// that showed an open pause (SPEC.md §3.10 "What the agent reports"). A look
// from the boot before, or from earlier in the same boot, changes nothing.
// Without a look only the fact is kept that the agent reports none: that ends
// no open pause. newest says that no later heartbeat was received before.
func storePause(ctx context.Context, tx *sql.Tx, machineID string, now, agentSent time.Time, look *api.PauseLook, newest bool) error {
	if look == nil {
		if !newest {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE machine_pause SET reported = 0 WHERE machine_id = ?`, machineID)
		return err
	}
	var boot, before string
	var uptime, ended int64
	var open sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT boot, boot_before, uptime_s, open_json, open_ended_at FROM machine_pause WHERE machine_id = ?`, machineID).
		Scan(&boot, &before, &uptime, &open, &ended)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	l := *look
	switch {
	case l.Boot == "" || l.UptimeS == 0: // it says nothing of its order: only unknown or no command
		if !newest {
			return nil
		}
	case l.Boot == boot:
		if l.UptimeS < uptime {
			return nil
		}
		uptime = l.UptimeS
	case l.Boot == before:
		return nil
	default:
		boot, before, uptime = l.Boot, boot, l.UptimeS
	}
	// From the agent's clock to the server's, and never in the future.
	at := now
	if ago := agentSent.Sub(l.At); !agentSent.IsZero() && ago > 0 {
		at = now.Add(-ago)
	}
	l.At = at.UTC().Truncate(time.Second)
	data, err := json.Marshal(l)
	if err != nil {
		return err
	}
	switch {
	case l.Open():
		open, ended = sql.NullString{String: string(data), Valid: true}, 0
	case l.State == api.PauseIdle && open.Valid && ended == 0:
		ended = Unix(l.At)
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO machine_pause (machine_id, reported, boot, boot_before, uptime_s, last_json, open_json, open_ended_at)
		VALUES (?, 1, ?, ?, ?, ?, ?, ?)`, machineID, boot, before, uptime, string(data), open, ended)
	return err
}

// MachinePause returns what is stored about a machine's local pause. Whether
// the machine is current is not looked at.
func (s *Store) MachinePause(ctx context.Context, machineID string) (api.MachinePause, error) {
	out := api.MachinePause{State: api.PauseNotReported}
	var reported bool
	var last string
	var open sql.NullString
	var ended int64
	err := s.DB.QueryRowContext(ctx, `SELECT reported, last_json, open_json, open_ended_at FROM machine_pause WHERE machine_id = ?`, machineID).
		Scan(&reported, &last, &open, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal([]byte(last), &out.Last); err != nil {
		return out, err
	}
	if reported {
		out.State, out.Reason = out.Last.State, out.Last.Reason
	}
	if open.Valid {
		if err := json.Unmarshal([]byte(open.String), &out.LastOpen); err != nil {
			return out, err
		}
	}
	if ended != 0 {
		t := Time(ended)
		out.LastOpenEndedAt = &t
	}
	return out, nil
}
