//go:build !windows

package server

import (
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

// Begin the allocation at half past the hour. Both machines had a
// complete off record, and neither is reporting when we start.
func chargingMachine(t *testing.T, confirmed bool) *liveFixture {
	t.Helper()
	l := waiting(t)
	// The fixture minute advances the clock by 61 seconds.
	now := l.e.now()
	l.e.advance(now.Truncate(time.Hour).Add(30*time.Minute - 61*time.Second).Sub(now))
	l.inventory()
	l.prices(1, 1)
	l.limit(1.50)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = 1 })
	// Equal prices tie on random machine ids. Keep the alternative
	// out of the first decision only, without changing either price.
	l.hub(func() { l.labels[1] = append(slices.Clone(sizeS), "keep-off") })
	l.exec("INSERT OR REPLACE INTO machine_tracks (machine_id, through, state) SELECT id, ?, ? FROM machines", l.e.now().Unix(), vmcost.Off)
	l.az.set(func() {
		l.az.operation, l.az.state = "private-ref", azureOperationFailed
		if confirmed {
			l.az.state = azureOperationSucceeded
		}
	})
	l.scalerFixture.minute()
	l.e.srv.Wait()
	l.wantSent("start 1")
	l.hub(func() { l.labels[1] = sizeS })
	l.az.power(0, vmStopped)
	l.look()
	if confirmed {
		l.look()
	}
	a := l.auto()[0]
	if a.EndedAt != nil || (a.ConfirmedAt != nil) != confirmed {
		t.Fatalf("unexpected start state %+v", a)
	}
	return l
}

func allocatedStart(t *testing.T, confirmed bool) *liveFixture {
	t.Helper()
	l := chargingMachine(t, confirmed)
	l.e.advance(45 * time.Minute)
	l.sync()
	return l
}

func chargeInput(t *testing.T, l *liveFixture, srv *Server) scaler.Input {
	t.Helper()
	// The token loop is absent on restart and across fixture clock jumps.
	srv.renewAppToken(t.Context())
	if _, ok, err := srv.scalerCredential(t.Context()); !ok || err != nil {
		t.Fatalf("missing test App token: %v", err)
	}
	in, _, _, err := srv.inputNow(t.Context(), nil, l.e.now())
	if err != nil || in.Stale || len(in.Demand) != 1 {
		t.Fatalf("could not read the waiting job: stale=%t demand=%v err=%v", in.Stale, in.Demand, err)
	}
	return in
}

func wantChargeLimit(t *testing.T, l *liveFixture, srv *Server, measured float64) {
	t.Helper()
	in := chargeInput(t, l, srv)
	if in.Spend.USD != measured || len(in.Spend.NotRecorded) != 0 {
		t.Fatalf("unexpected measured cost or missing hours: %+v", in.Spend)
	}
	d := scaler.Decide(in)
	if d.On != 0 || len(d.Actions) != 0 || !slices.ContainsFunc(d.Refusals, func(r scaler.Refusal) bool { return r.Reason == scaler.MaxUSD }) {
		t.Errorf("want the free slot but a $1.50 refusal, got on=%d actions=%v refusals=%v", d.On, d.Actions, d.Refusals)
	}
	req := in.Demand[0].Requires
	if got := scaler.Recheck(in, l.id[1], false, req); got.Reason != scaler.MaxUSD {
		t.Errorf("last check lost the 45-minute charge: %+v", got)
	}
	in.Settings.MaxUSDPerDay = 1.75
	if fit := scaler.Decide(in); len(fit.Actions) != 1 || fit.Actions[0].Stop {
		t.Errorf("the exact $1.75 must fit at planning: %+v", fit.Refusals)
	}
	if got := scaler.Recheck(in, l.id[1], false, req); got.Reason != "" {
		t.Errorf("the exact $1.75 must fit: %+v", got)
	}
	l.wantSent("start 1")
}

