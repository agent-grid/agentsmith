package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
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
	var uptime, ended, clear int64
	var open sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT boot, boot_before, uptime_s, open_json, open_ended_at, clear_at FROM machine_pause WHERE machine_id = ?`, machineID).
		Scan(&boot, &before, &uptime, &open, &ended, &clear)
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
	if clear, err = recordPauses(ctx, tx, machineID, l, clear); err != nil {
		return err
	}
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
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO machine_pause (machine_id, reported, boot, boot_before, uptime_s, last_json, open_json, open_ended_at, clear_at)
		VALUES (?, 1, ?, ?, ?, ?, ?, ?, ?)`, machineID, boot, before, uptime, string(data), open, ended, clear)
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
	out.Recent, err = pauseRecords(ctx, s.DB, machineID, `ORDER BY seq DESC LIMIT `+strconv.Itoa(recentPauses))
	return out, err
}

const (
	recentPauses = 5   // in Machine.pause
	keptPauses   = 100 // for each machine, the newest
	// reportSlack is how long a heartbeat may be on its way, from its sent_at to
	// its receipt. A look may be older than it seems by as much.
	reportSlack = 30 * time.Second
)

// recordPauses keeps one record for each pause that the look names: the open
// one, and the last one that ended, which may have begun and ended since the
// look before. l.At is on the server's clock.
//
// clearAt is the time of the last look that named every pause until then; it
// returns the new one. It bounds when a pause that is new to the server can
// have begun. A look that is unknown, or whose command doesn't name the last
// pause, moves no such bound, so the bounds are too wide rather than too narrow.
func recordPauses(ctx context.Context, tx *sql.Tx, machineID string, l api.PauseLook, clearAt int64) (int64, error) {
	open := l.Open() && l.ID != ""
	told := open || l.State == api.PauseIdle // it says which pause is open, or that none is
	last := l.Last
	if l.State == api.PauseIdle && last == nil && l.ID != "" {
		// An older command names the last pause with idle, and says no more.
		last = &api.PauseEnded{How: api.PauseHowUnknown, ID: l.ID, Killed: api.PauseKilledUnknown}
	}
	records, err := pauseRecords(ctx, tx, machineID, `ORDER BY seq`)
	if err != nil {
		return clearAt, err
	}
	at, since := l.At, l.At.Add(-reportSlack)
	var unseen *time.Time
	if clearAt != 0 {
		t := Time(clearAt)
		unseen = &t
	}
	find := func(id string) *api.PauseRecord {
		i := slices.IndexFunc(records, func(r api.PauseRecord) bool { return r.ID == id })
		if i < 0 {
			records = append(records, api.PauseRecord{ID: id, Open: true, Killed: api.PauseKilledUnknown,
				PausedAt: api.PauseTime{NotBefore: unseen, NotAfter: &at}, KilledAt: api.PauseTime{NotBefore: unseen}, EndedAt: api.PauseTime{NotBefore: unseen}})
			i = len(records) - 1
		}
		return &records[i]
	}
	before := slices.Clone(records)
	if last != nil && last.ID != "" && !(open && last.ID == l.ID) {
		endPause(find(last.ID), *last, at)
	}
	if open {
		r := find(l.ID)
		r.Open, r.How, r.EndedAt = true, "", api.PauseTime{NotBefore: &since}
		if l.FrozenFor > 0 && r.PausedAt.At == nil {
			r.PausedAt.At = ago(at, l.FrozenFor)
		}
		killedPause(r, l.Killed, l.KilledAgo, l.KilledAtUnreliable, at)
		if r.Killed == api.PauseKilledNo {
			r.KilledAt.NotBefore = &since
		}
	}
	for i := range records {
		if r := &records[i]; told && r.Open && !(open && r.ID == l.ID) {
			// It is over, and nothing says how: it may have been sealed meanwhile.
			endPause(r, api.PauseEnded{How: api.PauseHowUnknown, Killed: api.PauseKilledUnknown}, at)
		}
	}
	for i, r := range records {
		data, err := json.Marshal(r)
		if err != nil {
			return clearAt, err
		}
		if i < len(before) {
			if old, err := json.Marshal(before[i]); err != nil || string(old) == string(data) {
				if err != nil {
					return clearAt, err
				}
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO machine_pauses (machine_id, pause_id, record_json) VALUES (?, ?, ?)
			ON CONFLICT (machine_id, pause_id) DO UPDATE SET record_json = excluded.record_json`, machineID, r.ID, string(data)); err != nil {
			return clearAt, err
		}
	}
	if len(records) > keptPauses {
		if _, err := tx.ExecContext(ctx, `DELETE FROM machine_pauses WHERE machine_id = ?1 AND seq NOT IN
			(SELECT seq FROM machine_pauses WHERE machine_id = ?1 ORDER BY seq DESC LIMIT ?2)`, machineID, keptPauses); err != nil {
			return clearAt, err
		}
	}
	if told && last != nil && (last.ID != "" || last.How == api.PauseHowNone) ||
		l.State == api.PauseIdle && last == nil { // an older command, and no pause yet
		clearAt = Unix(since)
	}
	return clearAt, nil
}

// endPause notes that a pause is over. What is known already stays; only what
// was missing is filled in.
func endPause(r *api.PauseRecord, e api.PauseEnded, at time.Time) {
	r.Open = false
	known := r.EndedAt.NotAfter != nil && e.Killed == api.PauseKilledUnknown // an earlier look said at least as much
	if r.EndedAt.NotAfter == nil {
		r.EndedAt.NotAfter = &at
	}
	if r.EndedAt.At == nil && e.EndedAgo > 0 {
		r.EndedAt.At = ago(at, e.EndedAgo)
	}
	if r.How == "" || r.How == api.PauseHowUnknown {
		r.How, r.Code, r.Outcome = e.How, e.Code, e.Outcome
	}
	if r.Boot == "" {
		r.Boot = e.Boot
	}
	if len(r.Runners) == 0 {
		r.Runners = e.Runners
	}
	if r.EndedAtUnreliable.IsZero() {
		r.EndedAtUnreliable = e.EndedAtUnreliable
	}
	if known {
		return
	}
	killedPause(r, e.Killed, e.KilledAgo, e.KilledAtUnreliable, at)
	switch {
	case r.Killed == api.PauseKilledNo:
		r.KilledAt = api.PauseTime{}
	case r.KilledAt.NotAfter == nil: // if they were ended, then before the pause was over
		r.KilledAt.NotAfter = r.EndedAt.NotAfter
	}
}

// killedPause notes whether the runners were ended. A "yes" stays, whatever a
// later look says.
func killedPause(r *api.PauseRecord, killed string, seconds int64, unreliable, at time.Time) {
	if r.Killed != api.PauseKilledYes {
		r.Killed = killed
	}
	if killed != api.PauseKilledYes {
		return
	}
	if r.KilledAt.NotAfter == nil {
		r.KilledAt.NotAfter = &at
	}
	if r.KilledAt.At == nil && seconds > 0 {
		r.KilledAt.At = ago(at, seconds)
	}
	if r.KilledAtUnreliable.IsZero() {
		r.KilledAtUnreliable = unreliable
	}
}

func ago(at time.Time, seconds int64) *time.Time {
	t := at.Add(-time.Duration(seconds) * time.Second)
	return &t
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func pauseRecords(ctx context.Context, q querier, machineID, order string) ([]api.PauseRecord, error) {
	rows, err := q.QueryContext(ctx, `SELECT record_json FROM machine_pauses WHERE machine_id = ? `+order, machineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.PauseRecord
	for rows.Next() {
		var data string
		var r api.PauseRecord
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
