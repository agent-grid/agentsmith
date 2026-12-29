package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

var heldStatuses = []string{"waiting", "pending", "requested"}

// GitHub lists a run with a held job as held, also while its other jobs run or
// wait for a runner (#962). One fast read must have them all, or complete_as_of
// says that nothing waits.
func TestAHeldRunWithOtherJobsIsRead(t *testing.T) {
	for _, held := range heldStatuses {
		t.Run(held, func(t *testing.T) {
			e := queueTest(t, "acme/web")
			e.hub.add("acme/web", 7, e.t0.Add(30*time.Second), held, selfHosted, "in_progress", "queued", "pending")
			e.read(time.Minute)
			if q := e.queue(); len(q.Ready) != 1 || q.Ready[0].ID != 71 || q.Ready[0].EarlierRead || q.Pending != 1 {
				t.Errorf("ready %+v, %d pending; want job 71 ready and one pending", q.Ready, q.Pending)
			}
			now := e.s.Now()
			if live, err := e.s.Store.OpenJobTotals(t.Context(), now.Add(-waitingHorizon), now); err != nil || live.Running != 1 {
				t.Errorf("totals %+v, %v; want one running", live, err)
			}
			if at := e.complete(); at != time.Minute || e.holds() != "" {
				t.Errorf("complete_as_of %s, stops held: %q; want the read's time and none", at, e.holds())
			}
		})
	}
}

// While nothing changes, a run whose open jobs are all held costs no counted
// request and holds no stop. When GitHub lets one job go and moves neither the
// run's status nor its updated_at, the next read has it.
func TestARunWithAllJobsHeld(t *testing.T) {
	for _, held := range heldStatuses {
		t.Run(held, func(t *testing.T) {
			e := queueTest(t, "acme/web")
			hr := e.hub.add("acme/web", 7, e.t0.Add(30*time.Second), held, selfHosted, held, held)
			e.read(time.Minute)
			counted := e.fastCount()
			for m := 2; m <= 4; m++ {
				e.read(time.Duration(m) * time.Minute)
				if n := e.fastCount(); n != counted || len(e.queue().Ready) != 0 {
					t.Errorf("minute %d: %d requests counted, want %d; ready %+v", m, n, counted, e.queue().Ready)
				}
				e.unread("all held", 0)
			}
			e.hub.edit(func() { hr.jobs[0].Status = "queued" })
			e.read(5 * time.Minute)
			if q := e.queue(); len(q.Ready) != 1 || q.Ready[0].ID != 70 {
				t.Errorf("one let go: ready %+v, want job 70", q.Ready)
			}
		})
	}
}

// A run held for days, with nothing changed, is not asked for its jobs at all.
func TestARunHeldForDaysIsNotRead(t *testing.T) {
	for _, held := range heldStatuses {
		e, _ := heldRun(t, 5*24*time.Hour, held)
		e.hub.edit(func() { e.hub.paths = nil })
		e.read(4 * time.Minute)
		if n := e.hub.jobReads(); n != 0 || e.holds() != "" || e.complete() != 4*time.Minute {
			t.Errorf("%s: %d job lists, stops held: %q, complete_as_of %s; want none, none and the read's time", held, n, e.holds(), e.complete())
		}
	}
}

