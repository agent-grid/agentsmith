//go:build !windows

package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// due is a machine whose wait is over: the next minute looks once more, and stops
// it. off is since when its labels are off.
func (h *heldFixture) due() (off time.Time) {
	h.t.Helper()
	off = h.held()
	id, _, _ := h.hold()
	for range 8 {
		h.turn()
		if h.wantSent(); h.e.srv.scaler.holds.watch[id].over(h.e.now()) {
			return off
		}
	}
	why, _ := h.waits()
	h.t.Fatalf("the wait is not over: %+v", why)
	return off
}

// atLook does something once, right before the last look begins.
func (h *heldFixture) atLook(change func()) {
	h.az.set(func() {
		h.az.during = func(string) {
			h.az.set(func() { h.az.during = nil })
			change()
		}
	})
}

// outOfTime is a context whose time is over once over is closed, whatever the clock says.
type outOfTime struct {
	context.Context
	over chan struct{}
}

func (c outOfTime) Done() <-chan struct{} { return c.over }

func (c outOfTime) Err() error {
	select {
	case <-c.over:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// endsAt is the context of a read whose time is over once GitHub is asked for a path that
// ends so. then is called right before that.
func (h *heldFixture) endsAt(path string, then func()) context.Context {
	ctx := outOfTime{h.t.Context(), make(chan struct{})}
	end := sync.OnceFunc(func() { then(); close(ctx.over) })
	h.hub(func() {
		h.gh.slow = func(p string) time.Duration {
			if !strings.HasSuffix(p, path) {
				return 0
			}
			end()
			return time.Minute // nobody waits for that long
		}
	})
	return ctx
}

// GitHub is read once more right before the stop, whatever the reads before it
// showed. What speaks against the stop only there counts like in any other read.
func TestHoldLastLook(t *testing.T) {
	const web = "acme/web"
	for name, c := range map[string]struct {
		change      func(h *heldFixture)
		undo        func(h *heldFixture)
		ends, again holdWhy
	}{
		"a label is back": {
			change: func(h *heldFixture) { h.relabels(customS) }, undo: func(h *heldFixture) { h.relabels(stopHeld) },
			again: holdWhy{holdLabelsOn, "build-1-a"}},
		"the runs can't be read": {
			change: func(h *heldFixture) {
				h.q.edit(func() { h.q.fail = func(p string) bool { return strings.HasSuffix(p, "/runs") } })
			},
			undo:  func(h *heldFixture) { h.q.edit(func() { h.q.fail = nil }) },
			again: holdWhy{holdReadFailed, web}},
		"the group lets one more in": {
			change: func(h *heldFixture) { h.hub(func() { h.admits = []string{web, "acme/api"} }) }, undo: func(*heldFixture) {},
			again: holdWhy{holdReposChanged, ""}},
		"the fast read can't spare a request": {
			change: func(h *heldFixture) { h.spent(289, -1, time.Hour) }, undo: func(h *heldFixture) { h.spent(0, -1, time.Hour) },
			again: holdWhy{refusedTooMuch, ""}},
		"a job that fits": {
			change: func(h *heldFixture) { h.q.add(web, 50, h.e.now(), "queued", customS, "queued") },
			ends:   holdWhy{holdJobWaits, web}},
		"a job that names only the group": {
			change: func(h *heldFixture) { h.q.add(web, 50, h.e.now(), "queued", nil, "queued") },
			ends:   holdWhy{holdJobWaits, web}},
		"the group is open": {
			change: func(h *heldFixture) { h.hub(func() { h.visibility = "all" }) },
			ends:   holdWhy{holdGroupOpen, "ci"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.admit(web, "acme/api")
			h.hub(func() { h.admits = []string{web} })
			off := h.due()
			h.atLook(func() { c.change(h) })
			h.minute()
			h.wantSent()
			if c.undo == nil {
				h.wantHold(store.HoldRelease, c.ends) // at once, without another read
				return
			}
			id, phase, _ := h.hold()
			if w := h.e.srv.scaler.holds.watch[id]; phase != store.HoldWanted || !w.off.IsZero() || w.again != c.again {
				t.Fatalf("the hold is %s, off since %v, began again for %+v", phase, w.off, w.again)
			}
			c.undo(h)
			h.turn()
			_, now := h.waits()
			if !now.After(off) {
				t.Fatalf("then the labels are off since %v", now)
			}
			if got := h.e.srv.heldUp(id, h.e.now()); got != c.again {
				t.Errorf("while the new wait runs it began again for %+v", got)
			}
			if after := h.stops(8).Sub(now); after < scaler.StopHoldWait {
				t.Errorf("sent %v after the labels were off again", after)
			}
		})
	}
}

// The runner lists are read last. What changes while the jobs are read is seen,
// although the look began with a list of its own.
func TestHoldLastLookEndsWithTheRunners(t *testing.T) {
	h := newHeldFixture(t)
	h.due()
	h.atLook(func() {
		h.q.edit(func() {
			h.q.tick = func(string) { // the lock of what GitHub answers is held
				h.e.advance(time.Millisecond)
				h.labels[0] = customS
			}
		})
	})
	h.minute()
	h.wantSent()
	id, _, _ := h.hold()
	if w := h.e.srv.scaler.holds.watch[id]; w.again != (holdWhy{holdLabelsOn, "build-1-a"}) {
		t.Errorf("the wait began again for %+v", w.again)
	}
}

// The stop leaves at most 20 s after the last read of the jobs began. After a
// slower one the jobs are read again.
func TestHoldLastLookIsRecent(t *testing.T) {
	const lists = 7 // of one repository
	for name, c := range map[string]struct {
		took  time.Duration
		slow  int // so many looks
		looks int
		sent  bool
	}{
		"in time":             {20 * time.Second, 1, 1, true},
		"too late, once":      {21 * time.Second, 1, 2, true},
		"too late, and again": {21 * time.Second, 2, 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.due()
			asked := 0
			h.q.edit(func() {
				h.q.tick = func(string) {
					if asked++; asked%lists == 1 && asked/lists < c.slow {
						h.e.advance(c.took)
					}
				}
			})
			h.minute()
			if c.sent {
				h.wantSent("deallocate 1")
			} else {
				h.wantSent()
			}
			if asked != c.looks*lists {
				t.Errorf("%d lists of runs read, want %d looks of %d", asked, c.looks, lists)
			}
		})
	}
}

// The last look has 14 s, and asks GitHub for four things at a time. At 0.3 s for each
// answer that is enough for 16 repositories and not for 40. Then the wait begins again,
// and what is noted is that GitHub was too slow for all that has to be read, not the
// repository that came last. Here everything goes four times as fast.
func TestHoldLastLookOfASlowGitHub(t *testing.T) {
	const faster = 4
	for repos, again := range map[int]holdWhy{16: {}, 40: {holdTooSlow, "282/300/40/0"}} {
		t.Run(fmt.Sprintf("%d repositories", repos), func(t *testing.T) {
			h := newHeldFixture(t)
			h.asks()
			id, _, _ := h.hold()
			h.relabels(stopHeld)
			h.admit(acmeRepos(repos)...)
			h.proven(id, h.e.now()).repos = [][]string{slices.Sorted(slices.Values(acmeRepos(repos)))}
			h.spent(0, -1, time.Hour)
			h.e.srv.scaler.lookTime = holdLookTime / faster
			h.hub(func() { h.gh.slow = func(string) time.Duration { return 300 * time.Millisecond / faster } })
			h.minute()
			if again.Why == "" {
				h.wantSent("deallocate 1")
			} else {
				h.wantSent()
			}
			if got := h.e.srv.heldUp(id, h.e.now()); got != again {
				t.Errorf("the wait began again for %+v, want %+v", got, again)
			}
		})
	}
}

// GitHub answers in time until a read asks for path. That the runs of a repository came
// too late is said with the size of the read, as no single repository is to blame. Of a
// runner group it is a failed read like any other. The machine is read alone the next time.
func TestHoldReadOutOfTime(t *testing.T) {
	for path, want := range map[string]holdWhy{
		"/actions/runner-groups":                {holdReadFailed, "acme:7"},
		"/actions/runner-groups/7/repositories": {holdReadFailed, "acme:7"},
		"/actions/runs":                         {holdTooSlow, "9/300/1/0"},
	} {
		h := newHeldFixture(t)
		s, id := h.e.srv, h.id[0]
		h.wanted(id)
		s.wantHold(id, holdWanted{vm: testVM(0)})
		machines, settings, _, err := s.heldMachines(t.Context())
		if err != nil || len(machines) != 1 {
			t.Fatal(machines, err)
		}
		r := s.readHolds(h.endsAt(path, func() {}), h.client(), 2, machines, nil)
		r.cut = true
		if err := s.askHold(t.Context(), machines[0], r, watchedRepos(settings)); err != nil {
			t.Fatal(err)
		}
		if got, tried := s.scaler.holds.refused[id].why, s.scaler.holds.tried[id]; got != want || !tried.alone {
			t.Errorf("%s: refused for %+v, tried %+v; want %+v, and that it is read alone", path, got, tried, want)
		}
	}
}

// At 1,000 requests an hour 96 can be spared for what a last look asks within one minute,
// and 110 once it goes on into the next. With 15 repositories it asks for 108. So the
// machine is held, and stopped only when the look runs on past a full minute.
func TestHoldLookAcrossAMinute(t *testing.T) {
	for name, on := range map[string]bool{"within a minute": false, "into the next one": true} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			if err := h.e.st.PutSetting(t.Context(), store.SettingGitHubAppRequestsPerHour, 1000); err != nil {
				t.Fatal(err)
			}
			h.admit(acmeRepos(15)...)
			// The first read is cut. Of the next one most answers are as before, and free.
			for i := 0; len(h.open()) == 0; i++ {
				if i == 10 {
					t.Fatalf("not held: %+v", h.e.srv.scaler.holds.refused)
				}
				h.spent(0, -1, time.Hour)
				h.turn()
			}
			id, _, _ := h.hold()
			h.relabels(stopHeld)
			now := h.e.now()
			h.quiet(now.Truncate(time.Minute).Add(time.Minute + 54*time.Second).Sub(now)) // the look begins at :55
			h.proven(id, h.e.now()).repos = [][]string{slices.Sorted(slices.Values(acmeRepos(15)))}
			h.atLook(func() { h.spent(0, -1, time.Hour) })
			lists := 0
			h.q.edit(func() {
				h.q.tick = func(string) {
					if lists++; lists == 50 && on {
						h.e.advance(6 * time.Second)
					}
				}
			})
			h.minute()
			if on {
				h.wantSent("deallocate 1")
				return
			}
			h.wantSent()
			if got := h.e.srv.heldUp(id, h.e.now()); got != (holdWhy{refusedTooMuch, ""}) {
				t.Errorf("the wait began again for %+v", got)
			}
		})
	}
}

