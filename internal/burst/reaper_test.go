package burst_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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

// A delete whose answer was lost is told when a list lacks the name, and only
// a list that could be read says that.
func TestReapTellsALostDeleteLater(t *testing.T) {
	w := newWorld(t)
	w.addVM(ours, w.clock.Add(9*time.Hour))
	w.addRunner("acme", ours, false)
	w.deleteLost, w.dropLost = true, true
	out, err := w.reap(0)
	equal(t, "not answered", removed(out))
	for _, name := range []string{"VM " + ours + ": ", "runner " + ours + " of acme: "} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("the error %q does not name %q", err, name)
		}
	}
	w.clean() // both worked
	w.cloudDown, w.orgDown = true, "acme"
	out, _ = w.reap(5 * minute)
	equal(t, "no list", removed(out))
	w.cloudDown, w.orgDown = false, ""
	equal(t, "a list", removed(w.mustReap(5*minute)), "vm "+ours+" "+burst.ReapNoRow, "runner "+ours+" "+burst.ReapNoRow)
	equal(t, "again", removed(w.mustReap(5*minute)))
}

// A list read in pages can miss a runner that is still there. It is not
// reported then, and its trouble goes on.
func TestReapAsksForARunnerTheListLacks(t *testing.T) {
	w := newWorld(t)
	w.addRunner("acme", ours, false)
	w.dropErr = errDown // sent, and nothing came of it
	_, _ = w.reap(0)
	w.hideRunners = true
	equal(t, "missed", removed(w.mustReap(5*minute)))
	w.getErr = errDown
	out, err := w.reap(5 * minute)
	equal(t, "missed, and no answer", removed(out))
	if err == nil || !strings.Contains(err.Error(), "runner "+ours+" of acme: ") {
		t.Errorf("the error %v does not name the runner", err)
	}
	w.hideRunners, w.getErr = false, nil
	out, _ = w.reap(20 * minute)
	equal(t, "listed again", removed(out))
	equal(t, "since the first", troubles(out), "runner_delete acme "+ours)
	w.dropErr = nil
	equal(t, "deleted", removed(w.mustReap(minute)), "runner "+ours+" "+burst.ReapNoRow)
	equal(t, "over", removed(w.mustReap(minute)))
}

// A list that still names what is deleted makes it no news, and no trouble.
// Once it has caught up, the same name would be news again.
func TestReapTellsOnceWithAListThatLags(t *testing.T) {
	for _, lost := range []bool{false, true} {
		w := newWorld(t)
		id := w.addRunner("acme", ours, false)
		w.addVM(ours, w.clock.Add(9*time.Hour))
		w.stuck, w.dropLost = true, lost // the VM stays in its list
		told := []string{"vm " + ours + " " + burst.ReapNoRow, "runner " + ours + " " + burst.ReapNoRow}
		out, _ := w.reap(0)
		w.ghosts = []burst.Runner{{ID: id, Name: ours}}
		if lost { // the read by id is the answer that was missing
			equal(t, "first", removed(out), told[:1]...)
			equal(t, "second", removed(w.mustReap(5*minute)), told[1:]...)
		} else {
			equal(t, "first", removed(out), told...)
		}
		for range 3 {
			out = w.mustReap(20 * minute)
			equal(t, "lagging", removed(out))
		}
		equal(t, "attention", troubles(out), "vm_delete  "+ours)
		w.ghosts, w.stuck, w.dropLost = nil, false, false
		w.mustReap(minute)
		equal(t, "caught up", removed(w.mustReap(minute)))
		w.addRunner("acme", ours, false)
		w.addVM(ours, w.clock.Add(9*time.Hour))
		equal(t, "a new one", removed(w.mustReap(minute)), told...)
	}
}

// A runner that took a job after a delete whose answer was lost is no trouble
// either, whether the list shows it or misses it.
func TestReapBusyAfterALostDeleteIsNoTrouble(t *testing.T) {
	for _, missed := range []bool{false, true} {
		w := newWorld(t)
		id := w.addRunner("acme", ours, false)
		w.dropErr = errDown
		_, _ = w.reap(0)
		r := w.runners[id]
		r.Busy = true
		w.runners[id] = r
		w.hideRunners = missed
		equal(t, "busy", troubles(w.mustReap(10*minute)))
		equal(t, "long after", troubles(w.mustReap(2*time.Hour)))
		// Free again: a new 30 minutes.
		r.Busy = false
		w.runners[id] = r
		_, _ = w.reap(minute)
		out, _ := w.reap(29 * minute)
		equal(t, "free for 29 minutes", troubles(out))
		out, _ = w.reap(minute)
		equal(t, "free for 30 minutes", troubles(out), "runner_delete acme "+ours)
	}
}

