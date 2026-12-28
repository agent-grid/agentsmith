package server

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	o := mcpOpenJobs(e.status(), e.now, e.now)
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
	t.Run("a list read by the read before", func(t *testing.T) {
		e := newQueueEnv(t, "acme/web", "acme/zoo")
		e.appPace()
		e.hub.add("acme/web", 1, e.t0, "queued", selfHosted, "queued") // read by both
		e.full()
		e.read(time.Minute)
		at(e, time.Minute, time.Minute, "after a read")
		// The lists of the first repository take over half of the read's time.
		e.hub.edit(func() {
			e.hub.gate = func(p string) {
				if p == "/repos/acme/web/actions/runs" {
					e.pass(7 * time.Second)
				}
			}
		})
		e.read(2 * time.Minute)
		if q := e.status().Queue; !q.ReadAt.Equal(e.t0.Add(2 * time.Minute)) {
			t.Fatalf("no second read: %+v", q)
		}
		at(e, 150*time.Second, time.Minute, "one list is older than read_at")
		at(e, 151*time.Second, absent, "that list is over 90 s old, read_at is not")
	})
	t.Run("a reply with jobs up to a time", func(t *testing.T) {
		e := start(t)
		e.full()
		e.read(time.Minute)
		e.read(2 * time.Minute)
		e.now = e.t0.Add(130 * time.Second)
		for until, want := range map[time.Duration]time.Duration{130 * time.Second: 2 * time.Minute, 100 * time.Second: 100 * time.Second, 40 * time.Second: 40 * time.Second, 39 * time.Second: absent} {
			got := absent
			if o := mcpOpenJobs(e.status(), e.now, e.t0.Add(until)); o.CompleteAsOf != nil {
				got = time.Time(*o.CompleteAsOf).Sub(e.t0)
			}
			if got != want {
				t.Errorf("jobs up to %s: %s, want %s", until, got, want)
			}
		}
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
		if o := mcpOpenJobs(gh, e.now, e.now); o.CompleteAsOf != nil || o.ReadStale {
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

// replyQueueFixture prepares the first sync and read once. Each probe gets a
// writable database copy and a new server, with the same poller and hub state.
func replyQueueFixture(t *testing.T, created, began time.Duration) func() *queueEnv {
	t.Helper()
	seed := queueTest(t, "acme/web")
	seed.read(time.Minute)
	path := filepath.Join(t.TempDir(), "queue.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.s.Store.DB.ExecContext(t.Context(), `VACUUM INTO ?`, path); err != nil {
		t.Fatal(err)
	}
	hub := seed.hub
	var ok, same int
	var paths []string
	hub.edit(func() { ok, same, paths = hub.ok, hub.same, slices.Clone(hub.paths) })
	return func() *queueEnv {
		s := jobTestServerOn(t, false, func(dst string) (*store.Store, error) { return openTemplateStore(path, dst) })
		// Cache keys include the URL, so keep the fixture's listener. Only
		// one probe uses it at a time; give it fresh runs and counters.
		s.jobs.githubBase = seed.s.jobs.githubBase
		s.jobs.cycles = seed.s.jobs.cycles
		s.jobs.queueStart = seed.s.jobs.queueStart
		s.jobs.queueNext = seed.s.jobs.queueNext
		s.jobs.queueFailed = maps.Clone(seed.s.jobs.queueFailed)
		s.jobs.groupsTried = maps.Clone(seed.s.jobs.groupsTried)
		s.jobs.etags = seed.s.jobs.etags.Clone()
		hub.edit(func() {
			hub.runs = make(map[string][]*hubRun)
			hub.ok, hub.same, hub.paths = ok, same, slices.Clone(paths)
		})
		hub.add("acme/web", 1, seed.t0.Add(created), "queued", selfHosted, "queued")
		return &queueEnv{T: t, s: s, hub: hub, t0: seed.t0, now: seed.t0.Add(began)}
	}
}

// A read that begins and ends while a reply is built: complete_as_of may not be
// newer than the jobs of the reply. The read is put at each point where the
// reply asks for the time, and sees a job created just before the reply began
// (the state must be read before the jobs) or since (the reply leaves it out).
func TestRepliesAreNotOlderThanTheirCompleteAsOf(t *testing.T) {
	for name, call := range map[string]func(*queueEnv) (mcp.OpenJobs, int, error){
		"list_jobs": func(e *queueEnv) (mcp.OpenJobs, int, error) {
			out, _, err := e.s.toolListJobs(e.Context(), json.RawMessage(`{"status":"queued"}`))
			if err != nil {
				return mcp.OpenJobs{}, 0, err
			}
			return out.(*mcp.JobList).OpenJobs, len(out.(*mcp.JobList).Items), nil
		},
		"queue_times": func(e *queueEnv) (mcp.OpenJobs, int, error) {
			out, _, err := e.s.toolQueueTimes(e.Context(), json.RawMessage(`{}`))
			if err != nil {
				return mcp.OpenJobs{}, 0, err
			}
			return out.(*mcp.QueueTimes).OpenJobs, out.(*mcp.QueueTimes).QueuedNow, nil
		},
		"fleet_summary": func(e *queueEnv) (mcp.OpenJobs, int, error) {
			out, _, err := e.s.toolFleetSummary(e.Context(), json.RawMessage(`{}`))
			if err != nil {
				return mcp.OpenJobs{}, 0, err
			}
			return out.(*mcp.FleetSummary).OpenJobs, out.(*mcp.FleetSummary).Live.Waiting, nil
		},
	} {
		for _, tc := range []struct {
			when           string
			created, began time.Duration
		}{{"before", 70 * time.Second, 80 * time.Second}, {"since", 90 * time.Second, time.Minute}} {
			t.Run(name+", a job created "+tc.when, func(t *testing.T) {
				t.Parallel()
				fixtureStart := time.Now()
				newProbe := replyQueueFixture(t, tc.created, tc.began)
				created, seen, missed := tc.created, 0, 0
				setup := time.Since(fixtureStart)
				var calls time.Duration
				var points, unknown int
				for point := 1; ; point++ {
					start := time.Now()
					e := newProbe()
					asked := 0
					e.s.Now = func() time.Time {
						if asked++; asked == point {
							e.read(2 * time.Minute) // asks too: asked is past point by then
						}
						return e.now
					}
					setup += time.Since(start)
					start = time.Now()
					open, jobs, err := call(e)
					calls += time.Since(start)
					if err != nil {
						t.Fatal(err)
					}
					if asked < point { // the reply was done before
						break
					}
					points++
					if open.CompleteAsOf == nil {
						unknown++
						continue // a read while the state itself is read: not known
					}
					switch at := time.Time(*open.CompleteAsOf).Sub(e.t0); {
					case jobs == 1:
						seen++
					case at >= created:
						t.Errorf("read at point %d: complete as of %s without the job created at %s", point, at, created)
					default:
						missed++
					}
				}
				t.Logf("counts: points=%d seen=%d missed=%d unknown=%d setup=%s calls=%s", points, seen, missed, unknown, setup, calls)
				if seen == 0 || missed == 0 && tc.when == "since" && name != "queue_times" { // which counts up to the end of the reply
					t.Fatalf("the job was in %d replies and too new for %d: one case is not tested", seen, missed)
				}
			})
		}
	}
}