// What only holds the stop back does that in the last look too. The wait goes on,
// so the stop follows as soon as it is gone.
func TestHoldLastLookHoldsBack(t *testing.T) {
	const web = "acme/web"
	for name, c := range map[string]struct {
		jobs []github.Job
		want holdWhy
	}{
		"a run that has no jobs yet":          {[]github.Job{}, holdWhy{holdRunNoJobs, web}},
		"a job that runs, nobody knows where": {[]github.Job{{ID: 500, Attempt: 1, Status: "in_progress", Labels: []string{"docs"}}}, holdWhy{holdJobUnclear, web}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			off := h.due()
			var hr *hubRun
			h.atLook(func() {
				hr = h.q.add(web, 50, h.e.now(), "queued", []string{"docs"}, "queued")
				h.q.edit(func() { hr.jobs = c.jobs })
			})
			h.minute()
			h.wantSent()
			if why, now := h.waits(); why != c.want || !now.Equal(off) {
				t.Fatalf("it waits for %+v, off since %v; want %+v, %v", why, now, c.want, off)
			}
			h.follow()
			h.q.edit(func() { hr.run.Status, hr.jobs = "completed", []github.Job{} })
			h.stops(2)
		})
	}
}

// GitHub lists a run as held while one of its jobs is, although others run or wait
// for a runner. Such a run began after the last read of the queue here, so only the
// last look can see it. All but the new one are old runs that were started again:
// they are in no list of the new runs, only in the one of their state.
func TestHoldLastLookSeesHeldRuns(t *testing.T) {
	const web = "acme/web"
	type kind struct {
		job    string // its status, "held" for that of its run, "" for a run without jobs
		labels []string
		runner int64
		name   string
	}
	docs := []string{"docs"} // no runner here has it
	for name, c := range map[string]struct {
		kind
		isNew       bool
		ends, waits holdWhy // neither: the stop is sent
	}{
		"no jobs yet":                    {waits: holdWhy{holdRunNoJobs, web}},
		"all held, one fits":             {kind: kind{job: "held", labels: customS}, ends: holdWhy{holdJobWaits, web}},
		"all held, none fits":            {kind: kind{job: "held", labels: docs}},
		"one waits":                      {kind: kind{job: "queued", labels: customS}, ends: holdWhy{holdJobWaits, web}},
		"one waits, of a new run":        {kind: kind{job: "queued", labels: customS}, isNew: true, ends: holdWhy{holdJobWaits, web}},
		"one waits and doesn't fit":      {kind: kind{job: "queued", labels: docs}},
		"one is given to this machine":   {kind: kind{job: "queued", labels: customS, runner: 101}, ends: holdWhy{holdRunnerBusy, web}},
		"one runs on this machine":       {kind: kind{job: "in_progress", labels: customS, runner: 101, name: "build-1-a"}, ends: holdWhy{holdRunnerBusy, "build-1-a"}},
		"one runs on another machine":    {kind: kind{job: "in_progress", labels: customS, runner: 102, name: "build-2-a"}},
		"one runs, nobody knows where":   {kind: kind{job: "in_progress", labels: customS}, waits: holdWhy{holdJobUnclear, web}},
		"one is given to another runner": {kind: kind{job: "queued", labels: customS, runner: 102, name: "build-2-a"}},
	} {
		for _, status := range []string{"pending", "waiting", "requested"} {
			t.Run(status+"/"+name, func(t *testing.T) {
				h := newHeldFixture(t)
				off, job := h.due(), c.job
				if job == "held" {
					job = status
				}
				h.atLook(func() {
					now := h.e.now()
					hr := h.q.add(web, 50, now, status, docs, status)
					h.q.edit(func() {
						if !c.isNew {
							hr.run.Created, hr.run.Started, hr.run.Attempt = now.Add(-4*24*time.Hour), &now, 2
						}
						if job == "" {
							hr.jobs = []github.Job{}
							return
						}
						j := github.Job{ID: 501, Name: "job-1", Status: job, Created: now, Started: &now, Labels: c.labels, RunnerName: c.name}
						if c.runner != 0 {
							j.RunnerID = &c.runner
						}
						hr.jobs = append(hr.jobs, j)
						for i := range hr.jobs {
							hr.jobs[i].Attempt = hr.run.Attempt
						}
					})
				})
				h.minute()
				if n := h.jobLists(50); n != 1 {
					t.Errorf("the jobs of the run were read %d times, want once", n)
				}
				if c.ends.Why == "" && c.waits.Why == "" {
					h.wantSent("deallocate 1")
					return
				}
				h.wantSent()
				if c.waits.Why != "" {
					if why, now := h.waits(); why != c.waits || !now.Equal(off) {
						t.Errorf("it waits for %+v, off since %v; want %+v, %v", why, now, c.waits, off)
					}
					return
				}
				want := c.ends
				if job == "waiting" {
					want.Why = holdApproval
				}
				h.wantHold(store.HoldRelease, want)
			})
		}
	}
}

