package burst_test

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/store"
)

func want(labels ...string) burst.StartSpec {
	return burst.StartSpec{Org: "acme", Repo: "acme/web", Group: "ci", PoolRepos: []string{"acme/web"}, Labels: labels, Lifetime: 3 * time.Hour, USDPerHour: 0.5}
}

// big and small are two pools.
var big, small = want("linux", "big"), want("linux", "small")

var refusedVM = &burst.CloudError{Code: burst.CloudRefused, Definite: true}

// sample is a queue sample taken now, just after a GitHub sync that is newer
// than all that passes did.
func (w *world) sample(specs ...burst.StartSpec) burst.Sample {
	return burst.Sample{At: w.clock, SyncedAt: w.clock.Add(time.Second), Wanted: specs}
}

// evaluate goes on by d, runs a pass and evaluates a new sample.
func (w *world) evaluate(d time.Duration, specs ...burst.StartSpec) burst.Evaluation {
	w.t.Helper()
	w.clock = w.clock.Add(d)
	_ = w.e.Pass(w.t.Context())
	out, _ := w.e.Evaluate(w.t.Context(), w.sample(specs...))
	if out.Skipped {
		w.t.Fatal("the evaluation was skipped")
	}
	return out
}

func (w *world) wantHeld(out burst.Evaluation, started int, reasons ...string) {
	w.t.Helper()
	var got []string
	for _, h := range out.Held {
		got = append(got, h.Reason)
	}
	if len(out.Started) != started || !slices.Equal(got, reasons) {
		w.t.Fatalf("started %d, held %v; want %d, %v", len(out.Started), got, started, reasons)
	}
}

func (w *world) paused() burst.Pause {
	w.t.Helper()
	p, err := w.st.BurstPause(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	return p
}

func (w *world) wantPaused(reason string) {
	w.t.Helper()
	if p := w.paused(); p.Reason != reason || p.Paused() != (reason != "") {
		w.t.Fatalf("pause %+v, want %q", p, reason)
	}
}

// outcomes is every judged VM's outcome, oldest first.
func (w *world) outcomes() string {
	w.t.Helper()
	rows, err := w.st.DB.Query(`SELECT outcome FROM burst_vms WHERE outcome <> '' ORDER BY created_at, id`)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var o string
		if err := rows.Scan(&o); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, o)
	}
	return strings.Join(out, " ")
}

// fail makes one VM of the pool fail and be judged, once its wait is over.
func (w *world) fail(spec burst.StartSpec) {
	w.t.Helper()
	old := w.createErr
	w.createErr = refusedVM
	w.wantHeld(w.evaluate(21*minute, spec), 1)
	w.createErr = old
	w.evaluate(minute)
}

func (w *world) resume() {
	w.t.Helper()
	if err := w.e.Resume(w.t.Context(), "dashboard", ""); err != nil {
		w.t.Fatal(err)
	}
}

// faulty is a ledger whose named calls fail.
type faulty struct {
	*store.Store
	fail map[string]bool
}

func (l faulty) err(name string) error {
	if l.fail[name] {
		return errDown
	}
	return nil
}

func (l faulty) BurstVMsSince(ctx context.Context, since time.Time) ([]burst.Row, error) {
	if err := l.err("rows"); err != nil {
		return nil, err
	}
	return l.Store.BurstVMsSince(ctx, since)
}

func (l faulty) UnjudgedBurstVMs(ctx context.Context) ([]burst.Row, error) {
	if err := l.err("unjudged"); err != nil {
		return nil, err
	}
	return l.Store.UnjudgedBurstVMs(ctx)
}

func (l faulty) JudgedBurstVMs(ctx context.Context, p burst.Pool, after, settled time.Time) ([]burst.Row, error) {
	if err := l.err("judged"); err != nil {
		return nil, err
	}
	return l.Store.JudgedBurstVMs(ctx, p, after, settled)
}

func (l faulty) JudgeBurstVM(ctx context.Context, id string, o burst.Outcome, at time.Time) error {
	if err := l.err("judge"); err != nil {
		return err
	}
	return l.Store.JudgeBurstVM(ctx, id, o, at)
}

func (l faulty) BurstPause(ctx context.Context) (burst.Pause, error) {
	if err := l.err("read pause"); err != nil {
		return burst.Pause{}, err
	}
	return l.Store.BurstPause(ctx)
}

func (l faulty) PauseBurst(ctx context.Context, p burst.Pause) error {
	if err := l.err("pause"); err != nil {
		return err
	}
	return l.Store.PauseBurst(ctx, p)
}

func (l faulty) InsertBurstVM(ctx context.Context, r burst.Row) error {
	if err := l.err("insert"); err != nil {
		return err
	}
	return l.Store.InsertBurstVM(ctx, r)
}

func (w *world) breakLedger(calls ...string) faulty {
	l := faulty{w.st, map[string]bool{}}
	for _, c := range calls {
		l.fail[c] = true
	}
	w.e.Ledger = l
	return l
}

