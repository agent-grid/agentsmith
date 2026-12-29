//go:build !windows

package server

import (
	"context"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Only the machine's own hold whose wait is over lets it be stopped. Without any,
// one may be asked for, but not again shortly after one ended or was refused.
func TestOpenHold(t *testing.T) {
	const none, ask, open = "no stop", "ask for one", "stop"
	for name, c := range map[string]struct {
		with func(l *liveFixture, now time.Time)
		want string
	}{
		"no hold": {func(*liveFixture, time.Time) {}, ask},
		"of another machine": {func(l *liveFixture, now time.Time) {
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxHeld = 2 })
			l.proven(l.ask(1), now)
		}, ask},
		"another machine has the only place": {func(l *liveFixture, now time.Time) { l.proven(l.ask(1), now) }, none},
		"it found no place just now": {func(l *liveFixture, now time.Time) {
			l.e.srv.scaler.holds.refused[l.id[0]] = holdRefused{at: now, why: holdWhy{holdEnough, ""}}
		}, ask},
		"proven":            {func(l *liveFixture, now time.Time) { l.proven(l.ask(0), now) }, open},
		"nobody watched it": {func(l *liveFixture, _ time.Time) { l.ask(0) }, none},
		"the wait is not over": {func(l *liveFixture, now time.Time) {
			l.proven(l.ask(0), now).off = now.Add(time.Second - scaler.StopHoldWait)
		}, none},
		"the labels are on": {func(l *liveFixture, now time.Time) { l.proven(l.ask(0), now).off = time.Time{} }, none},
		"the last read is old": {func(l *liveFixture, now time.Time) {
			l.proven(l.ask(0), now).last = now.Add(-time.Second - store.QueueStaleAfter)
		}, none},
		"and just not old": {func(l *liveFixture, now time.Time) { l.proven(l.ask(0), now).last = now.Add(-store.QueueStaleAfter) }, open},
		"a run has no jobs yet": {func(l *liveFixture, now time.Time) {
			l.proven(l.ask(0), now).block = holdWhy{holdRunNoJobs, "acme/web"}
		}, none},
		"let go": {func(l *liveFixture, now time.Time) {
			id := l.ask(0)
			l.proven(id, now)
			l.letGo(id, now)
		}, none},
		"over for 14 minutes": {func(l *liveFixture, now time.Time) { l.over(l.ask(0), now.Add(time.Second-holdPause)) }, none},
		"over for 15 minutes": {func(l *liveFixture, now time.Time) { l.over(l.ask(0), now.Add(-time.Second-holdPause)) }, ask},
		"refused just now": {func(l *liveFixture, now time.Time) {
			l.e.srv.scaler.holds.refused[l.id[0]] = holdRefused{at: now.Add(time.Second - refusedPause)}
		}, none},
		"refused a while ago": {func(l *liveFixture, now time.Time) {
			l.e.srv.scaler.holds.refused[l.id[0]] = holdRefused{at: now.Add(-refusedPause)}
		}, ask},
		"the agent is silent": {func(l *liveFixture, now time.Time) {
			l.proven(l.ask(0), now)
			l.exec(`UPDATE machines SET last_seen_at = last_seen_at - 120`)
		}, none},
	} {
		t.Run(name, func(t *testing.T) {
			l := idling(t)
			now := l.e.now()
			c.with(l, now)
			got, err := l.e.srv.openHold(t.Context(), l.id[0])
			if err != nil {
				t.Fatal(err)
			}
			is := none
			if got.id != 0 {
				is = open
			} else if got.ask {
				is = ask
			}
			if is != c.want {
				t.Errorf("%s, want %s", is, c.want)
			}
		})
	}
}

// proven makes the wait of the hold just over at now.
func (l *liveFixture) proven(id int64, now time.Time) *holdWatch {
	w := &holdWatch{off: now.Add(-scaler.StopHoldWait - holdScanLag - time.Minute), last: now, gone: map[string]time.Time{}}
	l.e.srv.scaler.holds.watch[id] = w
	return w
}

func (l *liveFixture) letGo(id int64, at time.Time) {
	l.t.Helper()
	if err := l.e.st.ReleaseHold(l.t.Context(), id, at, "test"); err != nil {
		l.t.Fatal(err)
	}
}

func (l *liveFixture) over(id int64, at time.Time) {
	l.t.Helper()
	l.letGo(id, at)
	if err := l.e.st.CloseHold(l.t.Context(), id, at, ""); err != nil {
		l.t.Fatal(err)
	}
}

// A stop that is under way without a hold, as after an update from before there
// were any, is not sent again. It is followed until Azure says how it ended.
func TestScalerStopFollowedWithoutHold(t *testing.T) {
	l := idling(t)
	l.az.quiet = true
	l.untilSent("deallocate 1")
	l.e.srv.scaler.holdOf = func(context.Context, string) (stopHold, error) { return stopHold{}, nil }
	for range 3 {
		l.minute()
		l.wantSent("deallocate 1")
		if rows := l.auto(); len(rows) != 1 || rows[0].EndedAt != nil {
			t.Fatalf("no longer followed: %+v", rows)
		}
	}
	l.az.power(0, vmDeallocated)
	l.minute()
	if rows := l.auto(); len(rows) != 1 || rows[0].Ended != "off" || l.mark(0) != api.StoppedByScaler {
		t.Fatalf("the late stop is not recorded: %+v, mark %q", rows, l.mark(0))
	}
}