// Stops of a shared machine and those that make room look once more at the runs,
// in three lists that have no held one. The hold's own look must count for them
// like for any other stop: only that one sees a job that waits in a held run.
func TestHoldLastLookOfEveryStop(t *testing.T) {
	const web = "acme/web"
	docs, release := []string{"linux", "docs"}, []string{"release"} // no runner here has release
	for name, c := range map[string]struct {
		set    func(h *heldFixture)
		labels []string // of machine 1
		demand []string // of its stop
	}{
		"a shared machine": {labels: customS, set: func(h *heldFixture) {
			h.set(func(s *api.ScalerSettings) {
				h.liveSet(s)
				s.MaxHeld, s.Machines[0].LinuxWakeLabels = 1, []string{"size-s"}
			})
		}},
		// Only machine 2 can serve job 1, and one machine may be on.
		"making room": {labels: docs, demand: []string{"1"}, set: func(h *heldFixture) {
			h.hub(func() { h.labels[0], h.labels[1] = docs, sizeS })
			h.off(1)
			h.set(func(s *api.ScalerSettings) { h.liveSet(s); s.MaxHeld, s.MaxOn = 1, 1 })
			h.job("queued", "", time.Hour)
		}},
	} {
		for _, r := range []struct {
			status string
			fits   bool
		}{{"pending", true}, {"waiting", true}, {"requested", true}, {"pending", false}} {
			t.Run(fmt.Sprintf("%s/%s/fits %v", name, r.status, r.fits), func(t *testing.T) {
				h := newHeldFixture(t)
				c.set(h)
				h.due()
				h.atLook(func() {
					now := h.e.now()
					hr := h.q.add(web, 50, now, r.status, release, r.status, "queued")
					h.q.edit(func() { // an old run that was started again, in the list of its state only
						h.q.paths = nil
						hr.run.Created, hr.run.Started, hr.run.Attempt = now.Add(-4*24*time.Hour), &now, 2
						for i := range hr.jobs {
							hr.jobs[i].Attempt = 2
						}
						if r.fits {
							hr.jobs[1].Labels = c.labels
						}
					})
				})
				h.minute()
				lists := 0
				h.q.edit(func() {
					for _, p := range h.q.paths {
						if strings.HasPrefix(p, "/repos/"+web+"/actions/runs?") {
							lists++
						}
					}
				})
				// Seven of the hold's look, and three that only these stops read.
				if jobs := h.jobLists(50); lists != 10 || jobs != 1 {
					t.Errorf("%d lists of runs and %d of the run's jobs were read, want 10 and 1", lists, jobs)
				}
				if r.fits {
					h.wantSent()
					h.wantHold(store.HoldRelease, holdWhy{holdJobWaits, web})
					return
				}
				h.wantSent("deallocate 1")
				if rows := h.auto(); len(rows) != 1 || !slices.Equal(rows[0].Demand, c.demand) {
					t.Errorf("rows %+v, want one stop for %q", rows, c.demand)
				}
			})
		}
	}
}

