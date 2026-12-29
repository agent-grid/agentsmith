package store

import (
	"context"
	"strconv"
	"time"
)

// ClockSlack is how far ahead of now a stored time may be and still count as
// now: ordinary time sync moves a clock by less. A time further ahead is from
// before the clock was set back, and nobody knows how old it is (SPEC.md §3.1
// "Queue read").
const ClockSlack = 5 * time.Second

// Ahead: at is from before the clock was set back.
func Ahead(at, now time.Time) bool { return at.Sub(now) > ClockSlack }

// ReadTooOld is the one rule for the age of a read or report that something
// acts on: at is over limit before now, or in the future.
func ReadTooOld(at, now time.Time, limit time.Duration) bool {
	return now.Sub(at) > limit || Ahead(at, now)
}

// currentSpanS is the width in seconds of the times that are current.
var currentSpanS = strconv.Itoa(int((OnlineAfter + ClockSlack) / time.Second))

// ForgetReadsAhead makes the lists and jobs of open runs that were read at a
// time in the future count as never read. Else such a read would look fresh
// again, for QueueStaleAfter, once the clock gets to its time. A heartbeat from
// the future becomes one that is just no longer current, for the same reason: a
// machine that is off is then known to be off, and one that reports is current
// at its next heartbeat. Its heartbeat_received_ns is then NULL: nobody saw the
// machine silent for that long (ApplyHeartbeatWith). When on-demand VMs were
// switched on is forgotten too, or the count they keep would be lost once the
// clock gets there (StateBurstSince).
func (s *Store) ForgetReadsAhead(ctx context.Context) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Only now, with the write lock: what was stored while this waited for it is
	// not from the future.
	now := s.now()
	limit := now.Add(ClockSlack).Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET jobs_read_at=NULL,jobs_synced_updated_at=NULL
		WHERE status IN ('queued','in_progress') AND jobs_read_at>?`, limit); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE machines SET last_seen_at=?,heartbeat_received_ns=NULL WHERE last_seen_at>?`,
		Unix(now.Add(-OnlineAfter-time.Second)), limit); err != nil {
		return err
	}
	// Nor is a runner's last report, or its last idle one, seen as a new one once
	// the clock gets there. The two are the same when the last report proved it idle,
	// and stay so. Any other idle one becomes unknown, also one that is 0 from an earlier
	// time: it must not equal a last report that is forgotten, now or later.
	if _, err := tx.ExecContext(ctx, `UPDATE runners SET last_seen_at=CASE WHEN last_seen_at>?1 THEN 0 ELSE last_seen_at END,
		idle_at=CASE WHEN idle_at BETWEEN 1 AND ?1 THEN idle_at WHEN idle_at=last_seen_at THEN 0 END WHERE last_seen_at>?1 OR idle_at>?1`, limit); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM state WHERE key=? AND CAST(value_json AS INTEGER)>?`, StateBurstSince, limit); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var l queueLists
	if _, err := s.GetState(ctx, stateQueueLists, &l); err != nil {
		return err
	}
	if !l.forgetAhead(limit) {
		return nil
	}
	return s.PutState(ctx, stateQueueLists, l)
}

// forgetAhead does it for the lists read after limit, and says whether any was.
func (l queueLists) forgetAhead(limit int64) (any bool) {
	for r, at := range l.ReadAt {
		if at > limit {
			l.ReadAt[r], any = 0, true
		}
	}
	return any
}
