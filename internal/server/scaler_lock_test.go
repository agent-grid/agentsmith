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
		for h := vmcost.DayStart(now); h.Before(now.Add(-3 * time.Hour)); h = h.Add(time.Hour) {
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

// timedPower notes when each start is about to be sent.
type timedPower struct {
	*fakePower
	sending func(send func() bool) bool
}

func (p timedPower) StartOnce(ctx context.Context, id, request string, look func() bool) azureStop {
	return p.fakePower.StartOnce(ctx, id, request, func() bool { return p.sending(look) })
}

// A start holds sendMu from its last read of the costs to its row. What waits
// behind it is only delayed: if GitHub's answer gets too old meanwhile, it is
// read again and the old one starts nothing. With -v it says how long the waits
// really are; the clock of the fixture makes them long.
func TestSendLockContention(t *testing.T) {
	for _, tc := range []struct {
		starts int
		held   time.Duration // for each row, by the fixture's clock
		again  bool          // some answers get too old
	}{{1, 0, false}, {2, 0, false}, {8, 0, false}, {2, time.Second, false}, {8, time.Second, true}} {
		t.Run(strconv.Itoa(tc.starts)+" starts, held "+tc.held.String(), func(t *testing.T) {
			l, rows := contended(t, tc.starts)
			var mu sync.Mutex
			var asked, written []time.Time // really
			var read time.Time             // by the fixture's clock
			reads := 0
			l.hub(func() {
				l.gh.during = func() {
					mu.Lock()
					defer mu.Unlock()
					reads, read = reads+1, l.e.now()
				}
			})
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					l.e.advance(tc.held)
				}
				mu.Lock()
				defer mu.Unlock()
				if inside {
					written = append(written, time.Now())
				} else {
					asked = append(asked, time.Now())
				}
			}
			power := timedPower{l.az, func(look func() bool) bool {
				mu.Lock()
				age := l.e.now().Sub(read) // at least: its own answer is no newer
				mu.Unlock()
				ok := look()
				if ok && age > scalerSendAge {
					t.Errorf("a start is sent on an answer that is %v old", age)
				}
				return ok
			}}
			l.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) { return power, nil }
			l.e.srv.scaler.power = nil

			why := make([]scaler.Refusal, len(rows))
			var wg sync.WaitGroup
			for i := range rows {
				wg.Go(func() { why[i] = l.e.srv.sendAction(t.Context(), &rows[i], rows[i].At) })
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
			if again := len(asked) > len(rows); again != tc.again || !again && len(written) != len(rows) {
				t.Errorf("%d checks and %d rows for %d", len(asked), len(written), len(rows))
			}
			t.Logf("%d of %d sent, %d checks, %d reads of the runners; from the first check to the last row %v",
				len(sent), len(rows), len(asked), reads, written[len(written)-1].Sub(asked[0]).Round(100*time.Microsecond))
		})
	}
}