// A run in progress whose next job is held goes back to a list that was read
// already, and is in none. It was open in the read before, so it is asked for by
// its id.
func TestHoldLastLookFindsARunThatMovesBack(t *testing.T) {
	const web = "acme/web"
	h := newHeldFixture(t)
	elsewhere := int64(999)
	hr := h.q.add(web, 50, h.e.now(), "in_progress", []string{"docs"}, "in_progress")
	h.q.edit(func() { hr.jobs[0].RunnerID, hr.jobs[0].RunnerName = &elsewhere, "build-9-a" })
	h.q.heldLong(web, h.e.now())
	h.due()
	h.atLook(func() {
		h.q.edit(func() {
			h.q.paths = nil
			h.q.tick = func(path string) { // the lock of the runs is held
				if hr.run.Status != "in_progress" || !strings.Contains(path, "status=queued") {
					return
				}
				now := h.e.now()
				hr.run.Status, hr.run.Updated = "pending", now
				hr.jobs = append(hr.jobs,
					github.Job{ID: 501, Attempt: 1, Status: "pending", Created: now, Started: &now, Labels: []string{"docs"}},
					github.Job{ID: 502, Attempt: 1, Status: "queued", Created: now, Started: &now, Labels: customS})
			}
		})
	})
	h.minute()
	h.wantSent()
	h.wantHold(store.HoldRelease, holdWhy{holdJobWaits, web})
	if !slices.Contains(h.q.paths, "/repos/acme/web/actions/runs/50?") {
		t.Errorf("the run was not asked for by its id: %q", h.q.paths)
	}
}