// Each reason to hold a VM back, through the ledger.
func TestEvaluateHolds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*world)
		specs   []burst.StartSpec
		started int
		reasons []string
	}{
		{"nothing wanted", nil, nil, 0, nil},
		{"two start, the rest waits", nil, []burst.StartSpec{big, small, big, small}, 2, []string{"ramp", "ramp"}},
		{"paused", (*world).pause, []burst.StartSpec{big, small}, 0, []string{"paused", "paused"}},
		{"off", func(w *world) { w.ctl.On = false }, []burst.StartSpec{big}, 0, []string{"off"}},
		{"backoff holds one pool only", func(w *world) { w.fail(big) }, []burst.StartSpec{big, small}, 1, []string{"backoff"}},
		{"a VM that just failed", func(w *world) { w.createErr = refusedVM }, []burst.StartSpec{big, big, small}, 2, []string{"backoff"}},
		{"max_vms reached on the way", func(w *world) { w.ctl.MaxVMs = 1 }, []burst.StartSpec{big, small}, 1, []string{"max_vms"}},
		{"hours_cap", func(w *world) { w.evaluate(minute, big); w.ctl.MaxVMHoursPerDay = 1. / 60 }, []burst.StartSpec{small}, 0, []string{"hours_cap"}},
		{"spend_cap", func(w *world) { w.evaluate(minute, big); w.ctl.MaxUSDPerDay = 0.5 / 60 }, []burst.StartSpec{small}, 0, []string{"spend_cap"}},
		{"GitHub's reserve", func(w *world) { w.reserve = true }, []burst.StartSpec{big, small}, 0, []string{"github_reserve", "github_reserve"}},
		{"GitHub's count not known", func(w *world) { w.countErr = errDown }, []burst.StartSpec{big}, 0, []string{"github_reserve"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			if tc.setup != nil {
				tc.setup(w)
			}
			live := len(w.vms)
			out := w.evaluate(minute, tc.specs...)
			w.wantHeld(out, tc.started, tc.reasons...)
			if len(w.vms) < live {
				t.Error("a running VM was touched")
			}
		})
	}
	// The held ones are named in order, and the reserve is asked for once.
	w := newWorld(t)
	w.reserve = true
	n := 0
	w.e.Runners = counting{github{w}, &n}
	if out := w.evaluate(minute, big, small); n != 1 || out.Held[0].Spec.Labels[1] != "big" || out.Held[1].Spec.Labels[1] != "small" {
		t.Errorf("asked %d times, held %+v", n, out.Held)
	}
}

// One organization at the reserve holds its own VMs only.
func TestReserveOfOneOrganization(t *testing.T) {
	w := newWorld(t)
	w.reserve = true
	w.e.Runners = oldOrg{github{w}}
	old := small
	old.Org = "old"
	out := w.evaluate(minute, big, old)
	w.wantHeld(out, 1, "github_reserve")
	if out.Started[0].Org != "old" {
		t.Errorf("started %+v", out.Started)
	}
}

// Without a price the spend cap would not see the VM.
func TestNoVMWithoutAPrice(t *testing.T) {
	for _, usd := range []float64{0, -1, math.NaN()} {
		w := newWorld(t)
		free := big
		free.USDPerHour = usd
		w.wantHeld(w.evaluate(minute, free, small), 1, "no_price")
	}
}

// A clock that was ahead and is set back stops the evaluation, and says so.
func TestEvaluateAfterTheClockWasAhead(t *testing.T) {
	for name, restart := range map[string]bool{"same process": false, "after a restart": true} {
		w := newWorld(t)
		w.wantHeld(w.evaluate(minute, big), 1)
		if restart {
			w.restart()
		}
		w.clock = w.clock.Add(-time.Hour)
		if out, err := w.e.Evaluate(t.Context(), w.sample(small)); !errors.Is(err, burst.ErrClock) || !out.Skipped {
			t.Errorf("%s: %+v, %v", name, out, err)
		}
	}
}

type counting struct {
	github
	n *int
}

func (c counting) MayStart(ctx context.Context, org string) error {
	*c.n++
	return c.github.MayStart(ctx, org)
}

// What can't be read or written starts nothing and is reported.
func TestEvaluateWithoutOneOfItsReads(t *testing.T) {
	for call, reason := range map[string]string{"rows": "unknown", "unjudged": "unknown", "judged": "unknown", "read pause": "paused", "insert": "unknown", "settings": "unknown"} {
		t.Run(call, func(t *testing.T) {
			w := newWorld(t)
			w.breakLedger(call)
			if call == "settings" {
				w.e.Control = func(context.Context) (burst.Control, error) { return burst.Control{On: true}, errDown }
			}
			out, err := w.e.Evaluate(t.Context(), w.sample(big, small))
			w.wantHeld(out, 0, reason, reason)
			if !errors.Is(err, errDown) || len(w.calls) != 0 {
				t.Errorf("error %v, calls %v", err, w.calls)
			}
		})
	}
	// Only the first read of the rows fails: whether this sample was evaluated
	// before a restart is not known, so nothing starts.
	first := newWorld(t)
	first.e.Ledger = &rowsOnce{Store: first.st}
	out, err := first.e.Evaluate(t.Context(), first.sample(big))
	first.wantHeld(out, 0, "unknown")
	if !errors.Is(err, errDown) || len(first.calls) != 0 {
		t.Errorf("error %v, calls %v", err, first.calls)
	}
	// Who asks for a pause that can't be read is told that burst is paused.
	first.breakLedger("read pause")
	if p, err := first.e.PauseState(t.Context()); !p.Paused() || !errors.Is(err, errDown) {
		t.Errorf("%+v, %v", p, err)
	}
	// A pass goes on without the pause.
	w := newWorld(t)
	w.mustStart()
	w.breakLedger("read pause")
	w.runner(true, false)
	if err := w.pass(minute); !errors.Is(err, errDown) {
		t.Errorf("error %v", err)
	}
	w.want(burst.Idle, "")
}

