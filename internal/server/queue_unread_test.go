package server

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// holds is the reason no machine may be stopped now.
func (e *queueEnv) holds() string {
	e.Helper()
	return store.QueueHoldsStops(e.status().Queue, e.now)
}

// lists notes that a fast read got the lists of open runs of repos at at, as
// the store has it, without a request.
func (e *queueEnv) lists(at time.Duration, repos ...string) {
	e.Helper()
	if err := e.s.Store.SaveQueueLists(e.Context(), e.t0.Add(at), false, repos, nil); err != nil {
		e.Fatal(err)
	}
}

// appPace gives the fast read the App token's room: 3,000 requests an hour,
// every 60 s, 50 a read.
func (e *queueEnv) appPace() {
	e.Helper()
	e.s.jobs.requestLimit = 3000
	e.hub.edit(func() { e.hub.remaining = 1 << 20 })
	if err := e.s.Store.PutSetting(e.Context(), store.SettingQueueIntervalS, 60); err != nil {
		e.Fatal(err)
	}
}

// touch gives the run a new state on GitHub.
func (h *queueHub) touch(at time.Time, runs ...*hubRun) {
	h.edit(func() {
		for _, hr := range runs {
			hr.run.Updated = at
		}
	})
}

// More new runs than one read reaches: the read succeeds, says how many it
// did not get to, and no machine is stopped until they are all read.
func TestUnreadRunsHoldStops(t *testing.T) {
	burst := func(t *testing.T) *queueEnv {
		e := queueTest(t, "acme/web")
		e.lists(0, "acme/web")
		if why := e.holds(); why != "" {
			t.Fatalf("after a full sync and the lists no stop is allowed: %s", why)
		}
		for i := range 30 {
			e.hub.add("acme/web", int64(i+1), e.t0.Add(time.Minute), "queued", selfHosted, "queued")
		}
		e.read(2 * time.Minute)
		if q := e.status().Queue; q.Failed || q.Stale || !q.ReadAt.Equal(e.now) || q.RunsUnread < 15 || q.ListCapped || q.NeverSynced || e.holds() == "" {
			t.Fatalf("after a read that did not reach every run: %+v, stops held: %q", q, e.holds())
		}
		if len(e.queue().Ready) == 0 {
			t.Fatal("the jobs it did read call for no start")
		}
		return e
	}
	t.Run("the next reads", func(t *testing.T) {
		e := burst(t)
		// The runs read first go on waiting, and their state moves: they come
		// after those never read.
		seen := []int{e.status().Queue.RunsUnread}
		for i := 2; i <= 3; i++ {
			e.read(time.Duration(i) * 2 * time.Minute)
			seen = append(seen, e.status().Queue.RunsUnread)
		}
		if seen[len(seen)-1] != 0 || e.holds() != "" || len(e.queue().Ready) != 30 {
			t.Fatalf("runs unread after each read: %v, stops held: %q", seen, e.holds())
		}
	})
	t.Run("a full sync", func(t *testing.T) {
		e := burst(t)
		e.now = e.now.Add(time.Minute)
		e.full()
		if q := e.status().Queue; q.RunsUnread != 0 || e.holds() != "" {
			t.Fatalf("after a full sync: %+v, %q", q, e.holds())
		}
	})
	t.Run("a list cut at the page limit", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		e.hub.add("acme/web", 1, e.t0.Add(time.Minute), "queued", selfHosted, "queued")
		e.hub.edit(func() { e.hub.morePages = true })
		e.appPace()
		e.read(time.Minute)
		if q := e.status().Queue; q.Failed || !q.ListCapped || q.RunsUnread != 0 || e.holds() == "" {
			t.Fatalf("after a cut list: %+v, %q", q, e.holds())
		}
		e.hub.edit(func() { e.hub.morePages = false })
		e.hub.add("acme/web", 2, e.t0.Add(90*time.Second), "queued", selfHosted, "queued") // or it is a 304 with the old link
		e.hub.add("acme/web", 3, e.t0.Add(90*time.Second), "in_progress", selfHosted, "in_progress")
		for i, held := range heldStatuses {
			e.hub.add("acme/web", int64(4+i), e.t0.Add(90*time.Second), held, selfHosted, held)
		}
		e.read(2 * time.Minute)
		if q := e.status().Queue; q.ListCapped || e.holds() != "" {
			t.Fatalf("after a whole one: %+v, %q", q, e.holds())
		}
	})
}

