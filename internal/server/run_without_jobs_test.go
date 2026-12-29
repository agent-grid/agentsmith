package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// unread fails unless n runs are unread, and stops held just then.
func (e *queueEnv) unread(when string, n int) {
	e.Helper()
	if q := e.status().Queue; q.Failed || q.RunsUnread != n || (e.holds() != "") != (n > 0) || n > 0 && e.complete() >= 0 {
		e.Errorf("%s: %d unread, failed %v, stops held: %q; want %d", when, q.RunsUnread, q.Failed, e.holds(), n)
	}
}

// A run that GitHub lists before it has created its jobs is not read (#865):
// neither the fast read nor a full sync says that nothing waits.
func TestARunListedWithoutJobsIsUnread(t *testing.T) {
	e := newQueueEnv(t, "acme/web")
	e.full()
	e.read(time.Minute)
	e.unread("no runs", 0)
	hr := e.hub.add("acme/web", 7, e.t0.Add(119*time.Second), "queued", selfHosted)
	e.read(2 * time.Minute)
	e.unread("without jobs", 1)
	if open, err := e.s.Store.QueueRuns(t.Context(), "acme/web", e.now); err != nil || len(open) != 1 || !open[0].Unread {
		t.Errorf("%+v %v, want it first in the next read", open, err)
	}
	e.now = e.t0.Add(150 * time.Second)
	e.full()
	e.unread("after a full sync", 1)
	// GitHub creates its jobs, and does not move the run's updated_at.
	at := e.t0.Add(171 * time.Second)
	e.hub.edit(func() {
		hr.jobs = []github.Job{{ID: 70, Attempt: 1, Name: "job-0", Status: "queued", Created: at, Started: &at, Labels: selfHosted}}
	})
	e.read(3 * time.Minute)
	e.unread("with jobs", 0)
	if q := e.queue(); len(q.Ready) != 1 {
		t.Errorf("waiting %+v, want its job", q.Waiting)
	}
}