// refuseSweep is a run of the reaper whose credential is refused.
func (w *world) refuseSweep() {
	w.sweepErr = &burst.CloudError{Code: burst.CloudCredential, Definite: true}
	_, _ = w.e.Reap(w.t.Context(), nil)
	w.sweepErr = nil
}

// slowPause holds the first pause to be stored until goOn.
type slowPause struct {
	*store.Store
	held          atomic.Bool
	reached, goOn chan struct{}
}

func (l *slowPause) PauseBurst(ctx context.Context, p burst.Pause) error {
	if !l.held.Swap(true) {
		close(l.reached)
		<-l.goOn
	}
	return l.Store.PauseBurst(ctx, p)
}

// rowsOnce fails the first read of the rows.
type rowsOnce struct {
	*store.Store
	read bool
}

func (l *rowsOnce) BurstVMsSince(ctx context.Context, since time.Time) ([]burst.Row, error) {
	if !l.read {
		l.read = true
		return nil, errDown
	}
	return l.Store.BurstVMsSince(ctx, since)
}

// One evaluation per sample, also after a restart, and one at a time.
func TestEvaluateOncePerSample(t *testing.T) {
	w := newWorld(t)
	s := w.sample(big)
	again := func(name string, s burst.Sample) {
		t.Helper()
		if out, err := w.e.Evaluate(t.Context(), s); err != nil || !out.Skipped || len(w.vms) != 1 {
			t.Fatalf("%s: %+v, %v", name, out, err)
		}
	}
	w.onRegister = func() {
		w.onRegister = nil
		other, err := w.e.Evaluate(t.Context(), burst.Sample{At: w.clock.Add(minute), Wanted: []burst.StartSpec{small}})
		if err != nil || !other.Skipped {
			t.Errorf("two at once: %+v, %v", other, err)
		}
	}
	if out, err := w.e.Evaluate(t.Context(), s); err != nil || len(out.Started) != 1 {
		t.Fatal(out, err)
	}
	again("the same sample", s)
	again("an older one", burst.Sample{At: s.At.Add(-minute), Wanted: s.Wanted})
	w.restart()
	again("the same sample after a restart", s)
	w.wantHeld(w.evaluate(minute, big), 1)

	// Nothing was started: the sample still counts as evaluated.
	w = newWorld(t)
	w.reserve = true
	w.wantHeld(w.evaluate(minute, big), 0, "github_reserve")
	w.reserve = false
	if out, err := w.e.Evaluate(t.Context(), w.sample(big)); err != nil || !out.Skipped {
		t.Errorf("%+v, %v", out, err)
	}
}