// GitHub does not promise that a run's updated_at moves when one of its jobs
// is queued. A run whose jobs were read over 90 s before the queue was may have
// such a job, so it holds every stop until it is read, whatever it was that
// left it out.
func TestRunReadLongBeforeTheQueueHoldsStops(t *testing.T) {
	const jobs = "/repos/acme/web/actions/runs/1/jobs"
	// startIn has run 1 get a queued job at 1 minute that its updated_at does
	// not show, beside n runs that a full sync read at t0 as well.
	startIn := func(t *testing.T, e *queueEnv, n int) (_ *queueEnv, others []*hubRun) {
		hidden := e.hub.add("acme/web", 1, e.t0, "in_progress", selfHosted, "in_progress")
		for i := range n {
			others = append(others, e.hub.add("acme/web", int64(100+i), e.t0, "in_progress", selfHosted, "queued"))
		}
		e.full()
		e.lists(0, "acme/web")
		if q := e.status().Queue; q.RunsUnread != 0 || e.holds() != "" {
			t.Fatalf("after the full sync and the lists: %+v, %q", q, e.holds())
		}
		e.hub.edit(func() {
			hidden.jobs = append(hidden.jobs, github.Job{ID: 19, Attempt: 1, Name: "gpu", Status: "queued", Created: e.t0.Add(time.Minute), Labels: []string{"self-hosted", "gpu"}})
			e.hub.paths = nil
		})
		return e, others
	}
	start := func(t *testing.T, n int) (*queueEnv, []*hubRun) { return startIn(t, newQueueEnv(t, "acme/web"), n) }
	asked := func(e *queueEnv) (yes bool) {
		e.hub.edit(func() {
			yes = slices.ContainsFunc(e.hub.paths, func(p string) bool { return strings.HasPrefix(p, jobs) })
		})
		return yes
	}
	// held: the read at at is fresh and a success, run 1 alone is unread, and
	// no stop is allowed. oldLists: no fast read got the lists either.
	held := func(t *testing.T, e *queueEnv, at time.Duration, oldLists bool) {
		t.Helper()
		if q := e.status().Queue; q.Failed || q.Stale || q.ListCapped != oldLists || !q.ReadAt.Equal(e.t0.Add(at)) || q.RunsUnread != 1 || e.holds() == "" {
			t.Fatalf("a queued job nobody knows of: %+v, stops held: %q", q, e.holds())
		}
	}
	read := func(t *testing.T, e *queueEnv) {
		t.Helper()
		known := slices.ContainsFunc(e.queue().Ready, func(j routing.Job) bool { return j.ID == 19 })
		if q := e.status().Queue; q.RunsUnread != 0 || e.holds() != "" || !known {
			t.Fatalf("once the run is read: %+v, stops held: %q, job known: %t", q, e.holds(), known)
		}
	}
	t.Run("a fast read cut at its request cap", func(t *testing.T) {
		// 13 requests a read: the five lists, each read for the first time, and
		// 8 runs that changed.
		e, others := start(t, 8)
		e.s.jobs.requestLimit = 400
		for _, hr := range others {
			e.hub.start(hr, 0, e.t0.Add(90*time.Second))
		}
		e.read(2 * time.Minute)
		if asked(e) {
			t.Fatal("the read got to run 1")
		}
		held(t, e, 2*time.Minute, false)
		e.read(4 * time.Minute)
		read(t, e)
	})
	t.Run("a fast read cut at its deadline", func(t *testing.T) {
		e, others := start(t, queueParallel) // read together, before run 1
		for _, hr := range others {
			e.hub.start(hr, 0, e.t0.Add(90*time.Second))
		}
		e.hub.edit(func() {
			e.hub.tick = func(path string) {
				if strings.Contains(path, "/runs/100/jobs") {
					e.pass(queueReadTime(2 * time.Minute))
				}
			}
		})
		e.read(2 * time.Minute)
		if asked(e) {
			t.Fatal("the read got to run 1")
		}
		held(t, e, 2*time.Minute, false)
		e.hub.edit(func() { e.hub.tick = nil })
		e.read(4 * time.Minute)
		read(t, e)
	})
	t.Run("a full sync alone", func(t *testing.T) {
		// With an allowance of its own: a login's full sync pauses with the fast read.
		e, _ := startIn(t, newOwnQueueEnv(t, "acme/web"), 0)
		e.hub.edit(func() { e.hub.remaining = 1500 }) // under the fast read's floor
		e.now = e.t0.Add(2 * time.Minute)
		e.full()
		if asked(e) {
			t.Fatal("the full sync read run 1")
		}
		held(t, e, 2*time.Minute, true)
		e.read(3 * time.Minute)
		if q := e.status().Queue; q.PauseReason == "" || asked(e) {
			t.Fatalf("the fast read is not paused: %+v", q)
		}
		e.now = e.t0.Add(16 * time.Minute) // past jobsReread, with few requests left
		e.full()
		if q := e.status().Queue; q.RunsUnread != 0 || !q.ListCapped || e.holds() == "" {
			t.Fatalf("the full sync read the run, not the lists: %+v, stops held: %q", q, e.holds())
		}
		e.lists(16*time.Minute, "acme/web")
		read(t, e)
	})
	t.Run("a 404 for the job list", func(t *testing.T) {
		e, _ := start(t, 0)
		e.hub.edit(func() { e.hub.missing = func(path string) bool { return path == jobs } })
		e.read(2 * time.Minute)
		if !asked(e) {
			t.Fatal("the read did not ask for run 1")
		}
		held(t, e, 2*time.Minute, false)
		e.hub.edit(func() { e.hub.missing = nil })
		e.read(4 * time.Minute)
		read(t, e)
	})
}

// No machine is stopped on data over 90 s old at the moment of asking, however
// new the queue read is, and the value read earlier says so when asked again.
func TestStopsAreHeldOnDataOver90sOldNow(t *testing.T) {
	// check: the read at 2 minutes left something out that was read at 1.
	check := func(t *testing.T, e *queueEnv) {
		t.Helper()
		e.now = e.t0.Add(2*time.Minute + 28*time.Second)
		q := e.status().Queue
		if q.Failed || q.Stale || q.RunsUnread != 0 || q.ListCapped || !q.ReadAt.Equal(e.t0.Add(2*time.Minute)) {
			t.Fatalf("the read at 2 minutes: %+v", q)
		}
		for _, tc := range []struct {
			at   time.Duration
			held bool
		}{{88 * time.Second, false}, {90 * time.Second, false}, {91 * time.Second, true}, {140 * time.Second, true}} { // read_at is 80 s old at the last
			if why := store.QueueHoldsStops(q, e.t0.Add(time.Minute+tc.at)); (why != "") != tc.held {
				t.Errorf("asked %s after the older read: %q, want held %t", tc.at, why, tc.held)
			}
		}
		e.now = e.t0.Add(2*time.Minute + 31*time.Second)
		if e.holds() == "" {
			t.Error("a value read later allows the stop")
		}
	}
	t.Run("a list that waits its turn", func(t *testing.T) {
		e := queueTest(t, "acme/web", "acme/api")
		e.appPace()
		e.read(time.Minute)
		e.hub.edit(func() {
			e.hub.tick = func(path string) {
				if strings.Contains(path, "status=") {
					e.pass(2500 * time.Millisecond) // one repository's lists take over half the read
				}
			}
		})
		e.read(2 * time.Minute)
		check(t, e)
	})
	t.Run("a run not reached", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		e.appPace()
		e.hub.add("acme/web", 1, e.t0, "in_progress", selfHosted, "in_progress")
		var changed []*hubRun // read together, before run 1
		for i := range queueParallel {
			changed = append(changed, e.hub.add("acme/web", int64(2+i), e.t0, "in_progress", selfHosted, "queued"))
		}
		e.read(time.Minute)
		for _, hr := range changed {
			e.hub.start(hr, 0, e.t0.Add(90*time.Second))
		}
		e.hub.edit(func() {
			e.hub.tick = func(path string) {
				if strings.Contains(path, "/runs/2/jobs") {
					e.pass(queueReadTime(time.Minute))
				}
			}
		})
		e.read(2 * time.Minute)
		check(t, e)
	})
	t.Run("unknown", func(t *testing.T) {
		at := jobTestNow
		if store.QueueHoldsStops(nil, at) == "" || store.QueueHoldsStops(&api.QueueRead{ReadAt: &at}, at) == "" {
			t.Error("a value that says nothing of the reads behind it allows a stop")
		}
	})
}