func TestStartChargeLimit(t *testing.T) {
	l := allocatedStart(t, false)
	l.az.power(0, vmDeallocated)
	l.look()
	wantChargeLimit(t, l, l.e.srv, 0)
	if got := l.powers(); len(got) != 0 {
		t.Fatal("invented a power event", got)
	}
	l.limit(1.75)
	l.minute()
	l.wantSent("start 1", "start 2")
}

func TestStartChargeManual(t *testing.T) {
	l := allocatedStart(t, false)
	r, err := l.e.st.ReadHandsOff(t.Context())
	if err != nil || len(r.Starts) != 1 {
		t.Fatal(r.Starts, err)
	}
	l.az.power(0, vmDeallocated)
	if err := settleStart(t.Context(), l.e.st, l.az, r.Starts[0].RequestID, l.e.now(), true); err != nil {
		t.Fatal(err)
	}
	wantChargeLimit(t, l, l.e.srv, 0)
}

func TestStartChargeSilent(t *testing.T) {
	l := allocatedStart(t, true)
	l.az.power(0, vmDeallocated)
	l.look()
	// Both power events are saved but no guest sample or roll has
	// accounted for the interval yet.
	if got := l.powers(); !slices.Equal(got, []string{"on 1", "off 1"}) {
		t.Fatal(got)
	}
	wantChargeLimit(t, l, l.e.srv, 0)
}

func TestStartChargeRecheck(t *testing.T) {
	l := allocatedStart(t, false)
	before := chargeInput(t, l, l.e.srv)
	if !slices.Contains(before.Spend.NotRecorded, l.id[0]) || scaler.Decide(before).On != 1 {
		t.Fatal("pending request lost its bound or slot")
	}
	l.az.power(0, vmDeallocated)
	l.look()
	wantChargeLimit(t, l, l.restart(), 0)
	// Now outside the failed-start pause and the list of recent failures.
	l.e.advance(2 * time.Hour)
	l.sync()
	wantChargeLimit(t, l, l.e.srv, 0)
	midnight := vmcost.DayStart(l.e.now(), time.UTC).Add(24 * time.Hour)
	l.e.advance(midnight.Sub(l.e.now()))
	l.sync()
	after := chargeInput(t, l, l.e.srv)
	if d := scaler.Decide(after); len(d.Actions) != 1 || d.Actions[0].Stop {
		t.Fatalf("first decision of the next day: %+v", d)
	}
	if r := scaler.Recheck(after, l.id[1], false, after.Demand[0].Requires); r.Reason != "" {
		t.Fatalf("midnight recheck: %+v", r)
	}
}

// Close the first request after GitHub has answered for the next start
// but before that start gets its turn to commit. Use the real send path.
func TestStartChargeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		limit    float64
		midnight bool
		want     string
	}{
		{"below", 1.50, false, scaler.MaxUSD},
		{"exact", 1.75, false, ""},
		{"midnight", 1, true, scaler.MaxUSD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := allocatedStart(t, false)
			if tc.midnight {
				next := vmcost.DayStart(l.e.now(), time.UTC).Add(24 * time.Hour)
				l.e.advance(next.Sub(l.e.now()))
				l.sync()
			}
			l.limit(tc.limit)
			srv := l.e.srv
			in := chargeInput(t, l, srv)
			if !slices.Contains(in.Spend.NotRecorded, l.id[0]) {
				t.Fatal("first request must still be open")
			}
			crossed := false
			srv.scaler.checking = func(locked bool) {
				if locked || crossed {
					return
				}
				crossed = true
				if tc.midnight {
					// Still within the five-second dispatch window, but
					// three seconds now count against the new day.
					l.e.advance(3 * time.Second)
				}
				l.az.power(0, vmDeallocated)
				l.look()
				if l.auto()[0].EndedAt == nil {
					t.Fatal("first request never closed")
				}
			}
			jobs := []string{in.Demand[0].ID}
			row := api.ScalerAction{At: l.e.now(), MachineID: l.id[1], Kind: api.ScalerAuto,
				Action: "start", Demand: jobs, Takes: jobs, Requires: in.Demand[0].Requires}
			got := srv.sendAction(t.Context(), &row, row.At)
			if !crossed || got.Reason != tc.want {
				t.Fatalf("dispatch after closure: crossed=%t, got %+v, want %q", crossed, got, tc.want)
			}
			if tc.want == "" {
				l.wantSent("start 1", "start 2")
			} else {
				l.wantSent("start 1")
			}
		})
	}
}