// An ended VM is judged once, after a sync that began later than its end.
func TestJudgedAfterANewerSync(t *testing.T) {
	w := newWorld(t)
	w.mustStart()
	id := w.row().RunnerID
	w.mustPass(minute)
	w.jobDone() // a job so short that no pass saw it
	w.mustPass(minute)
	w.want(burst.Deleting, burst.EndRunnerGone)
	end := w.clock
	ran := []burst.RunnerRef{{Org: "Acme", ID: id}}
	try := func(synced time.Time, ran []burst.RunnerRef) burst.Evaluation {
		w.clock = w.clock.Add(minute)
		out, err := w.e.Evaluate(t.Context(), burst.Sample{At: w.clock, SyncedAt: synced, Wanted: []burst.StartSpec{big}, Ran: ran})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, synced := range []time.Time{{}, end.Add(-minute), end, end.Add(999 * time.Millisecond)} {
		w.wantHeld(try(synced, nil), 0, "backoff")
		if w.outcomes() != "" {
			t.Fatalf("judged by a sync of %v", synced)
		}
	}
	w.wantHeld(try(end.Add(time.Second), ran), 1)
	if w.outcomes() != "ran" {
		t.Fatalf("outcome %q", w.outcomes())
	}
	try(w.clock, nil)
	if w.outcomes() != "ran" {
		t.Fatalf("judged again: %q", w.outcomes())
	}
}

// A runner id counts for its own organization only, and a VM that never got
// one is named by no job.
func TestJudgeNamesTheRightRunner(t *testing.T) {
	for name, ref := range map[string]burst.RunnerRef{"another organization": {Org: "other", ID: 101}, "no id": {Org: "acme"}} {
		w := newWorld(t)
		if name == "no id" {
			w.registerErr = burst.ErrRunnerRefused
		} else {
			w.createErr = refusedVM
		}
		w.evaluate(minute, big)
		w.clock = w.clock.Add(minute)
		s := w.sample()
		s.Ran = []burst.RunnerRef{ref}
		if _, err := w.e.Evaluate(t.Context(), s); err != nil || w.outcomes() != "failed" {
			t.Errorf("%s: %q, %v", name, w.outcomes(), err)
		}
	}
}

// Whether a job is overdue counts for the VM's own pool.
func TestJudgeAsksWhetherAJobIsOverdue(t *testing.T) {
	for name, tc := range map[string]struct {
		overdue []burst.Pool
		want    string
	}{
		"its pool, written otherwise": {[]burst.Pool{{Org: "ACME", Group: "CI", Labels: []string{"Big", "linux"}}}, "failed"},
		"another pool":                {[]burst.Pool{{Org: "acme", Group: "ci", Labels: []string{"linux", "small"}}}, "none"},
		"none":                        {nil, "none"},
	} {
		w := newWorld(t)
		w.mustStart()
		w.runner(true, false)
		w.mustPass(minute)
		w.mustPass(11 * minute)
		w.want(burst.Deleting, burst.EndIdle)
		w.clock = w.clock.Add(minute)
		s := w.sample()
		s.Overdue = tc.overdue
		if _, err := w.e.Evaluate(t.Context(), s); err != nil || w.outcomes() != tc.want {
			t.Errorf("%s: %q, %v", name, w.outcomes(), err)
		}
	}
}

// 10 minutes after a failure, 20 after a second, then a pause for all pools.
// Every step holds after a restart.
func TestThreeFailuresPause(t *testing.T) {
	for _, restart := range []bool{false, true} {
		w := newWorld(t)
		again := func() {
			if restart {
				w.restart()
			}
		}
		w.createErr = refusedVM
		w.wantHeld(w.evaluate(minute, big), 1)
		again()
		w.wantHeld(w.evaluate(minute, big), 0, "backoff") // judged now
		again()
		w.wantHeld(w.evaluate(9*minute, big), 0, "backoff")
		again()
		w.wantHeld(w.evaluate(minute, big), 1)
		again()
		w.wantHeld(w.evaluate(minute, big), 0, "backoff")
		again()
		w.wantHeld(w.evaluate(19*minute, big), 0, "backoff")
		again()
		w.wantHeld(w.evaluate(minute, big), 1)
		w.wantPaused("")
		again()
		w.createErr = nil
		w.wantHeld(w.evaluate(minute, big, small), 0, "paused", "paused")
		p := w.paused()
		if p.Reason != burst.PauseFailures || !p.At.Equal(w.clock) || p.Pool == nil || p.Pool.Key() != (burst.Pool{Org: "acme", Group: "ci", Labels: big.Labels}).Key() {
			t.Fatalf("pause %+v", p)
		}
		again()
		w.wantHeld(w.evaluate(24*time.Hour, small), 0, "paused")
	}
}

// Two failures of one pool and one of another are no three in a row.
func TestFailuresArePerPool(t *testing.T) {
	w := newWorld(t)
	w.fail(big)
	w.fail(big)
	w.fail(small)
	w.wantPaused("")
	w.fail(big)
	w.wantPaused(burst.PauseFailures)
}

// A pool reaches its third failure while others of it still start. They run
// on, and those that fail too are part of it.
func TestThirdFailureWithOthersBooting(t *testing.T) {
	w := newWorld(t)
	w.fail(big)
	w.fail(big)
	w.wantHeld(w.evaluate(21*minute, big, big), 2)
	first := w.firstLive()
	w.vms[first] = burst.VM{Name: first, State: burst.VMFailed}
	w.evaluate(minute)
	w.evaluate(minute)
	w.wantPaused(burst.PauseFailures)
	at := w.paused().At
	if len(w.vms) != 1 {
		t.Fatalf("VMs %v", w.vms)
	}
	w.evaluate(11 * minute) // the other never comes online
	w.evaluate(minute)
	if w.outcomes() != "failed failed failed failed" || !w.paused().At.Equal(at) {
		t.Fatalf("%q, %+v", w.outcomes(), w.paused())
	}
	w.resume()
	w.wantHeld(w.evaluate(minute, big), 1)
}

func (w *world) firstLive() string {
	rows, err := w.st.LiveBurstVMs(w.t.Context())
	if err != nil || len(rows) == 0 {
		w.t.Fatal(rows, err)
	}
	return rows[0].Name
}

// A job, or an end nobody can explain, does not add up to a pause.
func TestWhatBreaksARowOfFailures(t *testing.T) {
	w := newWorld(t)
	w.fail(big)
	w.fail(big)
	w.wantHeld(w.evaluate(21*minute, big), 1)
	w.runner(true, true)
	w.mustPass(minute)
	w.jobDone()
	w.mustPass(minute)
	w.evaluate(minute)
	w.fail(big)
	w.fail(big)
	w.wantPaused("")

	w.registerErr = errDown // no definite answer
	w.wantHeld(w.evaluate(21*minute, big), 1)
	w.registerErr = nil
	w.wantHeld(w.evaluate(minute, big), 0, "backoff")
	w.wantHeld(w.evaluate(9*minute, big), 0, "backoff")
	w.wantPaused("")
	w.fail(big)
	w.wantPaused(burst.PauseFailures)
	if got := w.outcomes(); got != "failed failed ran failed failed delay failed" {
		t.Error(got)
	}
}

// A job of the pool ends the count of failures. The wait that has begun goes
// on, though the job was judged after the failure.
func TestAJobDoesNotEndAWait(t *testing.T) {
	w := newWorld(t)
	w.wantHeld(w.evaluate(minute, big), 1)
	w.createErr = refusedVM
	w.wantHeld(w.evaluate(minute, big), 1)
	w.createErr = nil
	w.wantHeld(w.evaluate(minute, big), 0, "backoff") // the failure is judged
	w.runner(true, true)
	w.mustPass(minute)
	w.jobDone()
	w.wantHeld(w.evaluate(minute, big), 0, "backoff") // the job is
	if got := w.outcomes(); got != "ran failed" {
		t.Fatal(got)
	}
	w.wantHeld(w.evaluate(7*minute, big), 0, "backoff")
	w.wantHeld(w.evaluate(minute, big), 1)
}

// listCloud and listGitHub are clients whose lists fail with an error of their own.
type listCloud struct {
	cloud
	err error
}

func (c listCloud) List(context.Context) ([]burst.VM, error) { return nil, c.err }

type listGitHub struct {
	github
	err error
}

func (g listGitHub) List(context.Context, string) ([]burst.Runner, error) { return nil, g.err }

// What pauses at once, for every call, and what does not. A busy VM goes on.
func TestPauseCauses(t *testing.T) {
	credential := &burst.CloudError{Code: burst.CloudCredential, Definite: true}
	quota := &burst.CloudError{Code: burst.CloudQuota, Definite: true}
	token := errors.Join(burst.ErrRunnerRefused, burst.ErrRunnerCredential)
	forbidden := errors.Join(burst.ErrRunnerRefused, burst.ErrRunnerForbidden)
	evaluate := func(w *world) { w.evaluate(minute, big) }
	pass := func(w *world) { _ = w.pass(minute) }
	reap := func(w *world) { _, _ = w.e.Reap(w.t.Context(), []string{"acme"}) }
	stray := func(w *world) { // for the reaper
		name := burst.VMName("0123456789", burst.NewRowID())
		w.vms[name] = burst.VM{Name: name}
		w.runners[1] = burst.Runner{ID: 1, Name: name}
	}
	for _, tc := range []struct {
		name  string
		setup func(*world)
		do    func(*world)
		want  string
	}{
		{"quota, create", func(w *world) { w.createErr = quota }, evaluate, burst.PauseQuota},
		{"quota, not on a create", func(w *world) { w.getVMErr, w.hideVMs = quota, true }, pass, ""},
		{"credential, create", func(w *world) { w.createErr = credential }, evaluate, burst.PauseCredential},
		{"credential, VM list", func(w *world) { w.e.Cloud = listCloud{cloud{w}, credential} }, pass, burst.PauseCredential},
		{"credential, VM read", func(w *world) { w.getVMErr, w.hideVMs = credential, true }, pass, burst.PauseCredential},
		{"credential, VM delete", func(w *world) { stray(w); w.deleteErr = credential }, reap, burst.PauseCredential},
		{"credential, sweep", func(w *world) { w.sweepErr = credential }, reap, burst.PauseCredential},
		{"credential, GitHub's count", func(w *world) { w.countErr = token }, evaluate, burst.PauseCredential},
		{"credential, registration", func(w *world) { w.registerErr = token }, evaluate, burst.PauseCredential},
		{"credential, runner list", func(w *world) { w.e.Runners = listGitHub{github{w}, token} }, pass, burst.PauseCredential},
		{"credential, runner read", func(w *world) { w.getErr, w.hideRunners = token, true }, pass, burst.PauseCredential},
		{"credential, runner delete", func(w *world) { stray(w); w.dropErr = token }, reap, burst.PauseCredential},
		{"credential, group check", func(w *world) { w.groupErr = token }, evaluate, burst.PauseCredential},
		{"no access, GitHub's count", func(w *world) { w.countErr = forbidden }, evaluate, burst.PauseCredential},
		{"no access, registration", func(w *world) { w.registerErr = forbidden }, evaluate, burst.PauseCredential},
		{"no access, group check", func(w *world) { w.groupErr = forbidden }, evaluate, burst.PauseCredential},
		{"no access, runner list", func(w *world) { w.e.Runners = listGitHub{github{w}, forbidden} }, pass, ""},
		{"no access, runner read", func(w *world) { w.getErr, w.hideRunners = forbidden, true }, pass, ""},
		{"no access, runner delete", func(w *world) { stray(w); w.dropErr = forbidden }, reap, ""},
		{"credential, second of two joined", func(w *world) {
			w.sweepErr = errors.Join(&burst.CloudError{Code: burst.CloudUnavailable}, credential)
		}, reap, burst.PauseCredential},
		{"rate limit", func(w *world) { w.createErr = &burst.CloudError{Code: burst.CloudRateLimited, Definite: true} }, evaluate, ""},
		{"server error or timeout", func(w *world) { w.createErr = &burst.CloudError{Code: burst.CloudUnavailable} }, evaluate, ""},
		{"no token", func(w *world) { w.createErr = &burst.CloudError{Code: burst.CloudUnavailable, Definite: true} }, evaluate, ""},
		{"any other refusal", func(w *world) { w.createErr = refusedVM }, evaluate, ""},
		{"GitHub refuses one runner", func(w *world) { w.registerErr = burst.ErrRunnerRefused }, evaluate, ""},
		{"GitHub is down", func(w *world) { w.registerErr, w.githubDown = errDown, true }, evaluate, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			busy := w.mustStart()
			w.runner(true, true)
			w.mustPass(minute)
			if tc.setup != nil {
				tc.setup(w)
			}
			tc.do(w)
			w.wantPaused(tc.want)
			if tc.want != "" && !w.paused().At.Equal(w.clock) {
				t.Errorf("paused at %v", w.paused().At)
			}
			if _, ok := w.vms[busy.Name]; !ok {
				t.Error("the busy VM is gone")
			}
		})
	}
}

