package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// RunnerList dates a machine's stored runners.
type RunnerList struct {
	// AsOf is when the server received the list that the runners are from. Nil
	// when it has none, when the list was empty and is not current (only the
	// agent's sent_at is kept then, and its clock can be off), and when the
	// server's clock was set back since.
	AsOf *time.Time
	// Current: the machine is current (MachineRow.Current) and its last
	// heartbeat brought this list. One whose scan failed brings none.
	Current bool
}

// listOrdered is that the list's sent_at (machines m) is the agent's own. One
// the server rewrote (HeartbeatContext.SentClamped) orders nothing, so the
// list may be older than the one before. It is SampleMaxFuture ahead of the
// heartbeat, or above the newest usable one, which the drains keep.
var listOrdered = `(COALESCE(m.runners_sent_at, 0) < m.last_seen_at + ` + strconv.Itoa(int(SampleMaxFuture/time.Second)) + `
	AND COALESCE(m.runners_sent_at, 0) <= COALESCE(m.drain_ready_sent_at, 0))`

// RunnerList reads a machine's runners as ListRunners does, and dates them, in
// one transaction: a new list that comes in meanwhile never dates old runners.
func (s *Store) RunnerList(ctx context.Context, machineID string, now time.Time) (l RunnerList, runners []api.Runner, err error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return l, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var current sql.NullBool // NULL without a heartbeat
	var at sql.NullInt64
	// Every list applied writes its receipt time to each of its runners and
	// deletes the others. ForgetReadsAhead makes that 0, and
	// heartbeat_received_ns NULL, where last_seen_at is no receipt time.
	err = tx.QueryRowContext(ctx, `SELECT m.runner_snapshot_current = 1 AND m.heartbeat_received_ns IS NOT NULL AND `+listOrdered+` AND `+CurrentSQL+`,
		CASE WHEN m.heartbeat_received_ns IS NULL THEN NULL WHEN m.runner_snapshot_current = 1 THEN m.last_seen_at
		  ELSE (SELECT NULLIF(MAX(r.last_seen_at), 0) FROM runners r WHERE r.machine_id = m.id) END
		FROM machines m WHERE m.id = ? AND m.revoked_at IS NULL`, now.Add(-OnlineAfter).Unix(), machineID).Scan(&current, &at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) { // no row: removed meanwhile
		return l, nil, err
	}
	l.Current = current.Bool
	if at.Valid && at.Int64 <= now.Add(ClockSlack).Unix() {
		l.AsOf = NullTime(at)
	}
	runners, err = s.listRunners(ctx, tx, machineID)
	return l, runners, err
}