// A runner that took a job after a lost delete outlived it. GitHub removes it
// after the job, and that is not reported as ours, however the job was seen.
func TestReapDoesNotClaimARunnerThatOutlivedItsDelete(t *testing.T) {
	setBusy := func(w *world, id int64, busy bool) {
		r := w.runners[id]
		r.Busy = busy
		w.runners[id] = r
	}
	for name, see := range map[string]func(w *world, id int64){
		"in the list": func(w *world, id int64) { setBusy(w, id, true) },
		"missed by the list": func(w *world, id int64) {
			setBusy(w, id, true)
			w.hideRunners = true
		},
		"just before the next delete": func(w *world, id int64) {
			w.onGet = func(int64) { w.onGet = nil; setBusy(w, id, true) }
		},
		"by GitHub's refusal": func(w *world, _ int64) { w.dropErr = burst.ErrRunnerBusy },
	} {
		for _, again := range []bool{false, true} {
			w := newWorld(t)
			id := w.addRunner("acme", ours, false)
			w.dropErr = errDown
			_, _ = w.reap(0)
			see(w, id)
			_, _ = w.reap(minute)
			w.hideRunners, w.dropErr = false, nil
			if again { // the job ended and the runner stayed: this delete is ours
				setBusy(w, id, false)
				w.dropLost = true
				_, _ = w.reap(minute)
			}
			w.jobDone()
			var want []string
			if again {
				want = []string{"runner " + ours + " " + burst.ReapNoRow}
			}
			equal(t, name, removed(w.mustReap(minute)), want...)
			equal(t, name+", later", removed(w.mustReap(minute)))
		}
		// Gone between the list and the read.
		w := newWorld(t)
		id := w.addRunner("acme", ours, false)
		w.dropErr = errDown
		_, _ = w.reap(0)
		see(w, id)
		_, _ = w.reap(minute)
		w.hideRunners, w.dropErr = false, nil
		setBusy(w, id, false)
		w.onGet = func(int64) { delete(w.runners, id) }
		equal(t, name+", gone at the read", removed(w.mustReap(minute)))
	}
}

// GitHub said that it is deleted. That a later read of it fails changes
// nothing.
func TestReapDoneIsNoTroubleWhenTheNextReadFails(t *testing.T) {
	w := newWorld(t)
	w.addRunner("acme", ours, false)
	equal(t, "deleted", removed(w.mustReap(0)), "runner "+ours+" "+burst.ReapNoRow)
	w.getErr = errDown
	for range 3 {
		out, _ := w.reap(20 * minute)
		equal(t, "attention", troubles(out))
		equal(t, "again", removed(out))
	}
}

// One organization's list says nothing about another's runner.
func TestReapKeepsOrganizationsApart(t *testing.T) {
	w := newWorld(t)
	w.insert("asb-0123456789-bbbbbbbbbbbb", "other", burst.Deleted) // read after acme
	w.addRunner("acme", ours, false)
	w.dropErr = errDown
	_, _ = w.reap(0)
	out, _ := w.reap(30 * minute)
	equal(t, "attention", troubles(out), "runner_delete acme "+ours)
	equal(t, "deleted", removed(out)) // the other's list lacks the name
}

// A runner that GitHub removed by itself was not deleted by us.
func TestReapDoesNotClaimWhatWasGone(t *testing.T) {
	for _, late := range []bool{false, true} { // gone at the read, or only at the delete
		w := newWorld(t)
		id := w.addRunner("acme", ours, false)
		if late {
			w.dropErr = burst.ErrRunnerNotFound
		} else {
			w.onGet = func(int64) { delete(w.runners, id) }
		}
		equal(t, "deleted", removed(w.mustReap(0)))
		w.jobDone()
		equal(t, "deleted later", removed(w.mustReap(minute)))
	}
	// Nor a VM whose delete the cloud refused, and that went later.
	w := newWorld(t)
	w.addVM(ours, w.clock.Add(9*time.Hour))
	w.deleteErr = &burst.CloudError{Code: burst.CloudRefused, Definite: true}
	_, _ = w.reap(0)
	clear(w.vms)
	equal(t, "deleted", removed(w.mustReap(minute)))
}