// oldOrg refuses the token in the organization old, and knows acme only.
type oldOrg struct{ github }

func (o oldOrg) MayStart(ctx context.Context, org string) error {
	if org == "old" {
		return nil // it still had access then
	}
	return o.github.MayStart(ctx, org)
}

func (o oldOrg) List(ctx context.Context, org string) ([]burst.Runner, error) {
	if org == "old" {
		return nil, burst.ErrRunnerForbidden
	}
	return o.github.List(ctx, org)
}

// An organization that is in no pool any more, and that the token can't reach
// any more, is still asked about for its old VMs. It must not pause the others.
func TestOldOrganizationDoesNotPause(t *testing.T) {
	w := newWorld(t)
	w.e.Runners = oldOrg{github{w}}
	old := big
	old.Org = "old"
	if _, err := w.e.Start(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		w.clock = w.clock.Add(minute)
		if _, err := w.e.Reap(t.Context(), []string{"acme"}); !errors.Is(err, burst.ErrRunnerForbidden) {
			t.Fatalf("the reaper said %v", err)
		}
		if err := w.e.Pass(t.Context()); !errors.Is(err, burst.ErrRunnerForbidden) {
			t.Fatalf("the pass said %v", err)
		}
		w.wantPaused("")
	}
	w.wantHeld(w.evaluate(minute, big), 1)
}

