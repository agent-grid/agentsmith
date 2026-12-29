//go:build !windows

package server

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

const holdWeb = "acme/web"

// jobLists is how often the jobs of a run were asked for since the last call.
func (h *heldFixture) jobLists(run int64) (n int) {
	h.q.edit(func() {
		for _, p := range h.q.paths {
			if strings.HasPrefix(p, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?", holdWeb, run)) {
				n++
			}
		}
		h.q.paths = nil
	})
	return n
}

// givenUp adds a job that fits machine 1, and that ended just now without ever
// having had a runner.
func (h *heldFixture) givenUp(hr *hubRun) {
	now := h.e.now()
	h.q.edit(func() {
		hr.jobs = append(hr.jobs, github.Job{ID: hr.run.ID*10 + 9, Attempt: hr.run.Attempt, Status: "completed", Conclusion: "cancelled",
			Created: now, Started: &now, Completed: &now, Labels: customS})
	})
}

// A run that was open can be on no list at the next read, and a job of it that
// fits can have been given up since. It is looked up by its id, however old it is,
// also when a read in between failed. Of one that GitHub no longer has nobody can
// say which jobs it had.
func TestHoldFollowsRuns(t *testing.T) {
	over := func(h *heldFixture, hr *hubRun) {
		h.givenUp(hr)
		h.q.edit(func() { hr.run.Status = "completed" })
	}
	deleted := func(h *heldFixture, _ *hubRun) { h.q.edit(func() { h.q.runs[holdWeb] = nil }) }
	for name, c := range map[string]struct {
		begin func(h *heldFixture, now, old time.Time) *hubRun
		waits holdWhy
		then  func(h *heldFixture, hr *hubRun)
		ends  string
	}{
		"an old run, started again": {func(h *heldFixture, now, old time.Time) *hubRun {
			hr := h.q.add(holdWeb, 50, old, "queued", customS, "completed")
			hr.jobs[0].Completed, hr.run.Attempt, hr.run.Started = &old, 2, &now
			return hr
		}, holdWhy{holdRunNoJobs, holdWeb}, over, holdJobEnded},
		"the next job of an old run": {func(h *heldFixture, _, old time.Time) *hubRun {
			hr := h.q.add(holdWeb, 50, old, "in_progress", []string{"docs"}, "in_progress")
			hr.jobs[0].RunnerName = "other"
			return hr
		}, holdWhy{}, over, holdJobEnded},
		"deleted": {func(h *heldFixture, now, _ time.Time) *hubRun {
			return h.q.add(holdWeb, 50, now, "queued", []string{"docs"}, "queued")
		}, holdWhy{}, deleted, holdRunDeleted},
		"deleted before it had jobs": {func(h *heldFixture, now, _ time.Time) *hubRun {
			hr := h.q.add(holdWeb, 50, now, "queued", nil)
			hr.jobs = []github.Job{}
			return hr
		}, holdWhy{holdRunNoJobs, holdWeb}, deleted, holdRunDeleted},
	} {
		for _, failed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/failed=%v", name, failed), func(t *testing.T) {
				h := newHeldFixture(t)
				h.held()
				hr := c.begin(h, h.e.now(), h.e.now().Add(-24*time.Hour))
				h.turn()
				if why, off := h.waits(); why != c.waits || off.IsZero() {
					t.Fatalf("at first it waits for %+v, off since %v; want %+v", why, off, c.waits)
				}
				c.then(h, hr)
				if failed {
					h.q.edit(func() { h.q.fail = func(string) bool { return true } })
					h.turn()
					h.wantHold(store.HoldWanted, holdWhy{})
					h.q.edit(func() { h.q.fail = nil })
				}
				h.turn()
				h.wantHold(store.HoldRelease, holdWhy{c.ends, holdWeb})
			})
		}
	}
}

// The jobs of a run that was over at the last read are not asked for again, until
// it is started once more. That can begin and end between two reads.
func TestHoldReadsAFinishedRunOnce(t *testing.T) {
	h := newHeldFixture(t)
	h.held()
	now := h.e.now()
	hr := h.q.add(holdWeb, 50, now, "completed", []string{"docs"}, "completed")
	hr.jobs[0].Completed = &now
	for i, want := range []int{1, 0, 0} {
		h.jobLists(50)
		if h.turn(); h.jobLists(50) != want {
			t.Fatalf("read %d asked for its jobs again", i)
		}
	}
	h.q.edit(func() { hr.run.Attempt = 2 })
	h.givenUp(hr)
	h.turn()
	h.wantHold(store.HoldRelease, holdWhy{holdJobEnded, holdWeb})
}

