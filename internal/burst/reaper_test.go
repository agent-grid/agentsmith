package burst_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	ours   = "asb-0123456789-aaaaaaaaaaaa" // no test writes a row with this name
	theirs = "asb-9876543210-aaaaaaaaaaaa"
)

// reap advances the clock and runs the reaper for the organization acme.
func (w *world) reap(d time.Duration) (burst.Reaped, error) {
	w.clock = w.clock.Add(d)
	return w.e.Reap(w.t.Context(), []string{"acme"})
}

func (w *world) mustReap(d time.Duration) burst.Reaped {
	w.t.Helper()
	out, err := w.reap(d)
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *world) addVM(name string, expires time.Time) {
	w.vms[name] = burst.VM{Name: name, State: burst.VMRunning, Expires: expires}
}

func (w *world) addRunner(org, name string, busy bool) int64 {
	w.nextID++
	w.runners[w.nextID] = burst.Runner{ID: w.nextID, Name: name, Online: busy, Busy: busy}
	w.orgOf[w.nextID] = org
	return w.nextID
}

// insert writes the row that belongs to a name, as a start does.
func (w *world) insert(name, org string, state burst.State) {
	w.t.Helper()
	id, _ := burst.ParseVMName("0123456789", name)
	r := burst.Row{ID: id, Name: name, Org: org, State: state, StateAt: w.clock, CreatedAt: w.clock, SentAt: w.clock, ExpiresAt: w.clock.Add(3 * time.Hour)}
	if state == burst.Deleted {
		r.DeletedAt = w.clock
	}
	if err := w.st.InsertBurstVM(w.t.Context(), r); err != nil {
		w.t.Fatal(err)
	}
}

func removed(out burst.Reaped) (names []string) {
	for _, d := range out.Deleted {
		names = append(names, d.Kind+" "+d.Name+" "+d.Reason)
	}
	return names
}

func troubles(out burst.Reaped) (names []string) {
	for _, a := range out.Attention {
		names = append(names, a.Kind+" "+a.Org+" "+a.Name)
	}
	return names
}

func equal(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

func TestReapVMs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   burst.State // of its row
		noRow   bool
		expires time.Duration // the tag's, from now; 0 is unreadable
		reason  string        // "" keeps it
		repeat  bool          // deleted, and not news
	}{
		{name: "no row", noRow: true, expires: time.Hour, reason: burst.ReapNoRow},
		{name: "no row, no tag", noRow: true, reason: burst.ReapNoRow},
		{name: "a deleted row", state: burst.Deleted, expires: time.Hour, reason: burst.ReapNoRow},
		{name: "past its tag, busy", state: burst.Busy, expires: -time.Second, reason: burst.ReapExpired},
		{name: "at its tag, booting", state: burst.Booting, expires: time.Nanosecond, reason: burst.ReapExpired},
		{name: "live without a tag", state: burst.Busy},
		{name: "live, creating", state: burst.Creating, expires: time.Second},
		{name: "live, booting", state: burst.Booting, expires: time.Hour},
		{name: "live, idle", state: burst.Idle, expires: time.Hour},
		{name: "live, busy", state: burst.Busy, expires: time.Hour},
		{name: "deleting", state: burst.Deleting, expires: time.Hour, repeat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			var expires time.Time
			switch {
			case tc.expires == time.Nanosecond:
				expires = w.clock
			case tc.expires != 0:
				expires = w.clock.Add(tc.expires)
			}
			w.addVM(ours, expires)
			if !tc.noRow {
				w.insert(ours, "acme", tc.state)
			}
			w.addRunner("acme", ours, true) // busy or not makes no difference
			out := w.mustReap(0)
			if _, kept := w.vms[ours]; kept != (tc.reason == "" && !tc.repeat) {
				t.Fatalf("kept %v: %v", kept, w.calls)
			}
			var want []string
			if tc.reason != "" {
				want = []string{"vm " + ours + " " + tc.reason}
			}
			equal(t, "deleted", removed(out), want...)
		})
	}
}