// Paused at once: the evaluation that met the cause starts nothing more, and
// deletes with a refused credential are still tried.
func TestPauseStopsTheEvaluation(t *testing.T) {
	w := newWorld(t)
	w.createErr = &burst.CloudError{Code: burst.CloudQuota, Definite: true}
	w.wantHeld(w.evaluate(minute, big, small), 1, "paused")

	w = newWorld(t)
	w.countErr = burst.ErrRunnerCredential
	w.wantHeld(w.evaluate(minute, big, small), 0, "paused", "paused")

	w = newWorld(t)
	w.mustStart()
	w.deleteErr = &burst.CloudError{Code: burst.CloudCredential, Definite: true}
	if err := w.e.DeleteAll(t.Context(), "dashboard"); burst.CloudCode(err) != burst.CloudCredential {
		t.Fatal(err)
	}
	w.wantPaused(burst.PauseDeleteAll) // the first cause stays
	w.deleteErr = nil
	w.mustPass(minute)
	w.mustPass(minute)
	w.want(burst.Deleted, burst.EndDeleteAll)
	w.noVMs()
}

// noVMs: no VM is left. Delete all leaves the runner to the reaper.
func (w *world) noVMs() {
	w.t.Helper()
	if len(w.vms) != 0 {
		w.t.Fatalf("VMs left: %v", w.vms)
	}
}

// While paused, passes and the reaper do all of their work.
func TestPausedEngineCleansUp(t *testing.T) {
	w := newWorld(t)
	w.mustStart()
	stray := burst.VMName("0123456789", burst.NewRowID())
	w.vms[stray] = burst.VM{Name: stray}
	w.pause()
	w.runner(true, false)
	w.mustPass(minute)
	w.want(burst.Idle, "")
	if out, err := w.e.Reap(t.Context(), nil); err != nil || len(out.Deleted) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	w.mustPass(10 * minute)
	w.mustPass(minute)
	w.want(burst.Deleted, burst.EndIdle)
	w.clean()
	w.evaluate(minute)
	if w.outcomes() != "none" {
		t.Errorf("not judged while paused: %q", w.outcomes())
	}
}