// The jobs of a held run are not known when GitHub did not give them, when they
// were read long before the queue, or at a time to come: stops are held.
func TestAHeldRunNotReadHoldsStops(t *testing.T) {
	for _, held := range heldStatuses {
		t.Run(held, func(t *testing.T) {
			e := queueTest(t, "acme/web")
			e.hub.add("acme/web", 7, e.t0.Add(30*time.Second), held, selfHosted, "in_progress", held)
			fail := func(on bool) {
				e.hub.edit(func() {
					if e.hub.fail = nil; on {
						e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/jobs") }
					}
				})
			}
			fail(true)
			e.read(time.Minute)
			e.unread("its jobs failed", 1)
			fail(false)
			e.read(2 * time.Minute)
			e.unread("read", 0)

			readAt := func(at time.Time) {
				if _, err := e.s.Store.DB.Exec(`UPDATE runs SET jobs_read_at=? WHERE id=7`, at.Unix()); err != nil {
					t.Fatal(err)
				}
			}
			old := e.now.Add(-2 * time.Minute)
			readAt(old)
			e.unread("read long before", 1)
			if q := e.status().Queue; q.Oldest == nil || !q.Oldest.Equal(old) {
				t.Errorf("the oldest read is %v, want %s", q.Oldest, old)
			}
			readAt(e.now.Add(time.Hour))
			e.unread("read at a time to come", 1)
			if err := e.s.Store.ForgetReadsAhead(t.Context()); err != nil {
				t.Fatal(err)
			}
			var left int
			if err := e.s.Store.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE id=7 AND jobs_read_at IS NOT NULL`).Scan(&left); err != nil || left != 0 {
				t.Errorf("the read at a time to come was kept: %d, %v", left, err)
			}
		})
	}
}

// A run held as a whole has no jobs yet. Until 10 minutes after it began GitHub
// may only be late with them, so it is unread as a queued one is (#865). Its
// jobs count once it is let go.
func TestAHeldRunWithoutJobs(t *testing.T) {
	e := queueTest(t, "acme/web")
	waits := 0
	e.s.jobs.wait = func(context.Context, time.Duration) { waits++ }
	hr := e.hub.add("acme/web", 7, e.t0.Add(30*time.Second), "pending", selfHosted)
	e.read(time.Minute)
	e.unread("just created", 1)
	e.read(11 * time.Minute)
	e.unread("held for over 10 minutes", 0)
	if waits != 0 {
		t.Errorf("the reads waited %d times for jobs of a held run, want none", waits)
	}
	at := e.t0.Add(12 * time.Minute)
	e.hub.edit(func() {
		hr.run.Status, hr.run.Updated = "queued", at
		hr.jobs = []github.Job{{ID: 70, Attempt: 1, Name: "job-0", Status: "queued", Created: at, Started: &at, Labels: selfHosted}}
	})
	e.read(13 * time.Minute)
	e.unread("let go", 0)
	if q := e.queue(); len(q.Ready) != 1 {
		t.Errorf("let go: ready %+v, want its job", q.Ready)
	}
}

// A new run that goes on from held to in progress while the lists are read is in
// one of them.
func TestAHeldRunThatStartsBetweenTheLists(t *testing.T) {
	for _, held := range heldStatuses {
		e := queueTest(t, "acme/web")
		hr := e.hub.add("acme/web", 7, e.t0.Add(30*time.Second), held, selfHosted, "queued")
		e.hub.edit(func() {
			e.hub.tick = func(path string) {
				if strings.Contains(path, "status=in_progress") {
					hr.run.Status, hr.run.Updated = "in_progress", e.t0.Add(time.Minute)
				}
			}
		})
		e.read(time.Minute)
		if q := e.queue(); len(q.Ready) != 1 {
			t.Errorf("%s: ready %+v, want its job", held, q.Ready)
		}
	}
}

// GitHub lets a run go while the lists are read and does not move its
// updated_at: the last list shows it queued. After days of being held only that
// state has it read with the queue.
func TestAHeldRunLetGoBetweenTheLists(t *testing.T) {
	for _, held := range []string{"waiting", "pending"} {
		e, hr := heldRun(t, 5*24*time.Hour, held)
		e.hub.edit(func() {
			queued := 0
			e.hub.tick = func(path string) {
				if strings.Contains(path, "status=queued") {
					if queued++; queued == 2 {
						hr.run.Status, hr.jobs[0].Status = "queued", "queued"
					}
				}
			}
		})
		e.read(4 * time.Minute)
		if q := e.queue(); len(q.Ready) != 1 || q.Ready[0].ID != 70 || e.complete() != 4*time.Minute {
			t.Errorf("%s: ready %+v, complete_as_of %s; want job 70 and the read's time", held, q.Ready, e.complete())
		}
	}
}
