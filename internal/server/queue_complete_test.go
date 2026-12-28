package server

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// complete is open_jobs.complete_as_of now, after t0; -1 when absent.
func (e *queueEnv) complete() time.Duration {
	e.Helper()
	o := mcpOpenJobs(e.status(), e.now)
	if o.CompleteAsOf == nil {
		return -1
	}
	return time.Time(*o.CompleteAsOf).Sub(e.t0)
}

// complete_as_of (#777) is the oldest read that the queue rests on, and is
// there only while nothing is missing or too old.
func TestQueueCompleteAsOf(t *testing.T) {
	const absent = time.Duration(-1)
	at := func(e *queueEnv, now, want time.Duration, what string) {
		t.Helper()
		e.now = e.t0.Add(now)
		if got := e.complete(); got != want {
			t.Fatalf("%s: %s, want %s; %+v", what, got, want, e.status().Queue)
		}
	}
	start := func(t *testing.T) *queueEnv {
		e := newQueueEnv(t, "acme/web")
		e.appPace()
		return e
	}
	t.Run("no run is open", func(t *testing.T) {
		e := start(t)
		e.full()
		at(e, 0, absent, "after a full sync alone, which reads no list of open runs")
		e.read(time.Minute)
		at(e, time.Minute, time.Minute, "after a read")
	})
	t.Run("a run read by the read before", func(t *testing.T) {
		e := start(t)
		e.hub.add("acme/web", 1, e.t0, "queued", selfHosted, "queued")
		e.full()
		e.read(time.Minute)
		at(e, time.Minute, time.Minute, "after a read")
		// The next read's own time is 60 s newer than what it has of the run.
		e.read(2 * time.Minute)
		if _, err := e.s.Store.DB.Exec(`UPDATE runs SET jobs_read_at = ? WHERE id = 1`, e.t0.Add(time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
		at(e, 2*time.Minute, time.Minute, "one run is older than read_at")
		at(e, 150*time.Second, time.Minute, "that run is 90 s old")
		at(e, 151*time.Second, absent, "that run is over 90 s old, read_at is not")
	})
	t.Run("runs left out", func(t *testing.T) {
		e := start(t)
		e.full()
		for i := range 60 {
			e.hub.add("acme/web", int64(i+1), e.t0.Add(time.Second), "queued", selfHosted, "queued")
		}
		e.read(time.Minute)
		if e.status().Queue.RunsUnread == 0 {
			t.Fatal("one read reached every run")
		}
		at(e, time.Minute, absent, "runs are unread")
		e.read(2 * time.Minute)
		at(e, 2*time.Minute, 2*time.Minute, "the next read got the rest, and the others again")
	})
	t.Run("a list that was cut", func(t *testing.T) {
		e := start(t)
		e.full()
		e.hub.add("acme/web", 1, e.t0, "queued", selfHosted, "queued")
		e.hub.edit(func() { e.hub.morePages = true })
		e.read(time.Minute)
		if !e.status().Queue.ListCapped {
			t.Fatal("the list is whole")
		}
		at(e, time.Minute, absent, "a list is not whole")
	})
	t.Run("the sync", func(t *testing.T) {
		e := start(t)
		e.full()
		e.read(time.Minute)
		at(e, time.Minute, time.Minute, "after both")
		gh := e.status()
		never := *gh.Queue
		never.NeverSynced = true
		if at := store.QueueCompleteAsOf(&never, e.now); at != nil {
			t.Fatalf("no full sync with this credential: %s", at)
		}
		gh.Stale = true // paused, disconnected or overdue, with a queue read that is new
		if o := mcpOpenJobs(gh, e.now); o.CompleteAsOf != nil || o.ReadStale {
			t.Fatalf("a stale sync: %+v", o)
		}
	})
	if store.QueueCompleteAsOf(nil, time.Now()) != nil || store.QueueCompleteAsOf(&api.QueueRead{}, time.Now()) != nil {
		t.Error("complete without a read")
	}
}

// How much of a cycle the field is there, with reads that take no time: 90 of
// 120 s on a user's login, and always at 60 s.
func TestQueueCompleteShareOfACycle(t *testing.T) {
	for interval, want := range map[int]int{120: 91, 60: 60} { // 0 to 90 s, both included
		t.Run(strconv.Itoa(interval)+" s", func(t *testing.T) {
			e := queueTest(t, "acme/web")
			e.hub.add("acme/web", 1, e.t0, "queued", selfHosted, "queued")
			there := 0
			for s := interval; s < 3*interval; s++ {
				if e.now = e.t0.Add(time.Duration(s) * time.Second); s%interval == 0 {
					e.read(time.Duration(s) * time.Second)
				}
				if e.complete() >= 0 {
					there++
				}
			}
			if there != 2*want {
				t.Fatalf("there for %d of %d s, want %d", there, 2*interval, 2*want)
			}
		})
	}
}

// Every reply with open_jobs has the field.
func TestQueueCompleteInReplies(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.hub.add("acme/web", 1, e.t0, "queued", selfHosted, "queued")
	e.read(time.Minute)
	for name, call := range map[string]func() (any, int, error){
		"list_jobs":     func() (any, int, error) { return e.s.toolListJobs(t.Context(), json.RawMessage(`{"status":"queued"}`)) },
		"queue_times":   func() (any, int, error) { return e.s.toolQueueTimes(t.Context(), json.RawMessage(`{}`)) },
		"fleet_summary": func() (any, int, error) { return e.s.toolFleetSummary(t.Context(), json.RawMessage(`{}`)) },
		"attention":     func() (any, int, error) { out, err := e.s.attention(t.Context()); return out, 0, err },
	} {
		out, _, err := call()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		raw, _ := json.Marshal(out)
		var got struct {
			OpenJobs struct {
				CompleteAsOf string `json:"complete_as_of"`
			} `json:"open_jobs"`
		}
		if err := json.Unmarshal(raw, &got); err != nil || got.OpenJobs.CompleteAsOf != "2026-01-02T16:01:00Z" {
			t.Errorf("%s: complete_as_of %q (%v)", name, got.OpenJobs.CompleteAsOf, err)
		}
	}
}

// A read that ends while list_jobs answers: complete_as_of may not be newer than
// the rows, so the sync's state is read before the jobs. The read is put at each
// point where the reply asks for the time.
func TestListJobsIsNotOlderThanItsCompleteAsOf(t *testing.T) {
	withField := 0
	for point := 1; ; point++ {
		e := queueTest(t, "acme/web")
		e.read(time.Minute)
		e.hub.add("acme/web", 1, e.t0.Add(time.Minute), "queued", selfHosted, "queued")
		asked := 0
		e.s.Now = func() time.Time {
			if asked++; asked == point {
				e.read(2 * time.Minute) // asks too: asked is past point by then
			}
			return e.now
		}
		out, _, err := e.s.toolListJobs(t.Context(), json.RawMessage(`{"status":"queued"}`))
		if err != nil {
			t.Fatal(err)
		}
		if asked < point { // the reply was done before
			break
		}
		list := out.(*mcp.JobList)
		if at := list.OpenJobs.CompleteAsOf; at != nil && time.Time(*at).Equal(e.t0.Add(2*time.Minute)) {
			if withField++; len(list.Items) != 1 {
				t.Errorf("read at point %d: complete as of the read that saw the job, and %d jobs listed", point, len(list.Items))
			}
		}
	}
	if withField == 0 {
		t.Fatal("no reply had the time of the read in between")
	}
}