// One that stays without jobs holds stops for 10 minutes and never again for
// this attempt, also over a restart of the server. Started again, or let go
// after it was held, it does again.
func TestARunThatStaysWithoutJobs(t *testing.T) {
	e := newQueueEnv(t, "acme/web")
	e.full()
	hr := e.hub.add("acme/web", 7, e.t0, "queued", selfHosted)
	restart := func() {
		s, err := New(e.s.Cfg, e.s.Store, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.Now, s.jobs.githubBase, s.jobs.wait = e.s.Now, e.s.jobs.githubBase, e.s.jobs.wait
		e.s = s
	}
	for m := 1; m <= 14; m++ {
		if m == 5 || m == 12 {
			restart()
		}
		e.read(time.Duration(m) * time.Minute)
		want := 0
		if m < 10 {
			want = 1
		}
		e.unread(fmt.Sprint("minute ", m), want)
	}
	at := e.t0.Add(15 * time.Minute)
	e.hub.rerun(hr, at)
	e.hub.edit(func() { hr.jobs = nil })
	e.read(16 * time.Minute)
	e.unread("started again", 1)
	e.now = e.t0.Add(16*time.Minute + 30*time.Second)
	e.full() // its rows of open runs have no start of the attempt
	e.unread("started again, a full sync", 1)
	e.read(25 * time.Minute)
	e.unread("started again 10 minutes ago", 0)

	e.hub.edit(func() { hr.run.Status, hr.run.Updated = "pending", e.t0.Add(26*time.Minute) })
	e.full() // a list by status does not have it
	e.read(27 * time.Minute)
	e.unread("held", 0)
	e.hub.edit(func() { hr.run.Status, hr.run.Updated = "queued", e.t0.Add(28*time.Minute) })
	e.read(29 * time.Minute)
	e.unread("let go", 1)
	e.read(39 * time.Minute)
	e.unread("let go 10 minutes ago", 0)
}

// A re-run of the failed jobs: GitHub lists the first attempt's jobs and copies
// of those that passed before the job that runs again.
func TestARerunWithOnlyCopiesIsUnread(t *testing.T) {
	e := newQueueEnv(t, "acme/web")
	hr := e.hub.add("acme/web", 7, e.t0.Add(-time.Hour), "completed", selfHosted, "completed", "completed")
	e.full()
	first := slices.Clone(hr.jobs)
	at := e.t0.Add(time.Minute)
	e.hub.rerun(hr, at)
	var waits, copied github.Job
	e.hub.edit(func() {
		waits, copied = hr.jobs[0], first[0]
		copied.ID, copied.Attempt, copied.Created = 79, 2, at.Add(2*time.Second)
		hr.jobs = append(slices.Clone(first), copied)
	})
	e.read(2 * time.Minute)
	e.unread("copies", 1)
	e.now = e.t0.Add(150 * time.Second)
	e.full()
	e.unread("copies, a full sync", 1)
	e.hub.edit(func() { hr.jobs = append(slices.Clone(hr.jobs), waits) })
	e.read(3 * time.Minute)
	e.unread("the job that runs again", 0)
	if q := e.queue(); len(q.Ready) != 1 {
		t.Errorf("waiting %+v, want the job that runs again", q.Waiting)
	}
}

// The read asks once more, after a moment, so the usual delay of a few seconds
// holds nothing. A run that stays without jobs costs that once for each attempt.
func TestTheReadAsksAgainForJobsToCome(t *testing.T) {
	for _, late := range []bool{false, true} {
		e := newQueueEnv(t, "acme/web")
		e.full()
		hr := e.hub.add("acme/web", 7, e.t0.Add(59*time.Second), "queued", selfHosted)
		var waits []time.Duration
		e.s.jobs.wait = func(_ context.Context, d time.Duration) {
			waits = append(waits, d)
			if !late {
				at := e.t0.Add(time.Minute)
				e.hub.edit(func() {
					hr.jobs = []github.Job{{ID: 70, Attempt: 1, Name: "job-0", Status: "queued", Created: at, Started: &at, Labels: selfHosted}}
				})
			}
		}
		want := 0
		if late {
			want = 1
		}
		for m := 1; m <= 3; m++ {
			e.read(time.Duration(m) * time.Minute)
			e.unread(fmt.Sprint("minute ", m), want)
		}
		if !slices.Equal(waits, []time.Duration{queueJobsWait}) {
			t.Errorf("late %v: waited %v, want once", late, waits)
		}
		if waits = nil; late {
			e.hub.rerun(hr, e.t0.Add(200*time.Second))
			e.hub.edit(func() { hr.jobs = nil })
			e.read(4 * time.Minute)
			e.read(5 * time.Minute)
			e.unread("started again", 1)
			if len(waits) != 1 {
				t.Errorf("started again: waited %v, want once", waits)
			}
		}
	}
}

// Once for each attempt, also when a read in between does not get the run's
// jobs. An answer that could not be stored does not count, and a run that is over
// is forgotten.
func TestAskingAgainIsRemembered(t *testing.T) {
	e := newQueueEnv(t, "acme/web")
	e.full()
	hr := e.hub.add("acme/web", 7, e.t0.Add(59*time.Second), "queued", selfHosted)
	exec := func(sql string) {
		if _, err := e.s.Store.DB.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	job := []github.Job{{ID: 70, Attempt: 1, Name: "job-0", Status: "queued", Created: e.t0.Add(time.Minute), Labels: selfHosted}}
	waits := 0
	e.s.jobs.wait = func(context.Context, time.Duration) {
		if waits++; waits == 1 {
			exec(`CREATE TRIGGER no_jobs BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'full'); END`)
			e.hub.edit(func() { hr.jobs = job })
		}
	}
	e.now = e.t0.Add(time.Minute)
	if _, err := e.s.queueCycle(t.Context()); err == nil && !e.status().Queue.Failed || waits != 1 {
		t.Fatalf("%v, waited %d times; want a read that fails when it stores the jobs", err, waits)
	}
	exec(`DROP TRIGGER no_jobs`)
	e.hub.edit(func() { hr.jobs = nil })
	e.read(2 * time.Minute)
	e.unread("asked again", 1)
	if waits != 2 {
		t.Errorf("waited %d times, want 2: the first answer was not stored", waits)
	}
	e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.Contains(path, "/jobs") } })
	e.read(3 * time.Minute)
	e.hub.edit(func() { e.hub.fail = nil })
	e.read(4 * time.Minute)
	e.unread("after a read without it", 1)
	if waits != 2 {
		t.Errorf("waited %d times, want 2", waits)
	}
	e.hub.edit(func() { hr.run.Status, hr.run.Updated, hr.jobs = "completed", e.t0.Add(4*time.Minute), nil })
	e.read(5 * time.Minute)
	e.read(6 * time.Minute)
	if n := len(e.s.jobs.queueEarly); n != 0 {
		t.Errorf("%d runs remembered, want none", n)
	}
}