// A part whose delete is accepted and never happens costs money unseen.
func TestReapAttentionForAPart(t *testing.T) {
	w := newWorld(t)
	w.parts["nic/1"] = ours
	equal(t, "a normal delete", troubles(w.mustReap(0)))
	equal(t, "long after", troubles(w.mustReap(time.Hour)))

	w.parts["nic/1"], w.parts["ip/1"] = ours, ours
	w.partsStuck = true
	since := w.clock
	equal(t, "at first", troubles(w.mustReap(0)))
	equal(t, "after 29 minutes", troubles(w.mustReap(29*minute)))
	out := w.mustReap(minute)
	equal(t, "after 30 minutes", troubles(out), "part_delete  ip/1", "part_delete  nic/1")
	if !out.Attention[0].Since.Equal(since) {
		t.Errorf("since %s", out.Attention[0].Since)
	}
	// Only a sweep that could read everything can say that one is gone.
	delete(w.parts, "ip/1")
	w.sweepErr = errDown
	out, _ = w.reap(minute)
	equal(t, "a failed sweep", troubles(out), "part_delete  ip/1", "part_delete  nic/1")
	// It can also when the delete of another part fails.
	w.sweepErr, w.partErr = nil, errDown
	out, _ = w.reap(minute)
	equal(t, "one is gone, the other fails", troubles(out), "part_delete  nic/1")
	w.partErr = nil
	w.partsStuck = false
	w.mustReap(minute)
	equal(t, "both are gone", troubles(w.mustReap(minute)))
}

// Organizations that can't be read keep the trouble of the ones they hide.
func TestReapKeepsTroubleOfAnOrganizationItCannotSee(t *testing.T) {
	w := newWorld(t)
	w.insert("asb-0123456789-bbbbbbbbbbbb", "other", burst.Deleted)
	w.orgDown = "other"
	_, _ = w.reap(0)
	w.e.Ledger = &countLedger{Store: w.st, noOrgs: true}
	out, _ := w.reap(30 * minute)
	equal(t, "attention", troubles(out), "runner_list other ")
}

// A row whose create was never sent has no VM to wait for.
func TestReapNoTroubleWithoutAVM(t *testing.T) {
	w := newWorld(t)
	r := burst.Row{ID: "aaaaaaaaaaaa", Name: ours, Org: "acme", State: burst.Deleting, StateAt: w.clock, CreatedAt: w.clock, ExpiresAt: w.clock.Add(3 * time.Hour)}
	if err := w.st.InsertBurstVM(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	equal(t, "attention", troubles(w.mustReap(time.Hour)))
}

// GitHub ignores the case of an organization's name.
func TestReapOrganizationsIgnoreCase(t *testing.T) {
	w := newWorld(t)
	w.insert("asb-0123456789-bbbbbbbbbbbb", "ACME", burst.Deleted)
	var asked []string
	w.onListOrg = func(org string) { asked = append(asked, org) }
	caller := []string{"Acme", "acme"}
	if _, err := w.e.Reap(t.Context(), caller); err != nil {
		t.Fatal(err)
	}
	equal(t, "asked", asked, "acme")
	equal(t, "the caller's own", caller, "Acme", "acme")
}

// When every delete hangs, the run still ends in time and says what needs
// attention, and what it did not reach is not taken for gone. The bubble's
// clock moves only while everything waits, so no real time passes.
func TestReapEndsWhenTheCloudHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		var want []string
		w.addRunner("acme", ours, false)
		w.parts["nic/1"] = ours
		want = append(want, "part_delete  nic/1", "runner_delete acme "+ours)
		for i := range 20 {
			name := fmt.Sprintf("asb-0123456789-%012x", i)
			w.addVM(name, w.clock.Add(9*time.Hour))
			want = append(want, "vm_delete  "+name)
		}
		w.partsStuck, w.dropErr = true, errDown
		w.deleteErr = &burst.CloudError{Code: burst.CloudRefused, Definite: true}
		_, _ = w.reap(0)

		w.hangDelete = true
		w.calls = nil
		began := time.Now()
		out, err := w.reap(30 * minute)
		if took := time.Since(began); took != 15*minute || err == nil {
			t.Errorf("it took %s, error %v", took, err)
		}
		if n := len(w.calls); n != 8 {
			t.Errorf("%d deletes were sent, want 8 of 20", n)
		}
		equal(t, "attention", troubles(out), want...)
		equal(t, "deleted", removed(out))

		// Of the VMs that then go, only those 8 can have been ours to report.
		w.hangDelete = false
		clear(w.vms)
		out, _ = w.reap(minute)
		if n := len(out.Deleted); n != 8 {
			t.Errorf("%d VMs reported, want 8", n)
		}
		_ = w.st.Close()
	})
}