func TestPauseAndResume(t *testing.T) {
	t.Run("another cause leaves the first", func(t *testing.T) {
		w := newWorld(t)
		w.pause()
		first := w.paused()
		w.clock = w.clock.Add(minute)
		w.e.Runners = listGitHub{github{w}, burst.ErrRunnerCredential}
		_, _ = w.reap(0)
		if err := w.e.DeleteAll(t.Context(), "dashboard"); err != nil || w.paused() != first {
			t.Fatalf("%+v, %v", w.paused(), err)
		}
	})
	t.Run("a restart keeps it", func(t *testing.T) {
		w := newWorld(t)
		w.pause()
		w.restart()
		w.wantHeld(w.evaluate(minute, big), 0, "paused")
	})
	t.Run("Resume starts a new count", func(t *testing.T) {
		w := newWorld(t)
		w.mustStart()
		w.runner(true, true)
		w.mustPass(minute)
		w.fail(small)
		w.fail(small)
		w.fail(small)
		w.wantPaused(burst.PauseFailures)
		w.resume()
		w.wantPaused("")
		if p := w.paused(); p.Pool != nil || !p.ResumedAt.Equal(w.clock) {
			t.Errorf("%+v", p)
		}
		w.restart()
		w.createErr = refusedVM
		w.wantHeld(w.evaluate(minute, small), 1) // no wait either
		w.evaluate(minute)
		w.wantHeld(w.evaluate(10*minute, small), 1) // the wait after a first failure
		w.wantPaused("")
		if len(w.vms) != 1 {
			t.Error("the busy VM is gone")
		}
	})
	t.Run("Resume while running changes nothing", func(t *testing.T) {
		w := newWorld(t)
		w.fail(big)
		w.fail(big)
		w.resume()
		if p := w.paused(); p != (burst.Pause{}) {
			t.Fatalf("%+v", p)
		}
		w.fail(big)
		w.wantPaused(burst.PauseFailures)
	})
	t.Run("Resume while someone stores the pause", func(t *testing.T) {
		w := newWorld(t)
		l := w.breakLedger("pause")
		w.refuseSweep() // not stored yet
		l.fail["pause"] = false
		slow := &slowPause{Store: w.st, reached: make(chan struct{}), goOn: make(chan struct{})}
		w.e.Ledger = slow
		passed, resumed := make(chan error, 1), make(chan error, 1)
		go func() { passed <- w.e.Pass(t.Context()) }()
		<-slow.reached
		go func() { resumed <- w.e.Resume(t.Context(), "dashboard", "") }()
		var err error
		select {
		case err = <-resumed: // it did not wait
			close(slow.goOn)
		case <-time.After(100 * time.Millisecond):
			close(slow.goOn)
			err = <-resumed
		}
		if err := errors.Join(err, <-passed); err != nil {
			t.Error(err)
		}
		w.wantPaused("")
	})
	t.Run("a pause during a start", func(t *testing.T) {
		w := newWorld(t)
		w.onRegister = w.pause // before the create is sent
		w.wantHeld(w.evaluate(minute, big, small), 1, "paused")
		if len(w.vms) != 0 {
			t.Error("a VM was created")
		}
		w = newWorld(t)
		w.onCreate = w.pause // after
		w.wantHeld(w.evaluate(minute, big, small), 1, "paused")
		w.mustPass(minute)
		if len(w.vms) != 1 {
			t.Error("the VM is gone")
		}
	})
}

// Delete all pauses before it deletes, so an evaluation beside it can't put a
// VM back, whatever moment it is at.
func TestDeleteAllBesideAnEvaluation(t *testing.T) {
	for name, hook := range map[string]func(*world, func()){
		"registering": func(w *world, f func()) { w.onRegister = f },
		"creating":    func(w *world, f func()) { w.onCreate = f },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.mustStart()
			hook(w, func() {
				if err := w.e.DeleteAll(t.Context(), "dashboard"); err != nil {
					t.Error(err)
				}
			})
			w.wantHeld(w.evaluate(minute, big, small), 1, "paused")
			w.wantPaused(burst.PauseDeleteAll)
			w.mustPass(minute)
			w.noVMs()
		})
	}
	// An evaluation in the middle of the deletes.
	w := newWorld(t)
	w.mustStart()
	w.clock = w.clock.Add(minute)
	w.e.Cloud = duringDelete{cloud{w}, func() {
		out, err := w.e.Evaluate(t.Context(), w.sample(big))
		if err != nil {
			t.Error(err)
		}
		w.wantHeld(out, 0, "paused")
	}}
	if err := w.e.DeleteAll(t.Context(), "dashboard"); err != nil {
		t.Fatal(err)
	}
	w.noVMs()
}

type duringDelete struct {
	cloud
	f func()
}

func (c duringDelete) Delete(ctx context.Context, name string) error {
	c.f()
	return c.cloud.Delete(ctx, name)
}

// oneFailsOneBusy starts two VMs of big, has the first in order fail and the
// other take a job, and gives the function that ends that job.
func (w *world) oneFailsOneBusy() (jobDone func()) {
	w.t.Helper()
	w.wantHeld(w.evaluate(21*minute, big, big), 2)
	first := w.firstLive()
	for id, r := range w.runners {
		if r.Name != first {
			r.Online, r.Busy = true, true
			w.runners[id] = r
		}
	}
	w.mustPass(minute)
	w.vms[first] = burst.VM{Name: first, State: burst.VMFailed}
	return func() {
		maps.DeleteFunc(w.runners, func(_ int64, r burst.Runner) bool { return r.Name != first })
	}
}

// One evaluation that judges a job and a failure counts the job first: the
// failure is not the third in a row.
func TestJobAndThirdFailureJudgedTogether(t *testing.T) {
	w := newWorld(t)
	w.fail(big)
	w.fail(big)
	w.oneFailsOneBusy()()
	w.mustPass(minute)
	w.mustPass(minute)
	if got := w.outcomes(); got != "failed failed" {
		t.Fatalf("judged too early: %q", got)
	}
	w.evaluate(minute)
	if got := w.outcomes(); got != "failed failed failed ran" {
		t.Fatal(got)
	}
	w.wantPaused("")
}