// GitHub's clock ahead of the server's: still once.
func TestAskingAgainWithGitHubsClockAhead(t *testing.T) {
	e := newQueueEnv(t, "acme/web")
	e.full()
	e.hub.add("acme/web", 7, e.t0.Add(62*time.Second), "queued", selfHosted)
	waits := 0
	e.s.jobs.wait = func(context.Context, time.Duration) { waits++ }
	e.read(time.Minute)
	e.read(2 * time.Minute)
	e.unread("without jobs", 1)
	if waits != 1 {
		t.Errorf("waited %d times, want once", waits)
	}
}

// Asking again is no part of the read's success: when GitHub fails or refuses
// it, or no time is left for it, the run is unread and the read stands.
func TestAskingAgainMayFail(t *testing.T) {
	for name, tc := range map[string]struct {
		late  bool // the lists take most of the read's time
		edit  func(h *queueHub)
		again [2]int // the job lists asked for again: at least, at most
	}{
		"fails":   {false, func(h *queueHub) { h.fail = func(string) bool { return true } }, [2]int{2*queueParallel + 1, 2*queueParallel + 1}},
		"refused": {false, func(h *queueHub) { h.refuse = func(string) bool { return true } }, [2]int{1, queueParallel}},
		"no time": {true, nil, [2]int{}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newQueueEnv(t, "acme/web")
			e.full()
			e.appPace() // room for every run twice
			// Three groups: after a refusal in the first, the others are not sent.
			const runs = 2*queueParallel + 1
			asked := func() (n int) {
				e.hub.edit(func() {
					for _, p := range e.hub.paths {
						if strings.Contains(p, "/jobs") {
							n++
						}
					}
				})
				return n
			}
			first := 0
			for i := range int64(runs) {
				e.hub.add("acme/web", 7+i, e.t0.Add(59*time.Second), "queued", selfHosted)
			}
			waited := false
			e.s.jobs.wait = func(context.Context, time.Duration) {
				waited, first = true, asked()
				e.hub.edit(func() { tc.edit(e.hub) })
			}
			if tc.late {
				e.hub.edit(func() {
					e.hub.tick = func(path string) {
						if strings.Contains(path, "/jobs") && len(slices.DeleteFunc(slices.Clone(e.hub.paths), func(p string) bool { return !strings.Contains(p, "/jobs") })) == runs {
							e.pass(23 * time.Second)
						}
					}
				})
			}
			e.read(time.Minute)
			e.unread("the read stands", runs)
			if q := e.status().Queue; !q.ReadAt.Equal(e.t0.Add(time.Minute)) || q.PauseReason != "" || waited == tc.late {
				t.Errorf("%+v, waited %v", q, waited)
			}
			if n := asked() - first; waited && (n < tc.again[0] || n > tc.again[1]) {
				t.Errorf("asked again for %d job lists, want %d to %d", n, tc.again[0], tc.again[1])
			}
			// GitHub did not give them, so the next read asks again.
			e.hub.edit(func() { e.hub.fail, e.hub.refuse, e.hub.tick = nil, nil, nil })
			waited, tc.edit = false, func(*queueHub) {}
			e.read(3 * time.Minute)
			if !waited {
				t.Error("the next read did not ask again")
			}
		})
	}
}

// The server's clock is set back after a read saw the run let go: that time to
// come does not hold stops until the clock gets there.
func TestARunLetGoAtATimeToCome(t *testing.T) {
	e := newQueueEnv(t, "acme/web")
	hr := e.hub.add("acme/web", 7, e.t0.Add(-5*time.Hour), "pending", selfHosted)
	e.full()
	e.hub.edit(func() { hr.run.Status, hr.run.Updated = "queued", e.t0.Add(time.Minute) })
	e.read(time.Minute)
	e.unread("let go", 1)
	e.read(-3 * time.Hour)
	if q := e.status().Queue; q.RunsUnread != 0 {
		t.Errorf("%d unread, want none", q.RunsUnread)
	}
}
