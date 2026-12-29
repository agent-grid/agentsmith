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

// A held job counts beside a queued one while GitHub lists it: read again with
// nothing changed, or confirmed without a read. Once a read of the run leaves it out
// its row stays as it was, and says nothing any more.
func TestJobsBesideGoesByTheLastRead(t *testing.T) {
	e := queueTest(t, "acme/web")
	hr := e.hub.add("acme/web", 7, e.t0.Add(30*time.Second), "pending", selfHosted, "queued", "pending")
	beside := func(when string, want bool) {
		t.Helper()
		if held, ran, err := e.s.Store.JobsBeside(t.Context(), 7, 1, 70); err != nil || held != want || ran {
			t.Errorf("%s: held %v, ran %v, %v; want held %v", when, held, ran, err, want)
		}
	}
	e.read(time.Minute)
	beside("read", true)
	e.read(2 * time.Minute)
	beside("read again, nothing changed", true)
	if ok, err := e.s.Store.ConfirmUnchangedRunJobs(t.Context(), "acme/web", hr.run, e.now.Add(-time.Minute), e.now.Add(30*time.Second)); err != nil || !ok {
		t.Fatalf("not confirmed: %v", err)
	}
	beside("confirmed", true)
	e.hub.edit(func() { hr.jobs = hr.jobs[:1] })
	e.read(4 * time.Minute)
	beside("left out", false)
	var status string
	if err := e.s.Store.DB.QueryRow(`SELECT status FROM jobs WHERE id=71`).Scan(&status); err != nil || status != "pending" {
		t.Errorf("the row of the job that was left out is %q, %v", status, err)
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

// A new run starts while the lists of held and running runs are open at once,
// and GitHub answers the one of running runs first. If the run is still held
// when the other list is made, the read has it, whatever it does then. If it
// started in between, it is in neither list: only the next read has it
// (SPEC.md §3.1 "What stays open").
func TestAHeldRunThatStartsBetweenTheLists(t *testing.T) {
	for _, held := range heldStatuses {
		for _, tc := range []struct {
			name   string
			starts string // before the answer to the first request with this, after the running runs'
			ready  int
		}{
			{"after both", "status=queued", 1},
			{"between their answers", "status=" + held, 0},
		} {
			t.Run(held+" "+tc.name, func(t *testing.T) {
				e := queueTest(t, "acme/web")
				hr := e.hub.add("acme/web", 7, e.t0.Add(30*time.Second), held, selfHosted, "queued")
				running := false // their list was answered; read and set with the hub's lock
				e.hub.edit(func() {
					e.hub.gate = func(path string) {
						if !strings.Contains(path, "status="+held) {
							return
						}
						for until := time.Now().Add(10 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
							answered := false
							e.hub.edit(func() { answered = running })
							if answered {
								return
							}
						}
						t.Error("the list of running runs was not asked for beside that of held ones")
					}
					e.hub.tick = func(path string) {
						if running && strings.Contains(path, tc.starts) {
							hr.run.Status, hr.run.Updated = "in_progress", e.t0.Add(time.Minute)
						}
						running = running || strings.Contains(path, "status=in_progress")
					}
				})
				e.read(time.Minute)
				if q := e.queue(); len(q.Ready) != tc.ready {
					t.Errorf("ready %+v, want %d", q.Ready, tc.ready)
				}
				e.hub.edit(func() {
					if hr.run.Status != "in_progress" {
						t.Error("the run did not start during the read")
					}
					e.hub.gate, e.hub.tick = nil, nil
				})
				e.read(2 * time.Minute)
				if q := e.queue(); len(q.Ready) != 1 {
					t.Errorf("the next read: ready %+v, want its job", q.Ready)
				}
			})
		}
	}
}

// A run without jobs is asked for them twice in one read, once for each attempt.
// When it is held afterwards that begins anew, also when it is in no list and
// only the read of the run itself says so.
func TestARunHeldInNoListIsAskedTwiceAgain(t *testing.T) {
	e := queueTest(t, "acme/web")
	waits := 0
	e.s.jobs.wait = func(context.Context, time.Duration) { waits++ }
	hr := e.hub.add("acme/web", 7, e.t0.Add(30*time.Second), "queued", selfHosted)
	e.read(time.Minute)
	e.read(2 * time.Minute)
	if waits != 1 {
		t.Fatalf("queued: %d waits, want 1", waits)
	}
	e.hub.edit(func() {
		e.hub.tick = func(path string) {
			hr.run.Status = "pending"
			if strings.Contains(path, "status=") {
				hr.run.Status = "between two lists"
			}
		}
	})
	e.read(3 * time.Minute)
	if waits != 1 {
		t.Fatalf("held: %d waits, want none more", waits)
	}
	e.hub.edit(func() { e.hub.tick, hr.run.Status = nil, "queued" })
	e.read(4 * time.Minute)
	if waits != 2 {
		t.Errorf("let go: %d waits, want one more", waits)
	}
}

// The first lists of a repository all count, more than a read keeps room for.
// It goes over by those and no more, and the job lists keep their share.
func TestFirstListsTakeAReadOverItsRequests(t *testing.T) {
	repos := []string{"acme/a", "acme/b", "acme/c", "acme/d", "acme/e", "acme/f"}
	e := queueTest(t, repos...)
	e.s.jobs.requestLimit = 1260 // 42 a read at 120 s, 14 of them for job lists
	for i, repo := range repos {
		for j := range 3 {
			e.hub.add(repo, int64(10*i+j+1), e.t0.Add(30*time.Second), "queued", selfHosted, "queued")
		}
	}
	e.hub.edit(func() { e.hub.paths = nil })
	e.read(2 * time.Minute)
	if n, jobs := e.fastCount(), e.hub.jobReads(); n != 44 || jobs != 14 {
		t.Errorf("%d requests counted, %d of them job lists; want 44 (six repositories' five lists) and 14", n, jobs)
	}
	if q := e.status().Queue; q.Failed || q.ListCapped || q.RunsUnread != 4 {
		t.Errorf("the read: %+v; want a success with 4 runs unread", q)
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
