//go:build !windows

package server

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

// contended is n machines that are off, each with a job waiting for it, and an
// idle one that none of the jobs can use. Every machine has a history: a day of
// recorded hours and closed starts, which a start reads under sendMu.
func contended(t *testing.T, n int) (l *liveFixture, rows []api.ScalerAction) {
	t.Helper()
	l = newLiveFixtureN(t, n+1)
	l.hub(func() { l.labels[n] = []string{"self-hosted", "linux", "docs"} })
	l.prices(slices.Repeat([]float64{.01}, n+1)...)
	l.live(false, false)
	for i := range n {
		l.off(i)
	}
	for range 12 { // until the last one was idle for long enough
		l.minute()
	}
	l.exec(`DELETE FROM scaler_actions`)
	l.inventory() // so that each start is sent once, and checked right before
	l.set(func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.MaxOn = n + 1
		// A job that waits this long keeps on every machine without labels
		// of its own. With them the stop also reads the jobs at GitHub.
		s.Machines[n].LinuxWakeLabels = []string{"docs"}
	})
	l.stopJobs(map[string]any{"id": 1000, "status": "queued", "labels": []string{"other"}})
	now := l.e.now()
	for m, id := range l.id {
		for h := vmcost.DayStart(now, time.UTC); h.Before(now.Add(-3 * time.Hour)); h = h.Add(time.Hour) {
			l.exec(`INSERT OR REPLACE INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES (?, ?, 1200, 600)`, id, h.Unix())
			for i := range 3 {
				if m == n {
					break // a start would count as its last work
				}
				at := h.Add(time.Duration(i) * 20 * time.Minute)
				l.exec(`INSERT INTO scaler_actions (machine_id, at, kind, action, stage, start_request, start_state, sent_at, ended_at, off_at, ended)
					VALUES (?, ?, 'auto', 'start', 'starting', ?, 'failed', ?, ?, ?, 'failed')`,
					id, at.Unix(), id+strconv.FormatInt(at.Unix(), 10), at.Unix(), at.Unix()+300, at.Unix()+300)
			}
		}
	}
	for range n {
		l.job("queued", "", time.Hour)
	}
	l.sync()
	in := waitingInput(t, l)
	for i := range n {
		job := []string{in.Demand[i].ID}
		rows = append(rows, api.ScalerAction{At: now, MachineID: l.id[i], Kind: api.ScalerAuto, Action: "start", Demand: job, Takes: job, Requires: in.Demand[i].Requires})
	}
	return l, append(rows, api.ScalerAction{At: now, MachineID: l.id[n], Kind: api.ScalerAuto, Action: "stop"})
}

// waitingInput is what a start would be checked with now.
func waitingInput(t *testing.T, l *liveFixture) scaler.Input {
	t.Helper()
	l.e.srv.renewAppToken(t.Context())
	in, _, _, err := l.e.srv.inputNow(t.Context(), nil, l.e.now())
	if err != nil || in.Stale {
		t.Fatalf("stale=%t demand=%v err=%v", in.Stale, in.Demand, err)
	}
	return in
}

// timedPower sees each start and stop right before it is sent.
type timedPower struct {
	*fakePower
	sending func(stop bool, look func() bool) bool
}

func (p timedPower) StartOnce(ctx context.Context, id, request string, look func() bool) azureStop {
	return p.fakePower.StartOnce(ctx, id, request, func() bool { return p.sending(false, look) })
}

func (p timedPower) DeallocateOnce(ctx context.Context, id, request string, look func() bool) azureStop {
	return p.fakePower.DeallocateOnce(ctx, id, request, func() bool { return p.sending(true, look) })
}

// A start holds sendMu from its last read of the costs to its row, a stop from
// its last read of the open rows. What waits behind them is only delayed: if
// GitHub's answer gets too old meanwhile, it is read again and the old one sends
// nothing. All have read GitHub before the first one gets the lock. With -v it
// says how long the waits really are; the clock of the fixture makes them long.
func TestSendLockContention(t *testing.T) {
	for _, tc := range []struct {
		starts int
		held   time.Duration // for each row, by the fixture's clock
		again  bool          // some answers get too old
	}{{1, 0, false}, {2, 0, false}, {8, 0, false}, {2, time.Second, false}, {8, time.Second, true}} {
		t.Run(strconv.Itoa(tc.starts)+" starts, held "+tc.held.String(), func(t *testing.T) {
			l, rows := contended(t, tc.starts)
			var mu sync.Mutex
			checks, late := 0, 0
			var at []time.Time     // really: when all had read GitHub, then each row
			var released time.Time // the first of these by the fixture's clock
			first, all := make(chan struct{}), make(chan struct{})
			wait := func(c chan struct{}) {
				select {
				case <-c:
				case <-time.After(20 * time.Second):
					t.Error("not all of them came to the lock")
				}
			}
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					l.e.advance(tc.held)
					mu.Lock()
					defer mu.Unlock()
					at = append(at, time.Now())
					return
				}
				mu.Lock()
				checks++
				n := checks
				switch n {
				case 1:
					close(first)
				case len(rows):
					at, released = append(at, time.Now()), l.e.now()
					close(all)
				}
				mu.Unlock()
				if n <= len(rows) {
					wait(all)
				}
			}
			power := timedPower{l.az, func(stop bool, look func() bool) bool {
				// Not the clock after look: another one may have moved it since.
				checked := l.e.now()
				ok := look()
				if ok && stop { // it waited for the lock in there, and then wrote its row
					checked = rows[tc.starts].SentAt.Add(tc.held)
				}
				mu.Lock()
				defer mu.Unlock()
				if ok && checked.Sub(released) > scalerSendAge {
					late++ // only with a second answer, so after a second check
					if late > checks-len(rows) {
						t.Error("one is sent on an answer that is too old")
					}
				}
				return ok
			}}
			l.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) { return power, nil }
			l.e.srv.scaler.power = nil

			why := make([]scaler.Refusal, len(rows))
			var wg sync.WaitGroup
			send := func(i int) { wg.Go(func() { why[i] = l.e.srv.sendAction(t.Context(), &rows[i], rows[i].At) }) }
			send(tc.starts) // the stop: its reads have a real time limit, so they get no company
			wait(first)
			for i := range tc.starts {
				send(i)
			}
			wg.Wait()

			var sent []string
			for i, w := range why {
				call := "start " + strconv.Itoa(i+1)
				if i == tc.starts {
					call = "deallocate " + strconv.Itoa(i+1)
				}
				switch {
				case w.Reason == "":
					sent = append(sent, call)
				case !tc.again || w.Reason != refusedGitHub || w.Detail != "slow":
					t.Errorf("%s: %+v", call, w)
				}
			}
			slices.Sort(sent)
			l.wantSent(sent...)
			if again := checks > len(rows); again != tc.again || !again && len(at) != len(rows)+1 {
				t.Errorf("%d checks and %d rows for %d", checks, len(at)-1, len(rows))
			}
			if t.Failed() {
				return
			}
			longest := time.Duration(0)
			for i := range at[1:] {
				longest = max(longest, at[i+1].Sub(at[i]))
			}
			t.Logf("%d of %d sent, %d checks; the longest time from one row to the next %v (with handing over the lock), all of them %v",
				len(sent), len(rows), checks, longest.Round(100*time.Microsecond), at[len(at)-1].Sub(at[0]).Round(100*time.Microsecond))
		})
	}
}
