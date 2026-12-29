//go:build !windows

package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

var customS = []string{"linux", "size-s"} // of a runner registered without GitHub's own labels

// heldFixture is idling with the real hold: machine 1 is due for a stop in the
// next minute, and the test is who owns its runners. GitHub answers for their
// group, and for the runs of the repositories in it.
type heldFixture struct {
	*liveFixture
	q           *queueHub
	visibility  string // of the group
	inherited   any    // from the enterprise
	listedGroup int64
	admits      []string // by the group
	tags        []string // the If-None-Match of each request about the group
	same        int      // of those, how many were answered with 304
}

func newHeldFixture(t *testing.T) *heldFixture { return newHeldFixtureN(t, 2) }

// newHeldFixtureN has n machines. All but the last are due.
func newHeldFixtureN(t *testing.T, n int) *heldFixture {
	t.Helper()
	l := idlingN(t, n)
	h := &heldFixture{liveFixture: l, q: &queueHub{runs: map[string][]*hubRun{}, remaining: 1 << 20, byCreated: true},
		visibility: "selected", inherited: false, listedGroup: 7, admits: []string{"acme/web"}}
	l.hub(func() {
		l.runs = h.q
		for i := range n - 1 {
			l.labels[i] = customS
		}
		l.gh.own = map[int64]bool{}
		l.gh.groups = func(w http.ResponseWriter, r *http.Request) {
			body := map[string]any{"total_count": 1, "runner_groups": []any{map[string]any{"id": h.listedGroup, "name": "ci", "visibility": h.visibility, "inherited": h.inherited}}}
			if strings.HasSuffix(r.URL.Path, "/repositories") {
				repos := []any{}
				for i, name := range h.admits {
					repos = append(repos, map[string]any{"id": i + 1, "full_name": name})
				}
				body = map[string]any{"total_count": len(repos), "repositories": repos}
			}
			tag, etag := r.Header.Get("If-None-Match"), fmt.Sprintf(`"%s %v"`, r.URL.Path, body)
			h.tags = append(h.tags, tag)
			w.Header().Set("ETag", etag)
			if tag == etag {
				h.same++
				w.WriteHeader(http.StatusNotModified)
				return
			}
			testJSON(t, w, body)
		}
	})
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxHeld = max(1, n-1) })
	l.sync()
	l.e.srv.scaler.holdOf, l.e.srv.scaler.noHold = l.e.srv.openHold, l.e.srv.holdsPaused
	return h
}

// admit lets the group's runners be used by these repositories, all watched.
func (h *heldFixture) admit(repos ...string) {
	h.t.Helper()
	h.hub(func() { h.admits = repos })
	h.also = slices.DeleteFunc(slices.Clone(repos), func(r string) bool { return r == "acme/web" })
	h.e.watch(repos...)
}

// queueEvery sets how often the waiting jobs are read.
func (h *heldFixture) queueEvery(d time.Duration) {
	h.t.Helper()
	if err := h.e.st.PutSetting(h.t.Context(), store.SettingQueueIntervalS, int(d/time.Second)); err != nil {
		h.t.Fatal(err)
	}
}

// stored is a job of acme/web that fits machine 1 and that GitHub's lists do not
// show, as an earlier read stored it. runner 0: none has it or had it.
func (h *heldFixture) stored(status, conclusion string, runner int64) {
	h.t.Helper()
	id := h.job(status, "", 0)
	h.exec(`UPDATE jobs SET labels_json = '["linux","size-s"]', conclusion = ?, runner_id = NULLIF(?, 0) WHERE id = ?`, conclusion, runner, id)
}

// turn lets a minute pass: what the agents say, the sync, a decision, and a read
// for the holds.
func (h *heldFixture) turn() {
	h.t.Helper()
	h.minute()
	h.follow()
}

// cost is how many requests GitHub got while do ran, and how many of them it
// counts: an answer that nothing changed is free.
func (h *heldFixture) cost(do func()) (sent, counted int) {
	h.t.Helper()
	free := func() int {
		_, same, _ := h.q.counts()
		h.hub(func() { same += h.same })
		return same
	}
	was, before := free(), h.asked()
	do()
	sent = h.asked() - before
	return sent, sent - (free() - was)
}