// GitHub can show a run as over before it lists its jobs, or before it shows each
// of them as over. Such a run is read again, also one that is on no list any more,
// and so is one that is shown as open once more.
func TestHoldReadsAFinishedRunAgain(t *testing.T) {
	for name, c := range map[string]struct {
		jobs []github.Job
		old  bool   // it was started again
		then string // the run, when its last job is there
	}{
		"it has no jobs yet":          {[]github.Job{}, false, "completed"},
		"an old one, no new jobs yet": {[]github.Job{}, true, "completed"},
		"a job is not over":           {[]github.Job{{ID: 500, Attempt: 1, Status: "in_progress", Labels: []string{"docs"}}}, false, "completed"},
		"it is open again":            {[]github.Job{{ID: 500, Attempt: 1, Status: "completed", Labels: []string{"docs"}}}, false, "in_progress"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.held()
			now := h.e.now()
			hr := h.q.add(holdWeb, 50, now, "completed", nil)
			h.q.edit(func() { hr.jobs = c.jobs })
			if c.old {
				h.q.edit(func() {
					hr.run.Status, hr.run.Attempt, hr.run.Created, hr.run.Started = "queued", 2, now.Add(-24*time.Hour), &now
				})
				h.turn()
				h.q.edit(func() { hr.run.Status = "completed" })
			}
			h.turn()
			h.wantHold(store.HoldWanted, holdWhy{})
			h.givenUp(hr)
			h.q.edit(func() { hr.run.Status = c.then })
			h.turn()
			h.wantHold(store.HoldRelease, holdWhy{holdJobEnded, holdWeb})
		})
	}
}