// A full sync confirms an unchanged run without reading its jobs, so it does
// not put off the next fast read: that run would pass 90 s until then (#659).
func TestAFullSyncDoesNotPostponeTheFastRead(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.appPace()
	e.hub.add("acme/web", 1, e.t0, "in_progress", selfHosted, "in_progress")
	e.read(time.Minute)
	last := time.Now().Add(-30 * time.Second) // that read's start, on the poll loop's clock
	e.s.jobs.queueStart = last
	e.now = e.t0.Add(90 * time.Second)
	e.full()
	if !e.status().Queue.ReadAt.Equal(e.now) {
		t.Fatal("the full sync is no queue read")
	}
	next := time.Minute + queueDue(e.s.jobs.queueStart, time.Minute).Sub(last)
	if next != 2*time.Minute {
		t.Errorf("the fast read after the one at 1m0s comes at %s, want 2m0s", next.Round(time.Second))
	}
	for at := 91 * time.Second; at < 3*time.Minute; at += time.Second {
		if at >= next {
			e.read(at)
			next = at + time.Minute
		}
		e.now = e.t0.Add(at)
		if why := e.holds(); why != "" {
			t.Fatalf("stops held at %s: %s", at, why)
		}
	}
}

// A full sync lists the runs created in the last 24 hours only, so it misses an
// older one that was started again. With no fast read for over 90 s, stops are
// held however new the full sync is (#659).
func TestAFullSyncDoesNotReadTheListsOfOpenRuns(t *testing.T) {
	e := queueTest(t, "acme/web")
	if q := e.status().Queue; q.NeverSynced || !q.ListCapped || e.holds() == "" {
		t.Fatalf("a full sync alone: %+v, stops held: %q", q, e.holds())
	}
	e.read(time.Minute)
	for _, tc := range []struct {
		at   time.Duration
		held bool
	}{{2 * time.Minute, false}, {3 * time.Minute, true}} {
		e.now = e.t0.Add(tc.at)
		e.full()
		if q := e.status().Queue; q.Stale || q.RunsUnread != 0 || !q.ReadAt.Equal(e.now) || q.ListCapped != tc.held || (e.holds() != "") != tc.held {
			t.Fatalf("a full sync at %s, the lists read at 1m0s: %+v, stops held: %q", tc.at, q, e.holds())
		}
	}
	e.read(3*time.Minute + 30*time.Second)
	if q := e.status().Queue; q.ListCapped || e.holds() != "" {
		t.Fatalf("after the next fast read: %+v, stops held: %q", q, e.holds())
	}
}

// The App token's pace: 120 runs at once are all read by the third read, while
// runs read before them go on changing.
func TestUnreadRunsFallToZeroAfterABurst(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.appPace()
	var old []*hubRun
	for i := range 10 {
		old = append(old, e.hub.add("acme/web", int64(i+1), e.t0, "in_progress", selfHosted, "in_progress"))
	}
	e.read(time.Minute)
	for i := range 120 {
		e.hub.add("acme/web", int64(100+i), e.t0.Add(90*time.Second), "queued", selfHosted, "queued")
	}
	var seen []int
	for i := 2; i <= 5; i++ {
		e.hub.touch(e.t0.Add(time.Duration(i)*time.Minute), old...)
		e.read(time.Duration(i) * time.Minute)
		seen = append(seen, e.status().Queue.RunsUnread)
	}
	t.Logf("runs unread after each read: %v", seen)
	if seen[0] == 0 || seen[len(seen)-1] != 0 || e.holds() != "" {
		t.Fatalf("runs unread after each read: %v, stops held: %q", seen, e.holds())
	}
}

// Steady traffic at the App token's pace, on two repositories: every run is read
// when a read ends. A run has 5 jobs of 4 minutes that start one after the
// other, 40 s apart, and its updated_at moves at every read as long as it runs,
// so every run costs a request a minute. It takes 8 minutes until as many runs
// end as begin; half an hour is judged after 10. AGENTSMITH_MEASURE=1 also
// measures traffic that is too much, for the figures in SPEC.md §3.1.
func TestUnreadRunsUnderSteadyTraffic(t *testing.T) {
	const warmUp, judged = 10, 30 // minutes, and reads
	for _, tc := range []struct {
		perHour int
		limit   int // requests an hour, a sixtieth of it a read
		checked bool
	}{
		{300, 3000, true}, // three times the busiest hour measured
		{240, 2700, true}, // while the scaler may start machines
		{225, 2550, true}, // while it may stop them
		{300, 2700, false}, {360, 3000, false}, {420, 3000, false}, {480, 3000, false},
	} {
		t.Run(fmt.Sprintf("%d runs an hour, %d requests a read", tc.perHour, tc.limit/60), func(t *testing.T) {
			if !tc.checked && os.Getenv("AGENTSMITH_MEASURE") == "" {
				t.Skip("measured only: set AGENTSMITH_MEASURE=1")
			}
			t.Parallel() // each case has its own server, GitHub and clock
			e := queueTest(t, "acme/web", "acme/api")
			e.appPace()
			e.s.jobs.requestLimit = tc.limit
			type live struct {
				hr      *hubRun
				created time.Duration
			}
			rnd := rand.New(rand.NewPCG(1, 2))
			var starts []time.Duration
			for range tc.perHour * (warmUp + judged) / 60 {
				starts = append(starts, time.Duration(rnd.Int64N(int64((warmUp+judged)*time.Minute))))
			}
			slices.Sort(starts)
			var open []*live
			zero, most, paused, id, held := 0, 0, 0, int64(0), 0
			for m := 1; m <= warmUp+judged; m++ {
				at := time.Duration(m) * time.Minute
				for len(starts) > 0 && starts[0] <= at {
					id++
					open = append(open, &live{e.hub.add([]string{"acme/web", "acme/api"}[id%2], id, e.t0.Add(starts[0]), "queued", selfHosted, "queued", "queued", "queued", "queued", "queued"), starts[0]})
					starts = starts[1:]
				}
				open = slices.DeleteFunc(open, func(l *live) bool {
					done := 0
					e.hub.edit(func() {
						for i := range l.hr.jobs {
							j := &l.hr.jobs[i]
							start := l.created + 20*time.Second + time.Duration(i)*40*time.Second
							end := start + 4*time.Minute
							if start <= at && j.Status == "queued" {
								s := e.t0.Add(start)
								j.Status, j.Started, l.hr.run.Status, l.hr.run.Updated = "in_progress", &s, "in_progress", s
							}
							if end <= at {
								if j.Status != "completed" {
									s := e.t0.Add(end)
									j.Status, j.Conclusion, j.Completed, l.hr.run.Updated = "completed", "success", &s, s
								}
								done++
							}
						}
						l.hr.run.Updated = e.t0.Add(at)
						if done == len(l.hr.jobs) {
							l.hr.run.Status, l.hr.run.Conclusion = "completed", "success"
						}
					})
					return done == len(l.hr.jobs)
				})
				e.read(at)
				q := e.status().Queue
				if q.PauseReason != "" {
					paused++
				}
				if m > warmUp {
					if most = max(most, q.RunsUnread); q.RunsUnread == 0 && q.PauseReason == "" {
						zero++
					}
					if store.QueueHoldsStops(q, e.now) != "" {
						held++
					}
				}
			}
			t.Logf("%d runs an hour, %d requests a read: none unread after %d of %d reads, at most %d unread, stops held after %d, %d reads paused at the cap", tc.perHour, tc.limit/60, zero, judged, most, held, paused)
			if tc.checked && (zero < judged || held > 0) {
				t.Errorf("runs left unread or stops held")
			}
		})
	}
}