// When the look is over the machine's agent is asked again too: that can be 20 s
// later, and it may have reported meanwhile without a list of its runners.
func TestHoldLastLookAsksTheAgent(t *testing.T) {
	h := newHeldFixture(t)
	off := h.due()
	h.atLook(func() { h.exec(`UPDATE machines SET runner_snapshot_current = 0 WHERE id = ?`, h.id[0]) })
	h.minute()
	h.wantSent()
	if why, now := h.waits(); why != (holdWhy{holdAgentUnclear, ""}) || !now.Equal(off) {
		t.Fatalf("it waits for %+v, off since %v; want its agent, %v", why, now, off)
	}
	h.follow()
	h.stops(2)
}

// A stop is for the wait that was over when it began. When that one began again
// right before the last look there is none, nor when it did while the look was read,
// even if it is over again.
func TestHoldLastLookIsOfThisWait(t *testing.T) {
	for name, c := range map[string]struct {
		off    time.Duration // the new wait began so long ago, 0: it has not
		during bool
	}{
		"before the look": {},
		"during the look": {off: scaler.StopHoldWait, during: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.due()
			id, _, _ := h.hold()
			again := func() {
				holds := &h.e.srv.scaler.holds
				holds.mu.Lock()
				defer holds.mu.Unlock()
				if holds.watch[id].off = (time.Time{}); c.off > 0 {
					holds.watch[id].off = h.e.now().Add(-c.off)
				}
			}
			h.atLook(func() {
				if !c.during {
					again()
					return
				}
				h.q.edit(func() { h.q.tick = func(string) { again() } })
			})
			h.minute()
			h.wantSent()
			h.wantHold(store.HoldWanted, holdWhy{})
		})
	}
}

