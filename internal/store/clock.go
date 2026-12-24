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
// at its next heartbeat.
func (s *Store) ForgetReadsAhead(ctx context.Context) error {
	now := s.now()
	limit, silent := now.Add(ClockSlack).Unix(), now.Add(-OnlineAfter-time.Second)
	if _, err := s.DB.ExecContext(ctx, `UPDATE runs SET jobs_read_at=NULL,jobs_synced_updated_at=NULL
		WHERE status IN ('queued','in_progress') AND jobs_read_at>?`, limit); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE machines SET last_seen_at=?,heartbeat_received_ns=? WHERE last_seen_at>?`,
		Unix(silent), silent.UnixNano(), limit); err != nil {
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