// 90 open runs at 0.3 s a request (#660): one read reaches them all, so no stop
// is held at any second between the reads.
func TestNinetyOpenRunsAreReadInTime(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.appPace()
	const runs = 92 // full groups
	for i := range runs {
		e.hub.add("acme/web", int64(i+1), e.t0, "in_progress", selfHosted, "in_progress", "queued")
	}
	for i := 1; e.status().Queue.RunsUnread > 0 || i < 3; i++ { // the first reads are cut at their requests
		e.read(time.Duration(i) * time.Minute)
	}
	e.slow(300 * time.Millisecond)
	for i := 5; i <= 7; i++ {
		start := time.Duration(i) * time.Minute
		if i > 5 {
			for at := e.now; at.Before(e.t0.Add(start)); at = at.Add(time.Second) {
				if e.now = at; e.holds() != "" {
					t.Fatalf("%s after the first sync: stops held: %s", at.Sub(e.t0), e.holds())
				}
			}
		}
		e.hub.edit(func() { e.hub.paths = nil })
		e.read(start)
		took := e.now.Sub(e.t0.Add(start))
		if q := e.status().Queue; e.hub.jobReads() != runs || q.RunsUnread != 0 || took > 10*time.Second {
			t.Fatalf("%d of %d runs read in %s: %+v", e.hub.jobReads(), runs, took, q)
		}
		t.Logf("%d open runs read in %s", runs, took)
	}
}

