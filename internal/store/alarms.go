package store

import (
	"context"
	"encoding/json"
	"time"
)

// alarmKept is how long an alarm that is over and told stays in the table.
const alarmKept = 90 * 24 * time.Hour

// Alarm.Pending: the message that is due and not confirmed yet.
const (
	AlarmNew    = "alarm"  // it is new, or got worse
	AlarmRepeat = "repeat" // the hourly one
	AlarmDue    = "due"    // DueAt is near
	AlarmOver   = "over"
)

// Alarm is one row of alarms: what a person hears as one thing (SPEC.md §3.11).
// Code, Rank, Act and Machines are what was last told; before the first message
// they are what will be.
type Alarm struct {
	ID        int64
	Event     string
	MachineID string // "": one for the whole fleet
	Code      string
	Rank      int
	Act       bool
	Machines  []string
	Pending   string // "": nothing is due
	Tries     int    // of the pending message
	FirstSeen time.Time
	LastSent  time.Time // zero: nothing was confirmed yet
	Gone      bool      // not raised at the last look
	Changed   time.Time // since when Gone is as it is
	Flapping  bool      // it came and went too often: its end waits for an hour of quiet
	DueAt     time.Time // zero: none is known
	DueTold   time.Time // the DueAt that was announced
	OverAt    time.Time // zero: open
}

// Alarms returns the alarms that are open, not told yet or over since the given
// time, oldest first.
func (s *Store) Alarms(ctx context.Context, since time.Time) ([]*Alarm, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, event, machine_id, code, rank, act, machines, pending, tries, first_seen, last_sent, gone, changed, flapping, due_at, due_told, over_at
		FROM alarms WHERE over_at = 0 OR pending <> '' OR over_at > ? ORDER BY id`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Alarm
	for rows.Next() {
		var a Alarm
		var machines string
		var first, sent, changed, due, told, over int64
		if err := rows.Scan(&a.ID, &a.Event, &a.MachineID, &a.Code, &a.Rank, &a.Act, &machines, &a.Pending, &a.Tries, &first, &sent, &a.Gone, &changed, &a.Flapping, &due, &told, &over); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(machines), &a.Machines); err != nil {
			return nil, err
		}
		a.FirstSeen, a.LastSent, a.Changed, a.DueAt, a.DueTold, a.OverAt = Time(first), alarmTime(sent), Time(changed), alarmTime(due), alarmTime(told), alarmTime(over)
		out = append(out, &a)
	}
	return out, rows.Err()
}

func alarmTime(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return Time(sec)
}

func alarmUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// SaveAlarms writes the rows in one transaction, those that are over first, and
// gives new ones (ID 0) their number.
func (s *Store) SaveAlarms(ctx context.Context, rows []*Alarm) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ids := map[*Alarm]int64{}
	for _, over := range []bool{true, false} {
		for _, a := range rows {
			if a.OverAt.IsZero() == over {
				continue
			}
			machines, err := json.Marshal(a.Machines)
			if err != nil {
				return err
			}
			v := []any{a.Event, a.MachineID, a.Code, a.Rank, a.Act, string(machines), a.Pending, a.Tries, a.FirstSeen.Unix(), alarmUnix(a.LastSent), a.Gone, a.Changed.Unix(),
				a.Flapping, alarmUnix(a.DueAt), alarmUnix(a.DueTold), alarmUnix(a.OverAt)}
			if a.ID == 0 {
				var id int64
				if err := tx.QueryRowContext(ctx, `INSERT INTO alarms (event, machine_id, code, rank, act, machines, pending, tries, first_seen, last_sent, gone, changed, flapping, due_at, due_told, over_at)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`, v...).Scan(&id); err != nil {
					return err
				}
				ids[a] = id
			} else if _, err := tx.ExecContext(ctx, `UPDATE alarms SET event = ?, machine_id = ?, code = ?, rank = ?, act = ?, machines = ?, pending = ?, tries = ?, first_seen = ?,
					last_sent = ?, gone = ?, changed = ?, flapping = ?, due_at = ?, due_told = ?, over_at = ? WHERE id = ?`, append(v, a.ID)...); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM alarms WHERE pending = '' AND over_at <> 0 AND over_at < ?`, s.now().Add(-alarmKept).Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for a, id := range ids {
		a.ID = id
	}
	return nil
}

// ForgetAlarms drops every alarm that is open or not told: whoever is written
// to from now on has heard of none of them.
func (s *Store) ForgetAlarms(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM alarms WHERE over_at = 0 OR pending <> ''`)
	return err
}