// What starts while the reaper lists has its row by the time it reads them.
func TestReapListsBeforeItReadsTheRows(t *testing.T) {
	w := newWorld(t)
	w.addVM(ours, w.clock.Add(time.Hour))
	w.addRunner("acme", "asb-0123456789-bbbbbbbbbbbb", false)
	w.parts["nic"] = "asb-0123456789-cccccccccccc"
	w.onListVMs = func() { w.insert(ours, "acme", burst.Booting) }
	w.onListOrg = func(string) { w.insert("asb-0123456789-bbbbbbbbbbbb", "acme", burst.Creating) }
	w.onSweep = func() { w.insert("asb-0123456789-cccccccccccc", "acme", burst.Creating) }
	equal(t, "deleted", removed(w.mustReap(0)))
	if len(w.vms) != 1 || len(w.runners) != 1 || len(w.parts) != 1 {
		t.Fatalf("VMs %v, runners %v, parts %v", w.vms, w.runners, w.parts)
	}
}

func TestReapRunners(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  burst.State // "" is no row
		busy   bool
		reason string // "" keeps it
	}{
		{"no row", "", false, burst.ReapNoRow},
		{"a deleted row", burst.Deleted, false, burst.ReapNoRow},
		{"deleting", burst.Deleting, false, burst.ReapEnded},
		{"no row, busy", "", true, ""},
		{"deleting, busy", burst.Deleting, true, ""},
		{"planned", burst.Planned, false, ""},
		{"creating", burst.Creating, false, ""},
		{"booting", burst.Booting, false, ""},
		{"idle", burst.Idle, false, ""},
		{"busy by its row only", burst.Busy, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.freeDelete = true // GitHub's refusal is not what saves it
			id := w.addRunner("acme", ours, tc.busy)
			if tc.state != "" {
				w.insert(ours, "acme", tc.state)
			}
			out := w.mustReap(0)
			var want []string
			if tc.reason != "" {
				want = []string{"runner " + ours + " " + tc.reason}
			}
			equal(t, "deleted", removed(out), want...)
			if _, kept := w.runners[id]; kept != (tc.reason == "") {
				t.Fatalf("kept %v: %v", kept, w.calls)
			}
			// A job that ends lets it go next time.
			if tc.busy {
				w.runner(true, false)
				w.mustReap(5 * minute)
				w.clean()
			}
		})
	}
}

// A job that starts after the list was made is seen by the read just before
// the delete, or by GitHub's refusal.
func TestReapKeepsARunnerThatJustTookAJob(t *testing.T) {
	for _, late := range []bool{false, true} {
		w := newWorld(t)
		w.addRunner("acme", ours, false)
		w.freeDelete = !late
		if late {
			w.e.Runners = busyOnDelete{github{w}}
		} else {
			w.onGet = func(int64) { w.runner(true, true) }
		}
		equal(t, "deleted", removed(w.mustReap(0)))
		if len(w.runners) != 1 {
			t.Fatalf("late %v: the job was killed", late)
		}
		if !late { // a job that is seen is no trouble, even if the list never shows it
			w.runner(true, false)
			equal(t, "attention", troubles(w.mustReap(time.Hour)))
		}
	}
}

// Busy in the list is enough to keep it, whatever the next read says.
func TestReapBelievesABusyList(t *testing.T) {
	w := newWorld(t)
	w.addRunner("acme", ours, true)
	w.onGet = func(int64) { w.runner(true, false) }
	equal(t, "deleted", removed(w.mustReap(0)))
	if len(w.runners) != 1 {
		t.Fatal("the job was killed")
	}
}

