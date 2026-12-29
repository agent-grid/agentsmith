package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// A run that is in progress while the queued runs are listed, and queued again
// before those in progress are (#892), is in neither list. When the store does
// not hold it as open, only the second queued list shows it. The read must have
// its waiting job, or complete_as_of says that nothing waits.
func TestRunQueuedAgainBetweenTheLists(t *testing.T) {
	for name, stored := range map[string]bool{"a new run": false, "a finished run started again": true} {
		t.Run(name, func(t *testing.T) {
			e := newQueueEnv(t, "acme/web")
			var run *hubRun
			if stored {
				run = e.hub.add("acme/web", 1, e.t0.Add(-time.Hour), "completed", selfHosted, "completed")
			}
			e.full()
			began := e.t0.Add(30 * time.Second)
			if !stored {
				run = e.hub.add("acme/web", 1, began, "in_progress", selfHosted, "in_progress")
			}
			moved := false
			e.hub.edit(func() {
				if stored {
					run.run.Status, run.run.Attempt, run.run.Started, run.run.Updated = "in_progress", 2, &began, began
				}
				e.hub.tick = func(path string) {
					if moved || !strings.Contains(path, "status=in_progress") {
						return
					}
					moved = true
					at := e.t0.Add(time.Minute)
					run.run.Status, run.run.Updated = "queued", at
					run.jobs = append(run.jobs, github.Job{ID: 77, Attempt: run.run.Attempt, Name: "next", Status: "queued", Created: at, Started: &at, Labels: selfHosted})
				}
			})
			e.read(time.Minute)
			q := e.queue()
			if !moved || len(q.Ready) != 1 || q.Ready[0].ID != 77 || q.Ready[0].EarlierRead {
				t.Errorf("the read lacks the waiting job: moved %v, %+v", moved, q.Ready)
			}
			if at := e.complete(); at != time.Minute {
				t.Errorf("complete_as_of %s, want the read's time", at)
			}
		})
	}
}

// The second queued list is asked for with the ETag of the first, so it counts
// as a request only when the list changed in between.
func TestTheSecondQueuedListIsConditional(t *testing.T) {
	e := queueTest(t, "acme/web")
	run := e.hub.add("acme/web", 1, e.t0, "queued", selfHosted, "queued")
	read := func(at time.Duration, on func(path string)) (tags []string, counted int) {
		t.Helper()
		before := e.fastCount()
		e.hub.edit(func() { e.hub.paths, e.hub.etags, e.hub.tick = nil, nil, on })
		e.read(at)
		var lists []string
		e.hub.edit(func() {
			for i, p := range e.hub.paths {
				if _, status, ok := strings.Cut(p, "status="); ok {
					lists, tags = append(lists, status), append(tags, e.hub.etags[i])
				}
			}
		})
		// Those asked for at once come in any order.
		asked, from := slices.Clone(lists), 0
		for _, together := range queueLists {
			to := min(from+len(together), len(asked))
			if slices.Sort(asked[from:to]); !slices.Equal(asked[from:to], slices.Sorted(slices.Values(together))) {
				t.Fatalf("lists asked for: %q", lists)
			}
			from = to
		}
		if from != len(asked) {
			t.Fatalf("lists asked for: %q", lists)
		}
		return tags, e.fastCount() - before
	}
	// The first read: every list and the jobs count, the second queued list not.
	last := queueListCount - 1
	if tags, n := read(time.Minute, nil); tags[0] != "" || tags[last] == "" || n != queueListCount {
		t.Errorf("the first read: ETags %q, %d requests counted, want %d", tags, n, queueListCount)
	}
	if tags, n := read(2*time.Minute, nil); tags[0] == "" || tags[0] != tags[last] || n != 0 {
		t.Errorf("nothing changed: ETags %q, %d requests counted, want 0", tags, n)
	}
	// The run starts after the first list: that list, the one in progress and
	// the jobs changed.
	at := e.t0.Add(3 * time.Minute)
	started := false
	_, n := read(3*time.Minute, func(path string) {
		if !started && strings.Contains(path, "status=in_progress") {
			started = true
			run.run.Status, run.run.Updated = "in_progress", at
			run.jobs[0].Status, run.jobs[0].Started = "in_progress", &at
		}
	})
	if n != 3 {
		t.Errorf("a run started between the lists: %d requests counted, want 3", n)
	}
	if q := e.queue(); len(q.Waiting) != 0 {
		t.Errorf("a run that started still waits: %+v", q.Waiting)
	}
}

