package burst

import (
	"math"
	"testing"
	"time"
)

// Each rule of the guard, and each limit exactly at its value.
func TestGuard(t *testing.T) {
	const day = 24 * time.Hour
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	// vm ran from start ago to end ago; end 0 is still there.
	vm := func(start, end time.Duration, usd float64) Row {
		r := Row{State: Busy, CreatingAt: ago(start), USDPerHour: usd}
		if end > 0 {
			r.State, r.DeletedAt = Deleted, ago(end)
		}
		return r
	}
	rows := func(n int, r Row) (out []Row) {
		for range n {
			out = append(out, r)
		}
		return out
	}
	failed := func(judged time.Duration) Row {
		return Row{Outcome: OutcomeFailed, CreatedAt: ago(judged + time.Minute), JudgedAt: ago(judged)}
	}
	for _, tc := range []struct {
		name string
		edit func(*standing)
		want string
	}{
		{"nothing in the way", func(*standing) {}, ""},
		{"paused", func(s *standing) { s.control.paused = true }, HeldPaused},
		{"off", func(s *standing) { s.control.On = false }, HeldOff},
		{"an ended VM is not judged", func(s *standing) { s.unjudged = true }, HeldBackoff},
		{"one second before the wait ends", func(s *standing) { s.judged = []Row{failed(10*time.Minute - time.Second)} }, HeldBackoff},
		{"the wait ends", func(s *standing) { s.judged = []Row{failed(10 * time.Minute)} }, ""},

		{"hours at the cap", func(s *standing) { s.rows = []Row{vm(6*time.Hour, 0, 0), vm(5*time.Hour, time.Hour, 0)} }, HeldHoursCap},
		{"hours one second below", func(s *standing) { s.rows = []Row{vm(6*time.Hour-time.Second, 0, 0), vm(5*time.Hour, time.Hour, 0)} }, ""},
		{"stuck in deleting still counts", func(s *standing) {
			s.rows = []Row{vm(10*time.Hour, 0, 0)}
			s.rows[0].State = Deleting
		}, HeldHoursCap},
		{"only the part in the last 24 hours", func(s *standing) { s.rows = []Row{vm(40*time.Hour, 14*time.Hour+time.Second, 0)} }, ""},
		{"that part is at the cap", func(s *standing) { s.rows = []Row{vm(40*time.Hour, 14*time.Hour, 0)} }, HeldHoursCap},
		{"no hours allowed", func(s *standing) { s.control.MaxVMHoursPerDay = 0 }, HeldHoursCap},
		{"hours not a number", func(s *standing) { s.control.MaxVMHoursPerDay = math.NaN() }, HeldHoursCap},

		{"dollars at the cap, each at its price", func(s *standing) { s.rows = []Row{vm(2*time.Hour, 0, 1), vm(3*time.Hour, time.Hour, 1.5)} }, HeldSpendCap},
		{"dollars below", func(s *standing) { s.rows = []Row{vm(2*time.Hour, 0, 1), vm(3*time.Hour, time.Hour, 1.49)} }, ""},
		{"dollars not a number", func(s *standing) { s.control.MaxUSDPerDay = math.NaN() }, HeldSpendCap},
		{"a negative cap", func(s *standing) { s.control.MaxUSDPerDay = -1 }, HeldSpendCap},
		{"no dollars allowed", func(s *standing) { s.control.MaxUSDPerDay = 0 }, HeldSpendCap},

		{"one below max_vms", func(s *standing) { s.rows = rows(3, Row{State: Booting}) }, ""},
		{"max_vms", func(s *standing) { s.rows = rows(4, Row{State: Deleting}) }, HeldMaxVMs},
		{"deleted ones do not count", func(s *standing) { s.rows = append(rows(3, Row{State: Planned}), rows(9, Row{State: Deleted})...) }, ""},
		{"49 of 50 whatever the settings say", func(s *standing) { s.control.MaxVMs, s.rows = 1000, rows(49, Row{State: Planned}) }, ""},
		{"50 whatever the settings say", func(s *standing) { s.control.MaxVMs, s.rows = 1000, rows(50, Row{State: Planned}) }, HeldMaxVMs},

		{"one was started", func(s *standing) { s.started = 1 }, ""},
		{"two were started", func(s *standing) { s.started = 2 }, HeldRamp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := standing{now: now, control: control{Control: Control{On: true, MaxVMs: 4, MaxVMHoursPerDay: 10, MaxUSDPerDay: 5}}}
			tc.edit(&s)
			if got := guard(s); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	// All apply at once: each is the reason once those before it are gone.
	s := standing{now: now, unjudged: true, started: 2, rows: []Row{vm(day, 0, 1)}, control: control{paused: true}}
	for _, step := range []struct {
		want string
		fix  func()
	}{
		{HeldPaused, func() { s.control.paused = false }},
		{HeldOff, func() { s.control.On = true }},
		{HeldBackoff, func() { s.unjudged = false }},
		{HeldHoursCap, func() { s.control.MaxVMHoursPerDay = 100 }},
		{HeldSpendCap, func() { s.control.MaxUSDPerDay = 100 }},
		{HeldMaxVMs, func() { s.control.MaxVMs = 2 }},
		{HeldRamp, func() { s.started = 0 }},
		{"", func() {}},
	} {
		if got := guard(s); got != step.want {
			t.Fatalf("got %q, want %q", got, step.want)
		}
		step.fix()
	}
}

// The 24 hours: exactly that old is outside, one second less is inside.
func TestUsedWindow(t *testing.T) {
	for end, want := range map[time.Duration]float64{24 * time.Hour: 0, 24*time.Hour - time.Second: 1. / 3600} {
		h, usd := used([]Row{{State: Deleted, CreatingAt: now.Add(-30 * time.Hour), DeletedAt: now.Add(-end), USDPerHour: 2}}, now)
		if math.Abs(h-want) > 1e-9 || math.Abs(usd-2*want) > 1e-9 {
			t.Errorf("deleted %v ago: %v hours, %v dollars", end, h, usd)
		}
	}
	if h, _ := used([]Row{{State: Planned, CreatedAt: now.Add(-time.Hour)}}, now); h != 0 {
		t.Errorf("a planned VM counts %v hours", h)
	}
}

func TestOutcome(t *testing.T) {
	online := func(r *Row) { r.FreeSince = now }
	answered := func(r *Row) { r.AnsweredAt = now }
	for _, tc := range []struct {
		name           string
		reason         string
		edit           func(*Row)
		named, overdue bool
		want           Outcome
	}{
		{"seen busy", EndDone, func(r *Row) { r.RanJob = true }, false, true, OutcomeRan},
		{"a synced job names it", EndRunnerGone, nil, true, true, OutcomeRan},
		{"seen busy, then Delete all", EndDeleteAll, func(r *Row) { r.RanJob = true }, false, false, OutcomeRan},

		{"Delete all", EndDeleteAll, answered, false, true, OutcomeNone},
		{"turned off or paused", EndCancelled, nil, false, true, OutcomeNone},
		{"the server restarted", EndRestart, nil, false, true, OutcomeNone},

		{"registration not answered", EndRegisterFailed, nil, false, true, OutcomeDelay},
		{"registration took too long", EndRegisterTimeout, nil, false, true, OutcomeDelay},
		{"create not answered", EndCreateTimeout, nil, false, true, OutcomeDelay},
		{"no token could be had", endCloud + CloudUnavailable, answered, false, true, OutcomeDelay},
		{"end time before any answer", EndExpired, nil, false, true, OutcomeDelay},

		{"never came online", EndBootTimeout, answered, false, false, OutcomeFailed},
		{"provisioning failed", EndProvisionFailed, answered, false, false, OutcomeFailed},
		{"the cloud refused it", endCloud + CloudRefused, answered, false, false, OutcomeFailed},
		{"the cloud's quota", endCloud + CloudQuota, answered, false, false, OutcomeFailed},
		{"the cloud's rate limit", endCloud + CloudRateLimited, answered, false, false, OutcomeFailed},
		{"GitHub refused it", EndRegisterRefused, nil, false, false, OutcomeFailed},
		{"runner gone, never online", EndRunnerGone, answered, false, false, OutcomeFailed},
		{"VM gone, never online", EndVMGone, answered, false, false, OutcomeFailed},
		{"end time, never online", EndExpired, answered, false, false, OutcomeFailed},

		{"online, no job, one overdue", EndIdle, online, false, true, OutcomeFailed},
		{"online, no job, none overdue", EndIdle, online, false, false, OutcomeNone},
		{"online, runner removed, none overdue", EndRunnerGone, online, false, false, OutcomeNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Row{State: Deleted, EndReason: tc.reason}
			if tc.edit != nil {
				tc.edit(&r)
			}
			if got := outcomeOf(r, tc.named, tc.overdue); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBackoff(t *testing.T) {
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	r := func(o Outcome, created, judged int) Row {
		return Row{Outcome: o, CreatedAt: at(created), JudgedAt: at(judged)}
	}
	const f, d, n, ran = OutcomeFailed, OutcomeDelay, OutcomeNone, OutcomeRan
	for _, tc := range []struct {
		name     string
		rows     []Row
		failures int
		until    int // minutes; 0 is no wait
	}{
		{"none", nil, 0, 0},
		{"one failure waits 10 minutes", []Row{r(f, 0, 5)}, 1, 15},
		{"a second in a row waits 20", []Row{r(f, 0, 5), r(f, 16, 20)}, 2, 40},
		{"a third", []Row{r(f, 0, 5), r(f, 16, 20), r(f, 41, 45)}, 3, 65},
		{"any order", []Row{r(f, 41, 45), r(f, 0, 5), r(f, 16, 20)}, 3, 65},
		{"three that started together are one", []Row{r(f, 0, 5), r(f, 1, 5), r(f, 2, 9)}, 1, 19},
		{"one made in the second of the judgement is part of it", []Row{r(f, 0, 5), r(f, 5, 9)}, 1, 19},
		{"one made after the first was judged is a second", []Row{r(f, 0, 5), r(f, 1, 30), r(f, 16, 31)}, 2, 51},
		{"a job in between", []Row{r(f, 0, 5), r(ran, 0, 6), r(f, 16, 20)}, 1, 30},
		{"a job ends the count, not the wait", []Row{r(f, 0, 5), r(ran, 0, 6)}, 0, 15},
		{"a job judged with a failure does not hide it", []Row{r(f, 0, 5), r(ran, 0, 5)}, 1, 15},
		{"an unclear end waits, and the count stays", []Row{r(f, 0, 5), r(d, 16, 30)}, 1, 40},
		{"an unclear end alone", []Row{r(d, 0, 5)}, 0, 15},
		{"an end that says nothing", []Row{r(f, 0, 5), r(n, 16, 30), r(f, 31, 35)}, 2, 55},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failures, until := backoff(tc.rows)
			want := time.Time{}
			if tc.until > 0 {
				want = at(tc.until)
			}
			if failures != tc.failures || !until.Equal(want) {
				t.Errorf("%d failures, until %v; want %d, %v", failures, until, tc.failures, want)
			}
		})
	}
}

func TestPoolKey(t *testing.T) {
	p := Pool{"acme", "ci", []string{"linux", "big"}}
	for name, other := range map[string]Pool{
		"label order": {"acme", "ci", []string{"big", "linux"}},
		"case":        {"Acme", "CI", []string{"Linux", "BIG"}},
	} {
		if p.Key() != other.Key() {
			t.Errorf("%s makes another pool", name)
		}
	}
	for name, other := range map[string]Pool{
		"organization":     {"other", "ci", []string{"linux", "big"}},
		"group":            {"acme", "ci2", []string{"linux", "big"}},
		"a label more":     {"acme", "ci", []string{"linux", "big", "x"}},
		"a corrected one":  {"acme", "ci", []string{"linux", "bigger"}},
		"a joined label":   {"acme", "ci", []string{"linux,big"}},
		"a shifted border": {"acme", "ci\",\"big", []string{"linux"}},
	} {
		if p.Key() == other.Key() {
			t.Errorf("%s makes no other pool", name)
		}
	}
	if p.Labels[0] != "linux" {
		t.Error("the labels were sorted in place")
	}
}