func TestReapLeavesOthersAlone(t *testing.T) {
	w := newWorld(t)
	names := []string{theirs, ours + "-old", ours + "0", "x" + ours, "asb-0123456789-AAAAAAAAAAAA", "asb-0123456789-", "web-1"}
	for _, name := range names {
		w.addVM(name, w.clock.Add(-time.Hour))
		w.addRunner("acme", name, false)
	}
	equal(t, "deleted", removed(w.mustReap(0)))
	if len(w.vms) != len(names) || len(w.runners) != len(names) || len(w.calls) != 0 {
		t.Fatalf("calls %v", w.calls)
	}
}

func TestReapSweepsParts(t *testing.T) {
	w := newWorld(t)
	w.insert(ours, "acme", burst.Deleting)
	w.parts = map[string]string{"nic": ours, "ip": "asb-0123456789-bbbbbbbbbbbb", "disk": "asb-0123456789-cccccccccccc"}
	w.insert("asb-0123456789-cccccccccccc", "acme", burst.Deleted)
	w.mustReap(0)
	// A deleting row is live: its VM may still use the part.
	if len(w.parts) != 1 || w.parts["nic"] == "" {
		t.Fatalf("parts %v", w.parts)
	}
	w.sweepErr = errDown
	if _, err := w.reap(0); !errors.Is(err, errDown) {
		t.Fatalf("a failed sweep says %v", err)
	}
}

// Organizations of removed pools are known from their rows alone.
func TestReapEveryOrganization(t *testing.T) {
	w := newWorld(t)
	w.insert("asb-0123456789-bbbbbbbbbbbb", "old-org", burst.Deleted)
	w.addRunner("old-org", ours, false)
	w.addRunner("acme", ours, false)
	var asked []string
	w.onListOrg = func(org string) { asked = append(asked, org) }
	w.insert("asb-0123456789-cccccccccccc", "acme", burst.Deleted)
	w.mustReap(0)
	equal(t, "asked", asked, "acme", "old-org")
	w.clean()
	asked = nil
	w.mustReap(7 * 24 * time.Hour)
	equal(t, "asked a week later", asked, "acme", "old-org")
	asked = nil
	w.mustReap(minute)
	equal(t, "asked after that", asked, "acme")
}

// countLedger fails the reads it is told to.
type countLedger struct {
	*store.Store
	fail   int // the read of the live rows with this number, from 1
	n      int
	noOrgs bool
}

func (l *countLedger) LiveBurstVMs(ctx context.Context) ([]burst.Row, error) {
	if l.n++; l.n == l.fail {
		return nil, errDown
	}
	return l.Store.LiveBurstVMs(ctx)
}

func (l *countLedger) BurstOrgs(ctx context.Context, since time.Time) ([]string, error) {
	if l.noOrgs {
		return nil, errDown
	}
	return l.Store.BurstOrgs(ctx, since)
}

// Whatever can't be read keeps what depends on it, and only that.
func TestReapWithoutOneOfItsReads(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		set                     func(*world)
		vm, acme, other, sweeps bool // still removed
	}{
		{"the VM list", func(w *world) { w.e.Cloud = noList{cloud{w}} }, false, true, true, true},
		{"acme's runners", func(w *world) { w.orgDown = "acme" }, true, false, true, true},
		{"the other's runners", func(w *world) { w.orgDown = "other" }, true, true, false, true},
		{"the rows, for the VMs", func(w *world) { w.e.Ledger = &countLedger{Store: w.st, fail: 1} }, false, true, true, true},
		{"the rows, for acme", func(w *world) { w.e.Ledger = &countLedger{Store: w.st, fail: 2} }, true, false, true, true},
		{"the rows, for the other", func(w *world) { w.e.Ledger = &countLedger{Store: w.st, fail: 3} }, true, true, false, true},
		{"the rows, for the sweep", func(w *world) { w.e.Ledger = &countLedger{Store: w.st, fail: 4} }, true, true, true, false},
		{"the organizations", func(w *world) { w.e.Ledger = &countLedger{Store: w.st, noOrgs: true} }, true, true, false, true},
		{"one VM's delete", func(w *world) { w.deleteErr = errDown }, false, true, true, true},
		{"GitHub", func(w *world) { w.githubDown = true }, true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.insert("asb-0123456789-bbbbbbbbbbbb", "other", burst.Deleted)
			w.addVM(ours, w.clock.Add(time.Hour))
			a, o := w.addRunner("acme", ours, false), w.addRunner("other", ours, false)
			w.parts["nic"] = ours
			tc.set(w)
			if _, err := w.reap(0); err == nil {
				t.Error("it says nothing")
			}
			_, vm := w.vms[ours]
			_, acme := w.runners[a]
			_, other := w.runners[o]
			if vm == tc.vm || acme == tc.acme || other == tc.other || (len(w.parts) == 1) == tc.sweeps {
				t.Errorf("left: VM %v, acme's runner %v, other's runner %v, parts %v", vm, acme, other, w.parts)
			}
		})
	}
}