// GitHub answers the second queued list from before the run started: the read
// keeps the newer state, and with it the job that waits now.
func TestAnOutdatedSecondQueuedList(t *testing.T) {
	e := queueTest(t, "acme/web")
	created, started := e.t0.Add(30*time.Second), e.t0.Add(time.Minute)
	run := e.hub.add("acme/web", 1, created, "queued", selfHosted, "queued")
	queued := 0
	e.hub.edit(func() {
		e.hub.tick = func(path string) {
			switch {
			case strings.Contains(path, "status=queued"):
				if queued++; queued == 2 {
					run.run.Status, run.run.Updated = "queued", created
				}
			case strings.Contains(path, "status=in_progress"):
				run.jobs[0].Status, run.jobs[0].Started = "in_progress", &started
				run.jobs = append(run.jobs, github.Job{ID: 77, Attempt: 1, Name: "next", Status: "queued", Created: started, Started: &started, Labels: selfHosted})
				fallthrough
			default:
				run.run.Status, run.run.Updated = "in_progress", started
			}
		}
	})
	e.read(time.Minute)
	if q := e.queue(); queued != 2 || len(q.Ready) != 1 || q.Ready[0].ID != 77 {
		t.Errorf("after %d queued lists the read lacks the waiting job: %+v", queued, q.Ready)
	}
	if at := e.complete(); at != time.Minute {
		t.Errorf("complete_as_of %s, want the read's time", at)
	}
}

// The same without a new updated_at, for a run of over 72 h: stored as queued
// again it would no longer be read with the queue, and nothing would say so.
func TestAnOutdatedSecondQueuedListOfTheSameTime(t *testing.T) {
	e := queueTest(t, "acme/web")
	run := e.hub.add("acme/web", 1, e.t0.Add(-96*time.Hour), "queued", selfHosted, "queued")
	queued := 0
	e.hub.edit(func() {
		e.hub.tick = func(path string) {
			if strings.Contains(path, "status=queued") {
				queued++
				run.run.Status = "queued"
				return
			}
			run.run.Status, run.jobs[0].Status = "in_progress", "in_progress"
		}
	})
	e.read(time.Minute)
	stored, err := e.s.Store.QueueRuns(t.Context(), "acme/web", e.now)
	if err != nil || queued != 2 || len(stored) != 1 || stored[0].Run.Status != "in_progress" || stored[0].Unread {
		t.Errorf("after %d queued lists: %+v, %v", queued, stored, err)
	}
}

// At the smallest read, two busy repositories are still both listed in each,
// once every list was read: the first time each counts, also an empty one.
func TestTheSecondQueuedListTakesNoRoom(t *testing.T) {
	e := queueTest(t, "acme/web", "acme/api")
	if err := e.s.Store.PutSetting(t.Context(), store.SettingGitHubRequestsPerHour, 240); err != nil {
		t.Fatal(err)
	}
	var runs []*hubRun
	for i, repo := range []string{"acme/web", "acme/api"} {
		runs = append(runs, e.hub.add(repo, int64(2*i+1), e.t0, "queued", selfHosted, "queued"), e.hub.add(repo, int64(2*i+2), e.t0, "in_progress", selfHosted, "in_progress"))
	}
	e.read(20 * time.Second)
	e.read(40 * time.Second)
	for n := range 4 {
		at := time.Duration(n+1) * 2 * time.Minute
		e.hub.touch(e.t0.Add(at), runs...)
		e.read(at)
		if e.status().Queue.ListCapped {
			t.Errorf("the read at %s left out a list", at)
		}
	}
}

func TestRunOlder(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	run := func(attempt int, after time.Duration) github.Run {
		return github.Run{Attempt: attempt, Updated: at.Add(after)}
	}
	for _, c := range []struct {
		a, b github.Run
		want bool
	}{
		{run(1, 0), run(1, time.Second), true},
		{run(1, time.Second), run(1, 0), false},
		{run(1, 0), run(1, 0), false},
		{run(0, 0), run(1, 0), false}, // no attempt is the first
		{run(1, time.Second), run(2, 0), true},
		{run(2, 0), run(1, time.Second), false},
	} {
		if got := c.a.Older(c.b); got != c.want {
			t.Errorf("%+v older than %+v: %t", c.a, c.b, got)
		}
	}
}
