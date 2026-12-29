package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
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
		if !slices.Equal(lists, queueLists) {
			t.Fatalf("lists asked for: %q", lists)
		}
		return tags, e.fastCount() - before
	}
	// The first read: two lists and the jobs count, the second queued list not.
	if tags, n := read(time.Minute, nil); tags[0] != "" || tags[2] == "" || n != 3 {
		t.Errorf("the first read: ETags %q, %d requests counted, want 3", tags, n)
	}
	if tags, n := read(2*time.Minute, nil); tags[0] == "" || tags[0] != tags[2] || n != 0 {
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