type noList struct{ cloud }

func (c noList) List(context.Context) ([]burst.VM, error) {
	return []burst.VM{{Name: ours}}, &burst.CloudError{Code: burst.CloudUnavailable}
}

func TestReapIgnoresGitHubsReserve(t *testing.T) {
	w := newWorld(t)
	w.reserve, w.countErr = true, errDown
	w.addVM(ours, w.clock.Add(time.Hour))
	w.addRunner("acme", ours, false)
	w.mustReap(0)
	w.clean()
}

// Each trouble is news after 30 minutes, not before, and ends when it works.
func TestReapAttention(t *testing.T) {
	stuckVM := "vm_delete  " + ours
	for _, tc := range []struct {
		name string
		set  func(w *world, broken bool)
		want string
	}{
		{"a VM without a row", func(w *world, v bool) { w.addVM(ours, w.clock.Add(9*time.Hour)); w.stuck = v }, stuckVM},
		{"a VM whose delete is refused", func(w *world, v bool) { w.addVM(ours, w.clock.Add(9*time.Hour)); w.deleteErr = when(v, errDown) }, stuckVM},
		{"the VM list", func(w *world, v bool) { w.cloudDown = v }, "vm_list  "},
		{"the sweep", func(w *world, v bool) { w.sweepErr = when(v, errDown) }, "sweep  "},
		{"a runner list", func(w *world, v bool) { w.orgDown = map[bool]string{true: "acme"}[v] }, "runner_list acme "},
		{"a runner's delete", func(w *world, v bool) {
			if v {
				w.addRunner("acme", ours, false)
			}
			w.dropErr = when(v, errDown)
		}, "runner_delete acme " + ours},
		{"a runner GitHub calls busy only when asked to delete it", func(w *world, v bool) {
			if v {
				w.addRunner("acme", ours, false)
			}
			w.dropErr = when(v, burst.ErrRunnerBusy)
		}, "runner_delete acme " + ours},
		{"a runner's read", func(w *world, v bool) {
			if v {
				w.addRunner("acme", ours, false)
			}
			w.getErr = when(v, errDown)
		}, "runner_delete acme " + ours},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			tc.set(w, true)
			since := w.clock
			out, _ := w.reap(0)
			equal(t, "at first", troubles(out))
			out, _ = w.reap(29 * minute)
			equal(t, "after 29 minutes", troubles(out))
			out, _ = w.reap(minute)
			equal(t, "after 30 minutes", troubles(out), tc.want)
			if !out.Attention[0].Since.Equal(since) {
				t.Errorf("since %s, want %s", out.Attention[0].Since, since)
			}
			tc.set(w, false)
			w.mustReap(minute) // the delete works now, and is seen by the next list
			equal(t, "after it works", troubles(w.mustReap(minute)))
			// Broken again: it counts from here.
			tc.set(w, true)
			out, _ = w.reap(minute)
			equal(t, "broken again", troubles(out))
		})
	}
}