// Nothing of the last look comes from the cache that the reads before it use.
func TestHoldLastLookReadsAnew(t *testing.T) {
	h := newHeldFixture(t)
	h.due()
	count := func(tags []string) (known int) {
		return len(tags) - len(slices.DeleteFunc(slices.Clone(tags), func(t string) bool { return t != "" }))
	}
	if count(h.q.etags) == 0 || count(h.tags) == 0 {
		t.Fatal("the reads of the wait use no cache")
	}
	h.q.etags, h.tags = nil, nil
	h.minute()
	h.wantSent("deallocate 1")
	if len(h.q.etags) != 7 || len(h.tags) != 2 || count(h.q.etags) != 0 || count(h.tags) != 0 {
		t.Errorf("asked with %q and %q", h.q.etags, h.tags)
	}
}

// Stops that are due within 8 s share a look, if the wait of each was over when it
// began. One from before the clock was set back is shared by none. While a wait is
// not over there is no look for it.
func TestHoldsShareALook(t *testing.T) {
	h := newHeldFixtureN(t, 3)
	holds := &h.e.srv.scaler.holds
	one, other := h.ask(0), h.ask(1)
	h.proven(one, h.e.now())
	h.proven(other, h.e.now())
	look := func(name string, id int64, anew bool) {
		t.Helper()
		before := holds.look
		if _, read, err := h.e.srv.lookAtHolds(t.Context(), h.client(), id); err != nil || read == nil {
			t.Fatalf("%s: %v, %v", name, read, err)
		}
		if got := holds.look != before; got != anew {
			t.Errorf("%s: read anew %v", name, got)
		}
	}
	look("the first", one, true)
	look("another stop", other, false)
	h.e.advance(holdLookShare)
	look("8 s later", other, false)
	h.e.advance(time.Second)
	look("9 s later", other, true)
	h.e.advance(-time.Second)
	look("with the clock set back", other, true)

	h.e.advance(holdLookShare + time.Second)
	holds.watch[other].off = h.e.now().Add(time.Second - scaler.StopHoldWait)
	look("while the other one waits", one, true)
	h.e.advance(time.Second)
	look("the other one, a second later", other, true)

	h.e.advance(store.QueueStaleAfter) // since GitHub was read in the wait
	before := holds.look
	if _, read, err := h.e.srv.lookAtHolds(t.Context(), h.client(), one); err != nil || read != nil || holds.look != before {
		t.Errorf("the wait is not over any more: %v, %v, read anew %v", read, err, holds.look != before)
	}
}