// A job does not cut the wait after a second failure down to the first's.
func TestAJobDoesNotShortenTheLongerWait(t *testing.T) {
	w := newWorld(t)
	w.fail(big)
	jobDone := w.oneFailsOneBusy()
	w.mustPass(minute)
	w.wantHeld(w.evaluate(minute, big), 0, "backoff") // the failure is judged
	if got := w.outcomes(); got != "failed failed" {
		t.Fatal(got)
	}
	jobDone()
	w.mustPass(minute)
	w.wantHeld(w.evaluate(minute, big), 0, "backoff") // the job is
	if got := w.outcomes(); got != "failed failed ran" {
		t.Fatal(got)
	}
	w.wantHeld(w.evaluate(10*minute, big), 0, "backoff")
	w.wantHeld(w.evaluate(7*minute, big), 0, "backoff")
	w.wantHeld(w.evaluate(minute, big), 1)
}

// A pause that can't be stored holds in this process, stops the evaluation
// that found its cause, is reported, and is stored as soon as that works.
func TestPauseThatCannotBeStored(t *testing.T) {
	t.Run("quota", func(t *testing.T) {
		w := newWorld(t)
		l := w.breakLedger("pause")
		w.createErr = &burst.CloudError{Code: burst.CloudQuota, Definite: true}
		out, err := w.e.Evaluate(t.Context(), w.sample(big, small))
		w.wantHeld(out, 1, "paused")
		if !errors.Is(err, errDown) {
			t.Errorf("error %v", err)
		}
		w.wantPaused("")
		at := w.clock
		if p, err := w.e.PauseState(t.Context()); p.Reason != burst.PauseQuota || !p.At.Equal(at) || !errors.Is(err, errDown) {
			t.Errorf("it says %+v, %v", p, err)
		}
		w.createErr = nil
		w.wantHeld(w.evaluate(minute, small), 0, "paused")
		if err := w.e.Resume(t.Context(), "dashboard", ""); !errors.Is(err, errDown) {
			t.Errorf("resumed what is not stored: %v", err)
		}
		l.fail["pause"] = false
		w.clock = w.clock.Add(minute)
		if err := w.e.Pass(t.Context()); err != nil {
			t.Error(err)
		}
		if p := w.paused(); p.Reason != burst.PauseQuota || !p.At.Equal(at) {
			t.Errorf("%+v", p)
		}
		w.resume()
		w.wantHeld(w.evaluate(minute, small), 1)
	})
	t.Run("the third failure, then a restart", func(t *testing.T) {
		w := newWorld(t)
		w.fail(big)
		w.fail(big)
		w.createErr = refusedVM
		w.wantHeld(w.evaluate(21*minute, big), 1)
		w.createErr = nil
		w.breakLedger("pause")
		w.wantHeld(w.evaluate(minute, big, small), 0, "paused", "paused")
		if w.outcomes() != "failed failed" {
			t.Fatalf("judged without its pause: %q", w.outcomes())
		}
		w.restart()
		w.wantHeld(w.evaluate(minute, small), 0, "paused")
		w.wantPaused(burst.PauseFailures)
	})
	t.Run("stored, but the outcome was not, then a restart", func(t *testing.T) {
		w := newWorld(t)
		w.fail(big)
		w.fail(big)
		w.createErr = refusedVM
		w.wantHeld(w.evaluate(21*minute, big), 1)
		w.createErr = nil
		w.breakLedger("judge")
		w.wantHeld(w.evaluate(minute, small), 0, "paused")
		w.restart()
		w.wantHeld(w.evaluate(minute, small), 0, "paused")
		if w.outcomes() != "failed failed failed" {
			t.Fatalf("outcomes %q", w.outcomes())
		}
	})
	t.Run("delete all", func(t *testing.T) {
		w := newWorld(t)
		w.mustStart()
		w.breakLedger("pause")
		if err := w.e.DeleteAll(t.Context(), "dashboard"); !errors.Is(err, errDown) {
			t.Errorf("error %v", err)
		}
		w.noVMs()
		w.wantHeld(w.evaluate(minute, small), 0, "paused")
	})
	t.Run("an evaluation that wants nothing stores it", func(t *testing.T) {
		w := newWorld(t)
		l := w.breakLedger("pause")
		w.refuseSweep()
		w.wantPaused("")
		l.fail["pause"] = false
		if _, err := w.e.Evaluate(t.Context(), w.sample()); err != nil {
			t.Error(err)
		}
		w.wantPaused(burst.PauseCredential)
	})
	t.Run("met while the server stops", func(t *testing.T) {
		w := newWorld(t)
		ctx, stop := context.WithCancel(t.Context())
		w.onCreate = stop
		w.createErr = &burst.CloudError{Code: burst.CloudQuota, Definite: true}
		_, _ = w.e.Evaluate(ctx, w.sample(big))
		w.wantPaused(burst.PauseQuota)
	})
	t.Run("the reaper and a pass report it", func(t *testing.T) {
		w := newWorld(t)
		w.breakLedger("pause")
		w.sweepErr = &burst.CloudError{Code: burst.CloudCredential, Definite: true}
		if _, err := w.e.Reap(t.Context(), nil); !errors.Is(err, errDown) {
			t.Errorf("reaper: %v", err)
		}
		if err := w.e.Pass(t.Context()); !errors.Is(err, errDown) { // with no VM at all
			t.Errorf("pass: %v", err)
		}
	})
}