// Nothing of a run is read again once it is over with all its jobs. One without
// jobs may still get them, until this attempt is ten minutes old.
func TestHoldRunIsDone(t *testing.T) {
	long := judgedAt.Add(-store.RunJobsWait)
	for name, c := range map[string]struct {
		run  github.Run
		jobs []github.Job
		want bool
	}{
		"over, with its job":           {github.Run{Status: "completed", Created: judgedAt}, []github.Job{{Status: "completed"}}, true},
		"over, a job is not":           {github.Run{Status: "completed", Created: long}, []github.Job{{Status: "completed"}, {Status: "queued"}}, false},
		"over, no jobs yet":            {github.Run{Status: "completed", Created: judgedAt}, nil, false},
		"over, no jobs for so long":    {github.Run{Status: "completed", Created: long}, nil, true},
		"over, jobs of an attempt ago": {github.Run{Status: "completed", Attempt: 2, Created: long, Started: &judgedAt}, []github.Job{{Attempt: 1, Status: "completed"}}, false},
		"not over":                     {github.Run{Status: "in_progress", Created: long}, []github.Job{{Status: "completed"}}, false},
		"deleted":                      {github.Run{Status: "completed", Conclusion: runGone, Created: judgedAt}, nil, true},
	} {
		if got := (holdRun{c.run, c.jobs}).done(judgedAt); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// client is what the reads of a hold are made with.
func (h *heldFixture) client() *github.Client {
	h.t.Helper()
	cred, ok, err := h.e.srv.scalerCredential(h.t.Context())
	if err != nil || !ok {
		h.t.Fatal(ok, err)
	}
	client, err := h.e.srv.fastClientKeeping(cred, func(int) {}, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return client
}

// A job that was open and that its run no longer lists is looked up by its id.
// One that GitHub does not have either has ended without a runner.
func TestHoldFollowsJobs(t *testing.T) {
	h := newHeldFixture(t)
	h.held()
	waiting := h.job("queued", "", 0) // GitHub still answers for this one
	s := h.e.srv
	machines, _, _, err := s.heldMachines(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	hr := h.q.add(holdWeb, 50, h.e.now(), "in_progress", []string{"docs"}, "queued")
	jobs := slices.Clone(hr.jobs)
	for _, id := range []int64{waiting, 777} {
		jobs = append(jobs, github.Job{ID: id, Attempt: 1, Status: "queued", Labels: customS})
	}
	done := github.Job{ID: 778, Attempt: 1, Status: "completed", Labels: customS}
	r := s.readHolds(t.Context(), h.client(), 2, machines, map[string]map[int64]holdRun{holdWeb: {50: {hr.run, append(jobs, done)}}})
	got := map[int64]string{}
	for _, j := range r.runs[holdWeb][50].jobs {
		got[j.ID] = j.Status
	}
	if len(r.failed) != 0 || len(got) != 3 || got[500] != "queued" || got[waiting] != "queued" || got[777] != "completed" {
		t.Errorf("read %v, failed %v", got, r.failed)
	}
}

// What there was no time for was not read, also when GitHub was never asked for it.
// Otherwise a repository without an answer would be one without jobs.
func TestHoldReadRunsOutOfTime(t *testing.T) {
	const first = "acme/api"
	h := newHeldFixture(t)
	h.admit(first, holdWeb)
	h.held()
	s := h.e.srv
	machines, settings, _, err := s.heldMachines(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, lists := h.client(), 0
	after := client.AfterResponse
	// The time is over with GitHub's last answer about the first repository. That
	// list is as it was before, so its content is in the cache already.
	client.AfterResponse = func(ctx context.Context, rate github.Rate, failure *github.HTTPError) error {
		if rate.Path == "/repos/"+first+"/actions/runs" {
			if lists++; lists == len(github.ListsForHold)+1 {
				defer cancel()
			}
		}
		return after(ctx, rate, failure)
	}
	r := s.readHolds(ctx, client, 1, machines, nil)
	if want := map[string]holdWhy{holdWeb: {holdReadFailed, holdWeb}}; !maps.Equal(r.failed, want) {
		t.Errorf("not read: %+v, want %+v", r.failed, want)
	}
	if err := s.watchHold(t.Context(), machines[0], r, watchedRepos(settings)); err != nil {
		t.Fatal(err)
	}
	if why, off := h.waits(); why != (holdWhy{holdReadFailed, holdWeb}) || !off.IsZero() {
		t.Errorf("it waits for %+v, off since %v", why, off)
	}
}

// The reads of each minute leave the last tenth of an hour's requests to the jobs
// behind a start: 300 of our own cap of 3,000, and as many of what GitHub has left
// above the floor. A read that doesn't fit is none, so the wait begins again.
func TestHoldReadsLeaveTheLastTenth(t *testing.T) {
	for _, c := range []struct {
		used, left int // left -1: GitHub says nothing of it
		why        string
	}{
		{2680, -1, ""}, {2700, -1, holdReadFailed},
		{0, 320, ""}, {0, 300, holdReadFailed},
	} {
		t.Run(fmt.Sprintf("%d used, %d left", c.used, c.left), func(t *testing.T) {
			h := newHeldFixture(t)
			h.held()
			h.minute()
			h.spent(c.used, c.left, time.Hour)
			sent, _ := h.cost(h.follow)
			refused := c.why != ""
			if why, off := h.waits(); why.Why != c.why || off.IsZero() != refused || (sent == 0) != refused {
				t.Errorf("%d requests, waits for %+v, off since %v; want %q", sent, why, off, c.why)
			}
		})
	}
}

// Who may use the runners must be a list that GitHub gives. A group that lets
// others in later, or one of the enterprise, is none.
func TestHoldNeedsAClosedGroup(t *testing.T) {
	for name, c := range map[string]struct {
		visibility string
		inherited  any
		listed     int64
		want       holdWhy
	}{
		"selected repositories":  {"selected", false, 7, holdWhy{}},
		"every repository":       {"all", false, 7, holdWhy{holdGroupOpen, "ci"}},
		"every private one":      {"private", false, 7, holdWhy{holdGroupOpen, "ci"}},
		"of the enterprise":      {"selected", true, 7, holdWhy{holdGroupOpen, "ci"}},
		"nobody says whether so": {"selected", nil, 7, holdWhy{holdGroupOpen, "ci"}},
		"not listed":             {"selected", false, 8, holdWhy{holdReadFailed, "acme:7"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.hub(func() { h.visibility, h.inherited, h.listedGroup = c.visibility, c.inherited, c.listed })
			for range 4 {
				h.turn()
			}
			holds, err := h.e.st.ScalerHolds(t.Context())
			if err != nil || len(holds) > 0 != (c.want.Why == "") || h.e.srv.scaler.holds.refused[h.id[0]].why != c.want {
				t.Errorf("%d holds, refused for %+v, %v", len(holds), h.e.srv.scaler.holds.refused, err)
			}
		})
	}
}

// What would end the hold at once lets none be asked for, and is said. When it is
// gone the machine is held.
func TestHoldIsNotAskedForInVain(t *testing.T) {
	for name, c := range map[string]struct {
		with, undo func(h *heldFixture)
		want       holdWhy
	}{
		"the jobs are read every two minutes": {func(h *heldFixture) { h.queueEvery(2 * time.Minute) }, func(h *heldFixture) { h.queueEvery(time.Minute) },
			holdWhy{holdQueueSlow, ""}},
		"a repository that nobody reads": {func(h *heldFixture) { h.hub(func() { h.admits = []string{holdWeb, "acme/docs"} }) },
			func(h *heldFixture) { h.hub(func() { h.admits = []string{holdWeb} }) }, holdWhy{holdNotWatched, "acme/docs"}},
		"a job waits for an approval": {func(h *heldFixture) { h.q.add(holdWeb, 50, h.e.now(), "waiting", customS, "waiting") },
			func(h *heldFixture) { h.q.edit(func() { h.q.runs[holdWeb] = nil }) }, holdWhy{holdApproval, holdWeb}},
		"the runs can't be read": {func(h *heldFixture) { h.q.edit(func() { h.q.fail = func(string) bool { return true } }) },
			func(h *heldFixture) { h.q.edit(func() { h.q.fail = nil }) }, holdWhy{holdReadFailed, holdWeb}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			c.with(h)
			for range 4 {
				h.turn()
			}
			holds, err := h.e.st.ScalerHolds(t.Context())
			if got := h.e.srv.scaler.holds.refused[h.id[0]].why; err != nil || len(holds) != 0 || got != c.want {
				t.Fatalf("%+v, %v, refused for %+v", holds, err, got)
			}
			c.undo(h)
			h.asks()
		})
	}
}

// GitHub is read for a machine only while a decision wants to stop it. One that
// could not be held is left alone for two minutes. A run that came after the
// decision and has no jobs yet is reason enough.
func TestHoldIsWantedForAWhile(t *testing.T) {
	h := newHeldFixture(t)
	s, id := h.e.srv, h.id[0]
	h.q.add(holdWeb, 50, h.e.now(), "queued", nil).jobs = []github.Job{}
	for age, want := range map[time.Duration]int{0: 1, holdWantFor: 1, holdWantFor + time.Second: 0, -time.Second: 0} {
		s.scaler.holds.want[id] = holdWanted{at: h.e.now().Add(-age)}
		if machines, _, _, err := s.heldMachines(t.Context()); err != nil || len(machines) != want {
			t.Errorf("wanted %v ago: %d machines, %v", age, len(machines), err)
		}
	}
	h.wanted(id)
	s.wantHold(id, holdWanted{vm: testVM(0)})
	h.follow()
	if got := s.scaler.holds.refused[id].why; got != (holdWhy{holdRunNoJobs, holdWeb}) {
		t.Fatalf("refused for %+v", got)
	}
	for age, want := range map[time.Duration]bool{0: false, refusedPause - time.Second: false, refusedPause: true, -time.Second: true} {
		s.scaler.holds.refused[id] = holdRefused{at: h.e.now().Add(-age)}
		if hold, err := s.openHold(t.Context(), id); err != nil || hold.ask != want {
			t.Errorf("refused %v ago: asked for again %v, %v", age, hold.ask, err)
		}
	}
}

// One read asks GitHub for so much and no more: what it did not get to proves
// nothing, and the reason says it.
func TestHoldReadsNoMoreThanItMay(t *testing.T) {
	h := newHeldFixture(t)
	h.held()
	for i := range holdReads { // GitHub lists 100 on a page
		h.q.add(holdWeb, int64(1000+i), h.e.now().Add(-24*time.Hour), []string{"queued", "in_progress", "waiting"}[i%3], []string{"docs"}, "queued")
	}
	h.quiet(holdEvery)
	before := h.asked()
	h.follow()
	if n := h.asked() - before; n != holdReads {
		t.Errorf("%d requests", n)
	}
	if why, off := h.waits(); why.Why != refusedTooMuch || !off.IsZero() {
		t.Errorf("it waits for %+v, off since %v", why, off)
	}
}