// One read serves all holds: when they are asked for, each minute and right before
// the stops. Five of them in the same organization and repositories cost what one
// does. To let the machines go only their runners are read.
func TestHoldsShareTheirReads(t *testing.T) {
	// The runners, the groups and who may use this one, seven lists of the runs of
	// each repository, and the jobs of the one open run.
	const whole = 1 + 2 + 2*7 + 1
	for _, n := range []int{1, 5} {
		h := newHeldFixtureN(t, n+1)
		h.admit("acme/web", "acme/api")
		h.q.tick = func(string) { h.e.advance(time.Millisecond) }
		h.q.add("acme/api", 60, h.e.now(), "queued", []string{"docs"}, "queued") // fits nobody
		open := func() int {
			holds, err := h.e.st.ScalerHolds(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			return len(holds)
		}
		for range 4 {
			if open() == n {
				break
			}
			h.minute()
			if sent, _ := h.cost(h.follow); sent > whole {
				t.Errorf("%d holds are asked for with %d requests", n, sent)
			}
		}
		if open() != n {
			t.Fatalf("%d holds, want %d: %q, %+v", open(), n, h.refusal(0, "stop"), h.e.srv.scaler.holds.refused)
		}
		h.hub(func() {
			for i := range n {
				h.labels[i] = stopHeld
			}
		})
		h.turn()
		h.quiet(holdEvery)
		// While nothing changes only the runners count.
		if sent, counted := h.cost(h.follow); sent != whole || counted != 1 {
			t.Errorf("%d holds: %d requests a minute, %d counted", n, sent, counted)
		}
		h.e.advance(holdTick) // the holds are looked at more often than GitHub is read
		if sent, _ := h.cost(h.follow); sent != 0 {
			t.Errorf("%d holds: %d requests more in the same minute", n, sent)
		}
		var sent, counted int
		for range 8 {
			if sent, counted = h.cost(h.minute); len(h.az.calls()) > 0 {
				break
			}
			h.follow()
		}
		if got := len(h.az.calls()); got != n {
			t.Fatalf("%d stops were sent, want %d", got, n)
		}
		// The same once more, all of it anew, and the runners again after it.
		if sent != whole+1 || counted != sent {
			t.Errorf("%d stops: %d requests right before them, %d counted", n, sent, counted)
		}
		h.turn()
		h.quiet(holdEvery)
		if sent, counted := h.cost(h.follow); sent != 1 || counted != 1 || open() != n {
			t.Errorf("%d of %d holds are not closed: %d requests a minute, %d counted", open(), n, sent, counted)
		}
	}
}