// A busy runner is no trouble, however long its job takes.
func TestReapBusyRunnerIsNoTrouble(t *testing.T) {
	w := newWorld(t)
	w.addRunner("acme", ours, true)
	w.mustReap(0)
	equal(t, "attention", troubles(w.mustReap(5*time.Hour)))
}

// A deleting row has its own time, which outlives a restart and does not need
// the VM list.
func TestReapAttentionForADeletingRow(t *testing.T) {
	for _, down := range []bool{false, true} {
		w := newWorld(t)
		w.insert(ours, "acme", burst.Deleting)
		w.addVM(ours, w.clock.Add(9*time.Hour))
		since := w.clock
		w.stuck = true
		out := w.mustReap(29 * minute)
		equal(t, "after 29 minutes", troubles(out))
		w.restart()
		w.cloudDown = down
		out, _ = w.reap(minute)
		equal(t, "after a restart", troubles(out), "vm_delete  "+ours)
		if !out.Attention[0].Since.Equal(since) {
			t.Errorf("since %s", out.Attention[0].Since)
		}
		w.cloudDown, w.stuck = false, false
		w.mustReap(minute)
		w.mustPass(minute)
		w.want(burst.Deleted, "")
		equal(t, "deleted", troubles(w.mustReap(minute)))
	}
}

// What can't be seen has not ended: a failed list keeps the trouble it hides.
func TestReapKeepsTroubleItCannotSee(t *testing.T) {
	w := newWorld(t)
	w.addVM(ours, w.clock.Add(9*time.Hour))
	w.addRunner("acme", ours, false)
	w.stuck, w.dropErr = true, errDown
	_, _ = w.reap(0)
	w.cloudDown, w.orgDown = true, "acme"
	out, _ := w.reap(30 * minute)
	equal(t, "attention", troubles(out), "runner_delete acme "+ours, "vm_delete  "+ours)
	w.cloudDown, w.orgDown = false, ""
	w.e.Ledger = &countLedger{Store: w.st, fail: 1}
	out, _ = w.reap(minute)
	equal(t, "attention without the rows", troubles(out), "runner_delete acme "+ours, "vm_delete  "+ours)
}

// An organization that is no longer anyone's takes its trouble with it.
func TestReapForgetsAnOrganization(t *testing.T) {
	w := newWorld(t)
	w.orgDown = "acme"
	_, _ = w.reap(0)
	out, err := w.e.Reap(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	out2, _ := w.reap(30 * minute)
	equal(t, "attention", append(troubles(out), troubles(out2)...))
}

// A delete the cloud accepted is told once, however often it is repeated.
func TestReapTellsADeleteOnce(t *testing.T) {
	w := newWorld(t)
	w.addVM(ours, w.clock.Add(9*time.Hour))
	w.deleteErr = errDown
	out, _ := w.reap(0)
	equal(t, "refused", removed(out))
	w.deleteErr, w.stuck = nil, true
	equal(t, "accepted", removed(w.mustReap(5*minute)), "vm "+ours+" "+burst.ReapNoRow)
	equal(t, "repeated", removed(w.mustReap(5*minute)))
	if n := len(w.calls); n != 3 {
		t.Errorf("%d deletes, want 3", n)
	}
}

// The second of two calls at the same time returns at once, and says that it
// knows nothing: no attention is not "all is well".
func TestReapOnceAtATime(t *testing.T) {
	w := newWorld(t)
	w.addVM(ours, w.clock.Add(time.Hour))
	inside := 0
	w.onListVMs = func() {
		w.onListVMs = nil
		inside++
		out, err := w.e.Reap(t.Context(), []string{"acme"})
		if err != nil || !out.Skipped || len(w.calls) != 0 {
			t.Errorf("%+v, %v, calls %v", out, err, w.calls)
		}
	}
	if out := w.mustReap(0); out.Skipped || inside != 1 {
		t.Errorf("skipped %v, listed %d times", out.Skipped, inside)
	}
	w.clean()
}