// None of these started a machine. A request that was refused counts until the
// machine is seen off, and no longer; the other two count nothing. Nor does any
// look like a charge without a machine.
func TestStartChargeNothingStarted(t *testing.T) {
	for _, tc := range []struct {
		name, ended string
		rows        int
		charged     int64
		before      func(*liveFixture)
		after       func(*liveFixture)
	}{
		{"refused at once", scaler.EndFailed, 1, 20, func(l *liveFixture) {
			l.az.set(func() { l.az.fail["start"] = &azureError{Code: azureForbidden, Definite: true} })
		}, func(l *liveFixture) { l.az.set(func() { delete(l.az.fail, "start") }) }},
		{"check expired", "dropped", 1, 0, func(l *liveFixture) {
			l.e.srv.scaler.written = func() { l.e.advance(scalerSendAge + time.Second) }
		}, func(l *liveFixture) { l.e.srv.scaler.written = nil }},
		{"dry run", "", 0, 0, func(l *liveFixture) { l.live(false, false) }, func(*liveFixture) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := waiting(t)
			l.inventory()
			l.prices(1, 2) // the cheaper one is chosen
			l.exec("INSERT OR REPLACE INTO machine_tracks (machine_id, through, state) SELECT id, ?, ? FROM machines", l.e.now().Unix(), vmcost.Off)
			tc.before(l)
			l.scalerFixture.minute()
			l.e.srv.Wait()
			tc.after(l)
			for range 3 { // look, and let time pass that could be charged
				l.e.advance(20 * time.Second)
				l.look()
			}
			rows := l.auto()
			if len(rows) != tc.rows || tc.rows == 1 && rows[0].Ended != tc.ended {
				t.Fatalf("rows %+v", rows)
			}
			l.sync()
			in := chargeInput(t, l, l.e.srv)
			if got := in.Spend.StartSeconds; got[l.id[0]] != tc.charged || got[l.id[1]] != 0 || len(got) > 1 {
				t.Errorf("charged %v, want %d s", got, tc.charged)
			}
			if in.Spend.USD != 0 || len(in.Spend.NotRecorded)+len(in.Spend.NoPrice) != 0 || in.Spend.Failed {
				t.Errorf("cost %+v", in.Spend)
			}
			if got := scaler.Recheck(in, l.id[1], false, in.Demand[0].Requires); got.Reason != "" {
				t.Errorf("the other machine can't start: %+v", got)
			}
		})
	}
}

// A confirmed start runs from half past the hour to quarter past
// the next. The cost must not change as the roll catches up.
func TestStartChargeRolled(t *testing.T) {
	for _, guest := range []bool{false, true} {
		t.Run(map[bool]string{false: "silent", true: "guest"}[guest], func(t *testing.T) {
			l := chargingMachine(t, true)
			roll := func() {
				t.Helper()
				if err := l.e.st.RollMachineHours(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			measured := 0.0
			if guest {
				// A sample accounts for the first quarter hour before
				// the remainder becomes known from the off observation.
				l.e.advance(15 * time.Minute)
				now := l.e.now()
				if _, err := l.e.st.ApplyHeartbeat(t.Context(), l.id[0], now, api.Heartbeat{
					SentAt: now, Host: testHost(buildN(0)), Samples: []api.Sample{{T: now}},
				}); err != nil {
					t.Fatal(err)
				}
				roll()
				measured = 0.25
				l.e.advance(30 * time.Minute)
			} else {
				l.e.advance(45 * time.Minute)
			}
			l.az.power(0, vmDeallocated)
			l.look()
			l.sync()
			wantChargeLimit(t, l, l.e.srv, measured)
			roll()
			l.e.advance(45 * time.Minute)
			l.sync()
			wantChargeLimit(t, l, l.restart(), 0.75)
		})
	}
}