func (h *heldFixture) follow() {
	h.t.Helper()
	if err := h.e.srv.followHolds(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
	h.e.srv.Wait()
}

// hold is the newest hold of machine 1, closed or not.
func (h *heldFixture) hold() (id int64, phase string, why holdReason) {
	h.t.Helper()
	var reason string
	if err := h.e.st.DB.QueryRow(`SELECT id, phase, reason FROM scaler_holds WHERE machine_id = ? ORDER BY id DESC LIMIT 1`, h.id[0]).Scan(&id, &phase, &reason); err != nil {
		h.t.Fatal(err)
	}
	return id, phase, readHoldReason(reason)
}

func (h *heldFixture) wantHold(phase string, want holdWhy) {
	h.t.Helper()
	_, got, reason := h.hold()
	if got != phase || reason.Why != want.Why || reason.Detail != want.Detail {
		h.t.Fatalf("the hold is %s, ended by %q %q; want %s, %+v", got, reason.Why, reason.Detail, phase, want)
	}
}

// waits is what the hold waits for, and since when the labels are off.
func (h *heldFixture) waits() (why holdWhy, off time.Time) {
	h.t.Helper()
	id, _, _ := h.hold()
	w := h.e.srv.scaler.holds.watch[id]
	if w == nil {
		h.t.Fatal("nothing is known of the hold")
	}
	return h.e.srv.holdWaitsFor(id, h.e.now()), w.off
}

// asks lets machine 1 be due, and its hold be asked for.
func (h *heldFixture) asks() {
	h.t.Helper()
	for range 4 {
		h.turn()
		if holds, err := h.e.st.ScalerHolds(h.t.Context()); err != nil {
			h.t.Fatal(err)
		} else if len(holds) > 0 {
			return
		}
	}
	h.t.Fatalf("no hold was asked for: %+v", h.e.srv.scaler.holds.refused)
}

// relabels is the owner of machine 1's runners changing their labels.
func (h *heldFixture) relabels(labels []string) {
	h.hub(func() { h.labels[0] = labels })
}

// held is a machine whose labels are off, as the last read showed it.
func (h *heldFixture) held() (off time.Time) {
	h.t.Helper()
	h.asks()
	h.relabels(stopHeld)
	h.turn()
	why, off := h.waits()
	if why.Why != "" || off.IsZero() {
		h.t.Fatalf("with the labels off it waits for %+v, off since %v", why, off)
	}
	return off
}

// stops lets time pass until the stop is sent, n minutes at most, and returns
// when that was.
func (h *heldFixture) stops(n int) (at time.Time) {
	h.t.Helper()
	for range n {
		if h.turn(); len(h.az.calls()) > 0 {
			break
		}
	}
	h.wantSent("deallocate 1")
	rows := h.auto()
	if len(rows) != 1 || rows[0].SentAt == nil {
		h.t.Fatalf("sent: %+v", rows)
	}
	return *rows[0].SentAt
}

// The whole way of one stop. A hold is asked for with the labels of a read right
// before. Nothing is sent while job labels are on, nor in the first 300 s after a
// whole read first showed them off. Then the machine is stopped, once. Its
// runners are let go when the stop is over, and the hold is closed when GitHub
// shows every label again.
func TestStopNeedsProvenHold(t *testing.T) {
	h := newHeldFixture(t)
	h.asks()
	holds, err := h.e.st.ScalerHolds(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if r := holds[0].Roster; len(holds) != 1 || holds[0].MachineID != h.id[0] || len(r) != 1 || r[0].Scope != "acme" || r[0].ID != 101 || r[0].Name != "build-1-a" || !slices.Equal(r[0].Labels, customS) {
		t.Fatalf("asked for %+v", holds)
	}
	for range 3 {
		h.turn()
		if why, off := h.waits(); why != (holdWhy{holdLabelsOn, "build-1-a"}) || !off.IsZero() {
			t.Fatalf("with its labels on it waits for %+v", why)
		}
	}
	if got := h.refusal(0, "stop"); got != refusedNoHold {
		t.Fatalf("meanwhile the stop is refused for %q", got)
	}
	h.relabels(stopHeld)
	h.turn()
	_, off := h.waits()
	if off.IsZero() {
		t.Fatal("the labels are not off")
	}
	if after := h.stops(8).Sub(off); after < scaler.StopHoldWait || after > 7*time.Minute {
		t.Fatalf("sent %v after the labels were off", after)
	}

	h.off(0)
	h.turn()
	h.wantHold(store.HoldRelease, holdWhy{holdStopped, ""})
	h.turn()
	h.wantHold(store.HoldRelease, holdWhy{holdStopped, ""}) // its labels are not back
	h.relabels([]string{"SIZE-S", "linux", "new"})
	h.turn()
	h.wantHold(store.HoldClosed, holdWhy{holdStopped, ""})
	h.wantSent("deallocate 1")
}

// A dry run decides as before: it holds no machine, and reads nothing for that.
func TestDryRunHoldsNothing(t *testing.T) {
	h := newHeldFixture(t)
	h.live(false, false)
	for range 4 {
		h.minute()
		if sent, _ := h.cost(h.follow); sent != 0 {
			t.Errorf("GitHub was asked %d times", sent)
		}
	}
	h.wantRows("stop 2 held", "stop 1") // its owner holds the other one
	h.wantSent()
	if holds, err := h.e.st.ScalerHolds(t.Context()); err != nil || len(holds) != 0 {
		t.Errorf("holds %+v, %v", holds, err)
	}
}

// What comes during the wait. Whatever could lose a job ends the hold at once,
// and the reason says it: the owner puts the labels back. What only leaves a gap
// in the proof lets the 300 s begin again.
func TestHoldDuringTheWait(t *testing.T) {
	const web, api2 = "acme/web", "acme/api"
	job := func(runStatus string, labels []string, status string) func(h *heldFixture) {
		return func(h *heldFixture) { h.q.add(web, 50, h.e.now(), runStatus, labels, status) }
	}
	gaveUp := func(h *heldFixture, at time.Time) { // a job that fits, by GitHub's clock
		hr := h.q.add(web, 50, at, "completed", customS, "completed")
		hr.jobs[0].Conclusion, hr.jobs[0].Completed = "cancelled", &at
	}
	gh := func(f func(h *heldFixture)) func(h *heldFixture) {
		return func(h *heldFixture) { h.hub(func() { f(h) }) }
	}
	for name, c := range map[string]struct {
		event func(h *heldFixture)
		ends  holdWhy
	}{
		"a job that fits":          {job("queued", customS, "queued"), holdWhy{holdJobWaits, web}},
		"a job without labels":     {job("queued", nil, "queued"), holdWhy{holdJobWaits, web}},
		"a job for stop-hold":      {job("queued", stopHeld, "queued"), holdWhy{holdJobWaits, web}},
		"waits for an approval":    {job("waiting", customS, "waiting"), holdWhy{holdApproval, web}},
		"in the second repository": {func(h *heldFixture) { h.q.add(api2, 50, h.e.now(), "queued", customS, "queued") }, holdWhy{holdJobWaits, api2}},
		"given up by GitHub":       {func(h *heldFixture) { gaveUp(h, h.e.now()) }, holdWhy{holdJobEnded, web}},
		"given up, and GitHub's clock is a minute behind": {func(h *heldFixture) {
			holds, err := h.e.st.ScalerHolds(h.t.Context())
			if err != nil {
				h.t.Fatal(err)
			}
			gaveUp(h, holds[0].Since.Add(-60*time.Second))
		}, holdWhy{holdJobEnded, web}},
		"busy at GitHub":                            {gh(func(h *heldFixture) { h.gh.busy[101] = true }), holdWhy{holdRunnerBusy, "build-1-a"}},
		"gone from GitHub":                          {gh(func(h *heldFixture) { h.gh.gone[101] = true }), holdWhy{holdRunnerNew, "build-1-a"}},
		"a label of its own":                        {gh(func(h *heldFixture) { h.gh.own[101] = true }), holdWhy{holdOwnLabels, "build-1-a"}},
		"the group is open":                         {gh(func(h *heldFixture) { h.visibility = "all" }), holdWhy{holdGroupOpen, "ci"}},
		"one repository more that nobody reads":     {gh(func(h *heldFixture) { h.admits = append(h.admits, "acme/docs") }), holdWhy{holdNotWatched, "acme/docs"}},
		"the jobs are read every two minutes":       {func(h *heldFixture) { h.queueEvery(2 * time.Minute) }, holdWhy{holdQueueSlow, ""}},
		"the clock is from before it was asked for": {func(h *heldFixture) { h.e.advance(-10 * time.Minute) }, holdWhy{holdClockBack, ""}},
		"a job that only the store knows": {func(h *heldFixture) {
			h.stored("queued", "", 0)
		}, holdWhy{holdJobWaits, web}},
		"one that ended with no runner": {func(h *heldFixture) {
			h.stored("completed", "", 0)
		}, holdWhy{holdJobEnded, web}},
		"one that ended on it": {func(h *heldFixture) {
			h.stored("completed", "", 101)
		}, holdWhy{holdRunnerBusy, web}},
		"stops are off": {func(h *heldFixture) { h.live(false, true) }, holdWhy{holdSwitchedOff, ""}},
		"it is needed": {func(h *heldFixture) {
			h.set(func(s *api.ScalerSettings) {
				h.setUp(s)
				s.StopEnabled, s.StartEnabled, s.MinOn = true, true, []api.ScalerMinOn{{Labels: customS, On: 2}}
			})
		}, holdWhy{holdNotWanted, scaler.MinOn}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.admit(web, api2)
			h.held()
			h.turn()
			c.event(h)
			h.turn()
			h.wantHold(store.HoldRelease, c.ends)
			for range 8 {
				h.turn()
			}
			h.wantSent()
		})
	}
	for name, c := range map[string]struct {
		event, undo func(h *heldFixture)
		why         holdWhy
	}{
		"a job that does not fit": {job("queued", []string{"docs"}, "queued"), nil, holdWhy{}},
		"a label is back": {func(h *heldFixture) { h.relabels(customS) }, func(h *heldFixture) { h.relabels(stopHeld) },
			holdWhy{holdLabelsOn, "build-1-a"}},
		"no label at all": {func(h *heldFixture) { h.relabels([]string{}) }, func(h *heldFixture) { h.relabels(stopHeld) },
			holdWhy{holdNoLabel, "build-1-a"}},
		"the runs can't be read": {
			func(h *heldFixture) {
				h.q.edit(func() { h.q.fail = func(p string) bool { return p == "/repos/acme/web/actions/runs" } })
			},
			func(h *heldFixture) { h.q.edit(func() { h.q.fail = nil }) }, holdWhy{holdReadFailed, web}},
		"the second repository can't be read": {
			func(h *heldFixture) {
				h.q.edit(func() { h.q.fail = func(p string) bool { return strings.HasPrefix(p, "/repos/"+api2) } })
			},
			func(h *heldFixture) { h.q.edit(func() { h.q.fail = nil }) }, holdWhy{holdReadFailed, api2}},
		"GitHub is down": {gh(func(h *heldFixture) { h.gh.down = true }), gh(func(h *heldFixture) { h.gh.down = false }), holdWhy{holdReadFailed, "acme"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.admit(web, api2)
			off := h.held()
			h.turn()
			c.event(h)
			h.turn()
			why, now := h.waits()
			if why != c.why || now.IsZero() != (c.undo != nil) {
				t.Fatalf("it waits for %+v, off since %v; want %+v", why, now, c.why)
			}
			if c.undo != nil {
				c.undo(h)
				h.turn()
				if why, now = h.waits(); why.Why != "" || !now.After(off) {
					t.Fatalf("then it waits for %+v, off since %v", why, now)
				}
				off = now
			}
			if after := h.stops(8).Sub(off); after < scaler.StopHoldWait || after > 7*time.Minute {
				t.Errorf("sent %v after the labels were off", after)
			}
		})
	}
}