// A run that has finished costs one request while requests are short: it holds
// no stop any more, its jobs count nowhere, and the full sync or a later fast
// read gets them. With requests to spare the same read does.
func TestAFinishedRunCostsOneRequest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		short bool
		later func(e *queueEnv) // what reads the jobs that were left out
	}{
		{"requests to spare", false, (*queueEnv).full},
		{"requests short, then a full sync", true, (*queueEnv).full},
		{"requests short, then a fast read", true, func(e *queueEnv) { e.read(e.now.Sub(e.t0)) }},
	} {
		short := tc.short
		t.Run(tc.name, func(t *testing.T) {
			e := queueTest(t, "acme/web")
			e.s.jobs.requestLimit = 240 // 8 a read
			var ended []*hubRun
			for i := range 3 {
				ended = append(ended, e.hub.add("acme/web", int64(i+1), e.t0, "in_progress", selfHosted, "in_progress", "queued"))
			}
			if short { // four more, which change: with one list and three ended runs, 8
				for i := range 4 {
					ended = append(ended, e.hub.add("acme/web", int64(10+i), e.t0, "in_progress", selfHosted, "in_progress"))
				}
			}
			for i := 1; i <= 3; i++ {
				e.read(time.Duration(i) * 2 * time.Minute)
			}
			if q := e.status().Queue; q.RunsUnread != 0 || len(e.queue().Ready) != 3 {
				t.Fatalf("before they end: %+v", q)
			}
			at := e.t0.Add(7 * time.Minute)
			e.hub.edit(func() {
				for _, hr := range ended[:3] {
					hr.run.Status, hr.run.Conclusion, hr.run.Updated = "completed", "success", at
					for i := range hr.jobs {
						hr.jobs[i].Status, hr.jobs[i].Conclusion, hr.jobs[i].Completed = "completed", "success", &at
					}
				}
				e.hub.paths = nil
			})
			e.hub.touch(at, ended[3:]...)
			e.hub.edit(func() {
				for _, hr := range ended[3:] {
					hr.jobs[0].Name = "changed"
				}
			})
			before, _, _ := e.hub.counts()
			e.read(8 * time.Minute)
			open := func() (n int) {
				if err := e.s.Store.DB.QueryRow(`SELECT COUNT(*) FROM jobs WHERE run_id<10 AND status<>'completed'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			sent, _, _ := e.hub.counts() // without the 304s
			sent -= before
			left, most := 0, 8
			if short {
				left = 6
			}
			if q := e.status().Queue; sent > most || q.RunsUnread != 0 || e.holds() != "" || open() != left {
				t.Fatalf("%d requests %q, %d jobs not read, stops held %q: %+v", sent, e.hub.paths, open(), e.holds(), q)
			}
			totals, err := e.s.Store.OpenJobTotals(t.Context(), e.t0.Add(-time.Hour), e.now)
			if err != nil || totals.Waiting != 0 || totals.Running != len(ended)-3 || len(e.queue().Waiting) != 0 {
				t.Fatalf("their jobs still count: %+v %v", totals, err)
			}
			e.now = e.now.Add(time.Minute)
			tc.later(e)
			if open() != 0 {
				t.Fatalf("%d jobs left", open())
			}
			// Started again, it is an open run like any other.
			e.hub.edit(func() {
				hr := ended[0]
				hr.run.Status, hr.run.Conclusion, hr.run.Attempt, hr.run.Updated = "queued", "", 2, at.Add(3*time.Minute)
				hr.jobs = append(hr.jobs, github.Job{ID: 99, Attempt: 2, Name: "again", Status: "queued", Created: at.Add(3 * time.Minute), Labels: selfHosted})
			})
			e.read(11 * time.Minute)
			if ready := e.queue().Ready; len(ready) != 1 || ready[0].ID != 99 {
				t.Fatalf("started again: %+v", ready)
			}
		})
	}
}

// Finished runs that earlier reads left out are read outside a full sync, and
// only while less than half of the fast read's hour is used. Those that the
// read itself finds to have ended are read in any case.
func TestLeftoverFinishedRunsLeaveHalfOfTheHour(t *testing.T) {
	for name, tc := range map[string]struct {
		used   func(limit int) int
		inSync bool
		left   int // of 3 runs
	}{
		"room":               {func(int) int { return 0 }, false, 0},
		"room for one":       {func(limit int) int { return limit/2 - 1 }, false, 2},
		"half is used":       {func(limit int) int { return limit / 2 }, false, 3},
		"during a full sync": {func(int) int { return 0 }, true, 3},
	} {
		t.Run(name, func(t *testing.T) {
			e := queueTest(t, "acme/web")
			e.appPace()
			var ended []*hubRun
			for i := range 4 {
				ended = append(ended, e.hub.add("acme/web", int64(i+1), e.t0, "in_progress", selfHosted, "in_progress"))
			}
			e.read(time.Minute)
			end := func(at time.Time, runs ...*hubRun) {
				e.hub.edit(func() {
					for _, hr := range runs {
						hr.run.Status, hr.run.Conclusion, hr.run.Updated = "completed", "success", at
						hr.jobs[0].Status, hr.jobs[0].Conclusion, hr.jobs[0].Completed = "completed", "success", &at
					}
				})
			}
			open := func() (n int) {
				if err := e.s.Store.DB.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status<>'completed'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			// The job lists of three can't be read: they are left out.
			end(e.now.Add(time.Second), ended[:3]...)
			e.hub.edit(func() {
				e.hub.fail = func(p string) bool { return strings.HasSuffix(p, "/jobs") && !strings.HasSuffix(p, "/runs/4/jobs") }
			})
			e.read(2 * time.Minute)
			if q := e.status().Queue; open() != 4 || q.Failed || q.RunsUnread != 0 {
				t.Fatalf("%d open jobs, %+v", open(), q)
			}
			end(e.now.Add(time.Second), ended[3])
			e.hub.edit(func() { e.hub.fail = nil })
			e.now = e.t0.Add(3 * time.Minute)
			cred, err := e.s.pollingCredential(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			hour, err := e.s.hourlyLimit(t.Context(), cred)
			if err != nil {
				t.Fatal(err)
			}
			// What this read itself needs: the changed list, the run that left
			// it and its jobs.
			const own = 3
			if err := e.s.editGitHubBudget(t.Context(), cred.BudgetKey, func(b *githubBudget) error {
				b.FastMinutes = map[int64]int{e.now.Add(-30 * time.Minute).Unix(): max(tc.used(cred.queueLimit(hour))-own, 0)}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.s.fastRead(t.Context(), e.now, tc.inSync); err != nil {
				t.Fatal(err)
			}
			if q := e.status().Queue; open() != tc.left || q.Failed || q.PauseReason != "" || e.holds() != "" {
				t.Fatalf("%d runs left, want %d: %+v", open(), tc.left, q)
			}
		})
	}
}

// Nothing was read for almost two hours, in which every run ended. The next full
// sync reads the jobs of all of them, as they hold stops and drains, but a job
// that GitHub never closes is read outside the backfill only once.
func TestAFullSyncReadsEveryEndedRunWithOpenJobs(t *testing.T) {
	const runs = 3 * backfillRequestsPerCycle
	for name, closed := range map[string]bool{"their jobs ended": true, "GitHub never closes the jobs": false} {
		t.Run(name, func(t *testing.T) {
			e := queueTest(t, "acme/web")
			var all []*hubRun
			for i := range runs {
				all = append(all, e.hub.add("acme/web", int64(i+1), e.t0, "in_progress", selfHosted, "in_progress"))
			}
			e.full()
			at := e.t0.Add(5 * time.Minute)
			e.hub.edit(func() {
				for _, hr := range all {
					hr.run.Status, hr.run.Conclusion, hr.run.Updated = "completed", "success", at
					if closed {
						hr.jobs[0].Status, hr.jobs[0].Conclusion, hr.jobs[0].Completed = "completed", "success", &at
					}
				}
			})
			lists := func(after time.Duration) int {
				e.now = e.t0.Add(after)
				e.hub.edit(func() { e.hub.paths = nil })
				e.full()
				return e.hub.jobReads()
			}
			first, second := lists(110*time.Minute), lists(115*time.Minute)
			if first != runs || closed && second != 0 || !closed && (second == 0 || second > backfillRequestsPerCycle) {
				t.Errorf("%d job lists, then %d; want %d, then at most %d", first, second, runs, backfillRequestsPerCycle)
			}
		})
	}
}

// noToken is an App token that can't be used.
type noToken struct{ asked atomic.Int64 }

func (a *noToken) Token(context.Context) (string, any, error) {
	a.asked.Add(1)
	return "", nil, errAppTokenDown
}
func (a *noToken) Unauthorized(context.Context, any) error { return errAppTokenDown }

// Without an App token no finished run and no long wait can be read: the first
// four, or the first, say so, and the rest are not tried.
func TestFinishedRunsStopWithoutAToken(t *testing.T) {
	e := queueTest(t, "acme/web")
	for i := range 3 {
		e.hub.add("acme/web", int64(100+i), e.t0.Add(-12*time.Minute), "waiting", selfHosted, "queued")
	}
	e.full()
	e.now = e.t0.Add(2 * time.Minute)
	cred, err := e.s.pollingCredential(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c := queueCycle{server: e.s, ctx: t.Context(), req: t.Context(), now: e.now, perRead: 50, until: e.now.Add(time.Minute)}
	if c.client, err = e.s.newFastClient(cred, func(int) {}); err != nil {
		t.Fatal(err)
	}
	auth := &noToken{}
	c.client.Auth = auth
	var runs []openRun
	for i := range 3 * queueParallel {
		runs = append(runs, openRun{repo: "acme/web", run: github.Run{ID: int64(i + 1)}, listed: true})
	}
	if c.readEnded(runs) || auth.asked.Load() != queueParallel {
		t.Fatalf("%d requests tried", auth.asked.Load())
	}
	auth.asked.Store(0)
	if c.confirmLongWaits(); auth.asked.Load() != 1 {
		t.Fatalf("%d long waits tried", auth.asked.Load())
	}
}

// GitHub holds a run back, here for an approval, while another of its jobs waits
// for a runner. That job is read at once, also with no request to spare.
func TestARunHeldBackIsReadAtOnce(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.s.jobs.requestLimit = 240 // 8 a read
	held := e.hub.add("acme/web", 1, e.t0, "in_progress", selfHosted, "in_progress")
	var changed []*hubRun // with the two lists that change, 7 requests
	for i := range 5 {
		changed = append(changed, e.hub.add("acme/web", int64(10+i), e.t0, "in_progress", selfHosted, "in_progress"))
	}
	for i := 1; i <= 3; i++ {
		e.read(time.Duration(i) * 2 * time.Minute)
	}
	if q := e.status().Queue; q.RunsUnread != 0 || len(e.queue().Ready) != 0 {
		t.Fatalf("before: %+v", q)
	}
	at := e.t0.Add(7 * time.Minute)
	e.hub.touch(at, append(changed, held)...)
	e.hub.edit(func() {
		held.run.Status = "waiting"
		held.jobs = append(held.jobs, github.Job{ID: 19, Attempt: 1, Name: "gpu", Status: "queued", Created: at, Labels: selfHosted})
		for _, hr := range changed {
			hr.jobs[0].Name = "changed"
		}
	})
	e.read(8 * time.Minute)
	if ready := e.queue().Ready; len(ready) != 1 || ready[0].ID != 19 {
		t.Fatalf("ready %+v: %+v", ready, e.status().Queue)
	}
}

// Four runs are read together. What one of them gets is its own: the others are
// stored.
func TestOneOfFourFails(t *testing.T) {
	const bad = "/repos/acme/web/actions/runs/2/jobs"
	for name, set := range map[string]func(h *queueHub){
		"5xx": func(h *queueHub) { h.fail = func(p string) bool { return p == bad } },
		"404": func(h *queueHub) { h.missing = func(p string) bool { return p == bad } },
	} {
		t.Run(name, func(t *testing.T) {
			e := queueTest(t, "acme/web")
			for i := range queueParallel {
				e.hub.add("acme/web", int64(i+1), e.t0.Add(time.Second), "queued", selfHosted, "queued")
			}
			e.hub.edit(func() { set(e.hub) })
			e.read(time.Minute)
			if q := e.status().Queue; q.Failed || q.RunsUnread != 1 || e.holds() == "" || len(e.queue().Ready) != queueParallel-1 {
				t.Fatalf("%+v, %d ready", q, len(e.queue().Ready))
			}
		})
	}
}

// GitHub refuses the first four job lists: no other request is sent, and the
// read is paused for a minute, not for four failures in a row.
func TestAGroupThatIsRefusedPausesTheRead(t *testing.T) {
	e := queueTest(t, "acme/web")
	for i := range 3 * queueParallel {
		e.hub.add("acme/web", int64(i+1), e.t0.Add(time.Second), "queued", selfHosted, "queued")
	}
	e.hub.edit(func() { e.hub.refuse = func(p string) bool { return strings.HasSuffix(p, "/jobs") }; e.hub.paths = nil })
	e.read(time.Minute)
	if n := e.hub.jobReads(); n < 1 || n > queueParallel {
		t.Fatalf("%d job lists asked for", n)
	}
	e.hub.edit(func() { e.hub.refuse, e.hub.paths = nil, nil })
	e.read(time.Minute + 30*time.Second)
	if q := e.status().Queue; q.PauseReason != api.GitHubPauseRetry || !q.PausedUntil.Equal(e.t0.Add(2*time.Minute)) || len(e.hub.paths) != 0 {
		t.Fatalf("within the minute: %+v, asked %q", q, e.hub.paths)
	}
	e.read(3 * time.Minute)
	if q := e.status().Queue; q.PauseReason != "" || q.Failed || len(e.queue().Ready) == 0 {
		t.Fatalf("after it: %+v", q)
	}
}

// The deadline comes while four runs are read: the read is a success, what
// arrived is stored, and what did not is unread, holds every stop and comes next.
func TestTheDeadlineCutsAGroup(t *testing.T) {
	e := queueTest(t, "acme/web")
	const runs = 2 * queueParallel
	for i := range runs {
		e.hub.add("acme/web", int64(i+1), e.t0.Add(time.Second), "queued", selfHosted, "queued")
	}
	e.now = e.t0.Add(time.Minute)
	cred, err := e.s.pollingCredential(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c := queueCycle{server: e.s, ctx: t.Context(), now: e.now, perRead: 50, until: e.now.Add(queueReadTimeMin)}
	var cancel context.CancelFunc
	c.req, cancel = context.WithCancel(t.Context())
	defer cancel()
	if c.client, err = e.s.newFastClient(cred, func(n int) { c.requests.Add(int64(n)) }); err != nil {
		t.Fatal(err)
	}
	// The newest run comes first in the group, and is still open at the deadline,
	// after the client has stored the answers for the other three.
	var first sync.Once
	stored, over := 0, make(chan struct{})
	e.hub.edit(func() {
		e.hub.paths = nil
		e.hub.gate = func(p string) {
			if p, _, _ = strings.Cut(p, "?"); !strings.HasSuffix(p, "/jobs") {
				return
			}
			first.Do(func() { stored = e.s.jobs.etags.Len() }) // the lists
			if strings.HasSuffix(p, fmt.Sprintf("/runs/%d/jobs", runs)) {
				for end := time.Now().Add(10 * time.Second); e.s.jobs.etags.Len() < stored+queueParallel-1 && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
				cancel()
				<-over // no answer before the read has ended
			}
		}
	})
	ok := c.run([]string{"acme/web"})
	close(over)
	if !ok || c.err != "" {
		t.Fatalf("the read failed: %q", c.err)
	}
	unread, err := e.s.Store.UnreadRuns(t.Context())
	if err != nil || len(unread) != runs-queueParallel+1 {
		t.Fatalf("%d runs unread, want %d: %v", len(unread), runs-queueParallel+1, err)
	}
	e.hub.edit(func() { e.hub.gate = nil })
	e.read(2 * time.Minute)
	if q := e.status().Queue; q.RunsUnread != 0 || len(e.queue().Ready) != runs || e.holds() != "" {
		t.Fatalf("after the next read: %+v", q)
	}
}

// Requests that GitHub refuses together are one failure: the wait is a minute,
// not doubled for each. The next one, after that wait, doubles it.
func TestRequestsRefusedTogetherAreOneFailure(t *testing.T) {
	now := jobTestNow
	var r rateReading
	refuse := func() { r.observeFailure(now, &github.HTTPError{Status: http.StatusForbidden, RateLimitedBody: true}) }
	for range queueParallel {
		refuse()
	}
	if r.SecondaryFailures != 1 || !r.RetryAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("refused together: %+v", r)
	}
	now = now.Add(time.Minute)
	refuse()
	if r.SecondaryFailures != 2 || !r.RetryAt.Equal(now.Add(2*time.Minute)) {
		t.Fatalf("refused again: %+v", r)
	}
}

// Seven repositories whose lists change at every read cost a login more
// requests than a read has. Their lists take turns, and every run is read in
// a bounded number of reads.
func TestListingsDoNotStarveTheJobReads(t *testing.T) {
	var repos []string
	for i := range 7 {
		repos = append(repos, fmt.Sprintf("acme/r%d", i))
	}
	e := queueTest(t, repos...)
	var runs []*hubRun
	for i, r := range repos {
		runs = append(runs, e.hub.add(r, int64(i+1), e.t0, "queued", selfHosted, "queued"), e.hub.add(r, int64(i+101), e.t0, "in_progress", selfHosted, "in_progress"))
	}
	last := map[string]int{}
	for n := 1; n <= 20; n++ {
		e.hub.touch(e.t0.Add(time.Duration(n)*2*time.Minute), runs...)
		e.hub.edit(func() { e.hub.paths = nil })
		ok, _, _ := e.hub.counts()
		e.read(time.Duration(n) * 2 * time.Minute)
		if now, _, _ := e.hub.counts(); now-ok > 14 {
			t.Fatalf("read %d cost %d requests", n, now-ok)
		}
		if q := e.status().Queue; q.Failed || q.PauseReason != "" || !q.ListCapped || e.holds() == "" {
			t.Fatalf("read %d: %+v, %q", n, q, e.holds())
		}
		for _, p := range e.hub.paths {
			if path, _, _ := strings.Cut(p, "?"); strings.HasSuffix(path, "/jobs") || strings.HasSuffix(path, "/actions/runs") {
				last[path] = n
			}
		}
		if n > 5 {
			for i, hr := range runs {
				repo := repos[i/2]
				for _, path := range []string{"/repos/" + repo + "/actions/runs", fmt.Sprintf("/repos/%s/actions/runs/%d/jobs", repo, hr.run.ID)} {
					if n-last[path] >= 5 {
						t.Fatalf("read %d: %s was last read by read %d", n, path, last[path])
					}
				}
			}
		}
	}
	// It calms down: all are read again, and stops are allowed.
	e.read(42 * time.Minute)
	e.read(44 * time.Minute)
	e.read(46 * time.Minute)
	if q := e.status().Queue; q.RunsUnread != 0 || q.ListCapped || e.holds() != "" {
		t.Fatalf("once nothing changes: %+v, %q", q, e.holds())
	}
}

// Until a full sync has succeeded with the credential in use, the queue is not
// known, whatever a fast read brought: nothing may act on it.
func TestQueueIsStaleBeforeTheFirstFullSync(t *testing.T) {
	check := func(t *testing.T, e *queueEnv) {
		t.Helper()
		e.hub.add("acme/web", 1, e.t0, "queued", selfHosted, "queued")
		e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/actions/runs/1/jobs") } })
		e.full() // lists the run, can't read its jobs
		e.hub.edit(func() { e.hub.fail = nil })
		e.read(time.Minute)
		if q := e.status().Queue; q.Failed || q.ReadAt == nil || !q.ReadAt.Equal(e.now) || !q.NeverSynced || !q.Stale || !q.DisplayStale || !store.QueueStale(q, e.now) || e.holds() == "" || !e.queue().Stale {
			t.Fatalf("before a full sync succeeded: %+v, %q", q, e.holds())
		}
		q, err := e.s.Store.QueueRead(t.Context())
		if err != nil || !q.NeverSynced || !q.Stale {
			t.Fatalf("store.QueueRead: %+v %v", q, err)
		}
		e.now = e.now.Add(10 * time.Minute) // past the failed run's retry delay
		e.full()
		if q := e.status().Queue; q.NeverSynced || q.Stale || !q.ListCapped || e.holds() == "" {
			t.Fatalf("after it, with old lists: %+v, %q", q, e.holds())
		}
		e.read(12 * time.Minute)
		if q := e.status().Queue; q.NeverSynced || q.Stale || q.ListCapped || e.holds() != "" {
			t.Fatalf("after the next fast read: %+v, %q", q, e.holds())
		}
	}
	t.Run("new server", func(t *testing.T) { check(t, newQueueEnv(t, "acme/web")) })
	t.Run("another credential", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		if err := e.s.Store.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTTOKEN2"); err != nil {
			t.Fatal(err)
		}
		check(t, e)
	})
	t.Run("a repository added later", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		e.lists(0, "acme/web")
		if err := e.s.Store.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web", "acme/api"}); err != nil {
			t.Fatal(err)
		}
		if q := e.status().Queue; q.Stale || q.NeverSynced || !q.ListCapped || e.holds() == "" {
			t.Fatalf("before it was read: %+v, %q", q, e.holds())
		}
		e.read(time.Minute)
		if q := e.status().Queue; q.ListCapped || e.holds() != "" {
			t.Fatalf("after: %+v, %q", q, e.holds())
		}
	})
}

// #633: a job whose run later reads miss may have started. Its wait ends at the
// read that saw it: it is no long wait on the Overview, in MCP or in a sample.
func TestAWaitEndsAtTheReadThatSawTheJob(t *testing.T) {
	e := queueTest(t, "acme/web")
	created := e.t0.Add(-8 * time.Minute)
	e.hub.add("acme/web", 1, created, "queued", selfHosted, "queued")
	e.hub.add("acme/web", 2, e.t0, "queued", []string{"self-hosted", "gpu"}, "queued")
	e.read(10 * time.Second)
	e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/runs/1/jobs") } })
	e.read(2 * time.Minute)
	e.read(4 * time.Minute)
	ov, err := e.s.computeOverview(t.Context(), "1h", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if ov.GitHub.Queue.Failed || !ov.GitHub.Queue.ReadAt.Equal(e.now) || ov.Live.Waiting != 2 || len(ov.Waiting.Groups) != 2 {
		t.Fatalf("overview: %+v, live %+v, groups %+v", ov.GitHub.Queue, ov.Live, ov.Waiting.Groups)
	}
	is := func(what string, got *int64, want int64) {
		t.Helper()
		if want < 0 && got != nil || want >= 0 && (got == nil || *got != want) {
			g := "none"
			if got != nil {
				g = fmt.Sprint(*got)
			}
			t.Errorf("%s: a wait of %s, want %d (-1: none)", what, g, want)
		}
	}
	is("live", ov.Live.LongestWaitS, 240)
	is("the group no read saw", ov.Waiting.Groups[0].LongestWaitS, -1)
	is("the other group", ov.Waiting.Groups[1].LongestWaitS, 240)
	for _, c := range ov.Capability {
		want := int64(-1)
		if slices.Contains(c.Labels, "gpu") {
			want = 240
		}
		is("capability "+strings.Join(c.Labels, " "), c.LongestWaitS, want)
	}
	if got := e.warned(); len(got) != 0 {
		t.Errorf("warnings: %q", got)
	}
	samples, err := e.s.Store.QueueSamples(t.Context(), e.now.Add(-time.Second), e.now.Add(time.Second))
	if err != nil || len(samples) != 1 || samples[0].Waiting != 2 {
		t.Fatalf("samples: %+v %v", samples, err)
	}
	is("the queue sample", samples[0].OldestWaitS, 240)
	// A read sees it again: 13 minutes, and a warning.
	e.hub.edit(func() { e.hub.fail = nil })
	e.read(5 * time.Minute)
	if ov, err = e.s.computeOverview(t.Context(), "1h", time.Hour); err != nil {
		t.Fatal(err)
	}
	is("live, seen again", ov.Live.LongestWaitS, 780)
	if got := e.warned(); len(got) != 1 {
		t.Errorf("warnings once it was seen again: %q", got)
	}
}

// One run whose jobs GitHub can't give fails no read: the others are read, it
// counts as unread, goes last next time, and is named after 15 minutes. Several
// in a row are GitHub's failure, not a run's.
func TestARunThatCannotBeRead(t *testing.T) {
	e := queueTest(t, "acme/web")
	for i := range 6 {
		e.hub.add("acme/web", int64(i+1), e.t0.Add(time.Duration(i)*time.Second), "queued", selfHosted, "queued")
	}
	broken := func(ids ...string) {
		e.hub.edit(func() {
			e.hub.paths = nil
			e.hub.fail = func(path string) bool {
				return slices.ContainsFunc(ids, func(id string) bool { return strings.HasSuffix(path, "/runs/"+id+"/jobs") })
			}
		})
	}
	named := func() (out []string) {
		t.Helper()
		att, err := e.s.attention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range att.Items {
			if it.Kind == mcp.KindRunUnread {
				out = append(out, it.Summary)
			}
		}
		return out
	}
	broken("1")
	e.read(time.Minute)
	if q := e.status().Queue; q.Failed || q.RunsUnread != 1 || len(e.queue().Ready) != 5 || e.holds() == "" {
		t.Fatalf("after a run that could not be read: %+v, %d ready", q, len(e.queue().Ready))
	}
	for i := 2; i <= 8; i++ {
		broken("1")
		e.read(time.Duration(i) * 2 * time.Minute)
		if q := e.status().Queue; q.Failed || q.RunsUnread != 1 || !q.ReadAt.Equal(e.now) || e.holds() == "" {
			t.Fatalf("read %d: %+v", i, q)
		}
		// Six runs: four together, then the last two.
		if jobs := e.hub.paths; !slices.ContainsFunc(jobs[len(jobs)-2:], func(p string) bool { return strings.Contains(p, "/runs/1/jobs?") }) {
			t.Fatalf("the run was not read last: %q", jobs)
		}
		if got := named(); (len(got) == 1) != (e.now.Sub(e.t0) >= 15*time.Minute) {
			t.Fatalf("%s after the run was created: %q", e.now.Sub(e.t0), got)
		} else if len(got) == 1 && (!strings.Contains(got[0], "acme/web") || !strings.Contains(got[0], "run 1 ")) {
			t.Fatalf("it is not named: %q", got)
		}
	}
	broken()
	e.read(18 * time.Minute)
	if q := e.status().Queue; q.RunsUnread != 0 || e.holds() != "" || len(named()) != 0 {
		t.Fatalf("once it is read: %+v, %q", q, named())
	}
	readAt := e.now
	broken("1", "2", "3", "4", "5", "6")
	e.read(20 * time.Minute)
	if q := e.status().Queue; !q.Failed || !q.ReadAt.Equal(readAt) {
		t.Fatalf("when no job list can be read: %+v", q)
	}
}

// A full sync that was asked for is made, also when the timer of the fast read
// wins the race against its wake, and also when it was asked for while a fast
// read ran.
func TestARequestedFullSyncIsNotLost(t *testing.T) {
	e := queueTest(t, "acme/web")
	post := func(body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		e.s.handleGitHubRetry(rec, httptest.NewRequest("POST", "/api/ui/github/sync", strings.NewReader(body)))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("POST: %d %s", rec.Code, rec.Body)
		}
	}
	start := time.Now()
	e.now = e.now.Add(time.Minute)
	if !e.s.fastTurn(false, start, start.Add(time.Minute)) || e.s.fastTurn(true, start, start.Add(time.Minute)) {
		t.Fatal("the loop's turns without a request are wrong")
	}
	post(`{"full":true}`)
	if e.s.fastTurn(false, start, start.Add(time.Minute)) {
		t.Error("the timer won, and a fast read takes the place of the full sync")
	}
	e.s.jobs.retry.finish()
	e.now = e.now.Add(time.Minute)
	post("{}")
	if !e.s.fastTurn(true, start, start.Add(time.Minute)) {
		t.Fatal("a request for the fast read is a full sync")
	}
	asked := false
	e.hub.edit(func() {
		e.hub.tick = func(string) {
			if !asked {
				asked = true
				post(`{"full":true}`)
			}
		}
	})
	if _, err := e.s.queueCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !asked || !e.s.jobs.retry.wantsFull() || e.s.fastTurn(false, start, start.Add(time.Minute)) {
		t.Error("a full sync asked for during a fast read is lost")
	}
	e.hub.edit(func() { e.hub.tick = nil })
	e.full()
	if e.s.jobs.retry.pending() != "" {
		t.Error("the full sync left the request pending")
	}
}

// While an open run is not read, the scaler stops nothing and says why, in one
// row however the count moves. A job that was read still starts a machine.
func TestScalerStopsNothingWhileARunIsUnread(t *testing.T) {
	f := newScalerFixture(t)
	unread := func(id int) {
		at := f.e.now().Unix()
		f.exec(`INSERT INTO runs(id,repo,workflow_name,status,run_attempt,created_at,updated_at) VALUES (?,'acme/web','CI','queued',1,?,?)`, id, at, at)
	}
	unread(901)
	unread(902)
	for range 13 {
		f.minute()
	}
	unread(903)
	f.minute()
	const why = "queue_not_read the jobs of some open runs are not read yet"
	f.wantRows("stop 2 "+why, "stop 1 "+why)
	f.off(0)
	f.minute()
	f.minute()
	f.agent[1], f.runner[1].Busy = true, true
	f.job("queued", "", 0)
	for range 4 {
		f.minute()
	}
	if rows := f.rows(); len(rows) != 3 || rows[2] != "start 1" {
		t.Errorf("a job that was read: rows %q, want a start", rows)
	}
	f.exec(`UPDATE jobs SET status = 'completed', conclusion = 'cancelled'`)
	f.exec(`UPDATE runs SET jobs_synced_updated_at = updated_at, jobs_synced_attempt = run_attempt`)
	f.agent[1], f.runner[1].Busy = false, false
	for range 13 {
		f.minute()
	}
	// Machine 1 is off by then, so the scaler's own rule for the last one decides.
	if rows := f.rows(); rows[len(rows)-1] != "stop 2 last_on" {
		t.Errorf("once every run is read: rows %q, want a decision on machine 2", rows)
	}
}
