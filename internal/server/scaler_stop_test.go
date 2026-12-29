//go:build !windows

package server

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func restrictedStop(t *testing.T) *liveFixture {
	l := idling(t)
	l.set(func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
	})
	return l
}

// Report one active run only. It can have work the queue sync has never seen.
func (l *liveFixture) stopJobs(job map[string]any) {
	l.hub(func() {
		l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/jobs"):
				testJSON(l.t, w, map[string]any{"total_count": 1, "jobs": []any{job}})
			case r.URL.Query().Get("status") == "queued":
				testJSON(l.t, w, map[string]any{"total_count": 0, "workflow_runs": []any{}})
			default:
				testJSON(l.t, w, map[string]any{"total_count": 1, "workflow_runs": []any{map[string]any{"id": 1}}})
			}
		}
	})
}

func TestLinuxStopFinalCheck(t *testing.T) {
	for name, job := range map[string]map[string]any{
		"assigned ID only":      {"id": 1, "status": "in_progress", "runner_id": 101},
		"assigned while queued": {"id": 1, "status": "queued", "runner_id": 101, "labels": []string{"other"}},
		"new request":           {"id": 1, "status": "queued", "labels": []string{"LiNuX"}},
		"missing identity":      {"id": 1, "status": "in_progress"},
	} {
		t.Run(name, func(t *testing.T) {
			l := restrictedStop(t)
			l.stopJobs(job)
			l.minute()
			l.wantSent()
			if got := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why.Reason; got != "work_waits" && got != "busy_unknown" {
				t.Fatalf("refusal %q, rows %v", got, l.rows())
			}
		})
	}
	t.Run("other job", func(t *testing.T) {
		l := restrictedStop(t)
		l.stopJobs(map[string]any{"id": 1, "status": "in_progress", "runner_id": 102})
		l.minute()
		l.wantSent("deallocate 1")
	})
	t.Run("unreadable", func(t *testing.T) {
		l := restrictedStop(t)
		l.hub(func() { l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) } })
		l.minute()
		l.wantSent()
		if got := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why.Reason; got != "github_unreadable" {
			t.Fatal(got)
		}
	})
}

// A run in progress while the queued runs are listed, and queued again before
// those in progress are, is in neither list (#895).
func TestLinuxStopSeesARunQueuedAgain(t *testing.T) {
	l := restrictedStop(t)
	l.stopJobs(map[string]any{"id": 1, "status": "queued", "labels": []string{"linux"}})
	var lists []string
	l.hub(func() {
		jobs := l.gh.stopRead
		l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/jobs") {
				jobs(w, r)
				return
			}
			runs := []any{}
			if slices.Contains(lists, "in_progress") {
				runs = append(runs, map[string]any{"id": 1})
			}
			lists = append(lists, r.URL.Query().Get("status"))
			testJSON(t, w, map[string]any{"total_count": len(runs), "workflow_runs": runs})
		}
	})
	l.minute()
	l.wantSent()
	if got := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why.Reason; got != scaler.WorkWaits || !slices.Equal(lists, github.ListsBeforeStop) {
		t.Fatalf("refusal %q after the lists %q", got, lists)
	}
}

func TestLinuxStopNewWorkInTransaction(t *testing.T) {
	l := restrictedStop(t)
	l.stopJobs(map[string]any{"id": 1, "status": "queued", "labels": []string{"other"}})
	inserted := false
	l.e.srv.scaler.checking = func(inside bool) {
		if inside && !inserted {
			inserted = true
			id := l.job("in_progress", "", time.Second)
			l.exec("UPDATE jobs SET runner_id=101 WHERE id=?", id)
		}
	}
	l.minute()
	if !inserted {
		t.Fatal("never reached the transaction")
	}
	l.wantSent()
	if state, reason := l.request(); state != store.StopNeverSent || reason != scaler.WorkWaits {
		t.Fatalf("request %s, %s", state, reason)
	}
}

func TestLinuxStopLastReads(t *testing.T) {
	// Status publishes this refusal on the next decision. Check the send
	// result now, before the next tick has a chance to change it.
	refusal := func(l *liveFixture) string {
		why := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why
		return strings.TrimSpace(why.Reason + " " + why.Detail)
	}
	t.Run("ordinary stop makes no job requests", func(t *testing.T) {
		l := idling(t)
		calls := 0
		l.hub(func() { l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(403) } })
		l.minute()
		l.wantSent("deallocate 1")
		if calls != 0 {
			t.Fatalf("extra requests: %d", calls)
		}
	})
	t.Run("runner busy after last job read", func(t *testing.T) {
		l := restrictedStop(t)
		l.stopJobs(map[string]any{"id": 1, "status": "completed"})
		l.hub(func() {
			read := l.gh.stopRead
			l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) {
				read(w, r)
				if strings.HasSuffix(r.URL.Path, "/jobs") {
					l.gh.busy[101] = true
				}
			}
		})
		l.minute()
		l.wantSent()
		if got := refusal(l); got != "not_idle" {
			t.Fatal(got)
		}
	})
	t.Run("job read counts against five seconds", func(t *testing.T) {
		l := restrictedStop(t)
		calls := 0
		l.hub(func() {
			l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("status") == "in_progress" { // once in each check
					calls++
					l.e.advance(6 * time.Second)
				}
				testJSON(t, w, map[string]any{"total_count": 0, "workflow_runs": []any{}})
			}
		})
		l.minute()
		l.wantSent()
		if got := refusal(l); got != "github_unreadable slow" || calls != 1 {
			t.Fatalf("got %q after %d tries", got, calls)
		}
	})
	t.Run("partial listing", func(t *testing.T) {
		l := restrictedStop(t)
		l.hub(func() {
			l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) {
				testJSON(t, w, map[string]any{"total_count": 1, "workflow_runs": []any{}})
			}
		})
		l.minute()
		l.wantSent()
		if got := refusal(l); got != "github_unreadable" {
			t.Fatal(got)
		}
	})
	t.Run("new unassigned work before commit", func(t *testing.T) {
		l := restrictedStop(t)
		l.stopJobs(map[string]any{"id": 1, "status": "completed"})
		l.e.srv.scaler.checking = func(inside bool) {
			if inside {
				l.job("queued", "", 0)
			}
		}
		l.minute()
		l.wantSent()
		if got := refusal(l); got != "work_waits" {
			t.Fatal(got)
		}
	})
}

func TestLinuxStopEmptyJobs(t *testing.T) {
	const copied = `{"total_count":1,"jobs":[{"id":5,"run_attempt":2,"status":"completed","created_at":"2026-01-02T10:00:00Z","started_at":"2026-01-02T09:00:05Z"}]}`
	for _, tc := range []struct {
		name string
		age  time.Duration
		body string
		want string
		run  map[string]any // more of the run
	}{
		{"complete", 10 * time.Minute, `{"total_count":0,"jobs":[]}`, "", nil},
		{"new run", 10*time.Minute - time.Second, `{"total_count":0,"jobs":[]}`, "work_waits", nil},
		{"missing", time.Hour, `{"total_count":0}`, "github_unreadable", nil},
		{"null", time.Hour, `{"total_count":0,"jobs":null}`, "github_unreadable", nil},
		{"no count", time.Hour, `{"jobs":[]}`, "github_unreadable", nil},
		{"re-run with a copy only", 10*time.Minute - time.Second, copied, "work_waits", map[string]any{"run_attempt": 2, "created_at": "2026-01-02T09:00:00Z"}},
		{"re-run with a copy only, for 10 minutes", 10 * time.Minute, copied, "", map[string]any{"run_attempt": 2, "created_at": "2026-01-02T09:00:00Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := restrictedStop(t)
			l.hub(func() {
				l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/jobs") {
						_, _ = w.Write([]byte(tc.body))
						return
					}
					began := l.e.now().Add(-tc.age)
					run := map[string]any{"id": 1, "created_at": began, "run_started_at": began}
					maps.Copy(run, tc.run)
					testJSON(t, w, map[string]any{"total_count": 1, "workflow_runs": []any{run}})
				}
			})
			l.minute()
			if tc.want == "" {
				l.wantSent("deallocate 1")
			} else {
				l.wantSent()
				if got := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why.Reason; got != tc.want {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestLinuxStopRequestLimits(t *testing.T) {
	for _, status := range []int{403, 429} {
		l := restrictedStop(t)
		calls := 0
		l.hub(func() {
			l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
			}
		})
		l.minute()
		l.wantSent()
		if calls != 1 {
			t.Fatalf("%d calls after HTTP %d", calls, status)
		}
	}
	// The fast queue budget runs before each request, including jobs.
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/jobs") {
			t.Error("budget bypassed")
		}
		_, _ = w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1}]}`))
	}))
	defer fake.Close()
	client, err := github.New(fake.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	floor := errors.New("allowance floor")
	client.BeforeRequest = func(_ context.Context, path string) error {
		if strings.HasSuffix(path, "/jobs") {
			return floor
		}
		return nil
	}
	s := &Server{Now: time.Now}
	s.scaler.jobReads = make(chan struct{}, 4)
	if _, err := s.readStopJobs(t.Context(), client, []string{"acme/web"}, 0); !errors.Is(err, floor) {
		t.Fatalf("stop allowed with no budget: %v", err)
	}
}

func TestLinuxStopBackoff(t *testing.T) {
	l := restrictedStop(t)
	s := l.e.srv
	calls := 0
	l.hub(func() {
		l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("status") == "in_progress" { // once in each check
				calls++
				l.e.advance(4 * time.Second)
			}
			testJSON(t, w, map[string]any{"total_count": 0, "workflow_runs": []any{}})
		}
	})
	for i := 0; i < 15; i++ {
		l.minute()
		want := 1
		if i >= 5 {
			want++
		}
		if calls != want {
			t.Fatalf("minute %d: %d job batches, want %d", i, calls, want)
		}
	}
	l.wantSent()
	l.wantAlerts("stop_check_slow 1")
	if all := l.read().Alerts; all[len(all)-1].Code != "guard_watch" {
		t.Errorf("the note comes before a warning: %+v", all)
	}
	a := l.warnings()[0]
	if a.Since == nil || l.e.now().Sub(*a.Since) < 12*time.Minute || !strings.Contains(a.Text, "checked in time") {
		t.Error(a)
	}
	l.stopJobs(map[string]any{"id": 1, "status": "completed"})
	l.minute()
	l.wantSent("deallocate 1")
	if !s.scaler.stopPause.until.IsZero() {
		t.Fatal("successful probe did not clear pause")
	}
}

func TestLinuxStopSharedProbe(t *testing.T) {
	l := idling(t)
	s := l.e.srv
	s.finishStopCheck(true)
	if s.beginStopCheck() {
		t.Fatal("shared pause bypassed")
	}
	// No opt-in field on this machine. It still follows its original path.
	l.minute()
	l.wantSent("deallocate 1")
	l.e.advance(5 * time.Minute)
	if !s.beginStopCheck() || s.beginStopCheck() {
		t.Fatal("only one probe allowed")
	}
	s.finishStopCheck(true)
	l.e.advance(9 * time.Minute)
	if s.beginStopCheck() {
		t.Fatal("second pause ended early")
	}
	l.e.advance(time.Minute)
	if !s.beginStopCheck() {
		t.Fatal("second pause never ended")
	}
	s.finishStopCheck(false)
}

func TestLinuxStopLeavesQueueBudget(t *testing.T) {
	l := restrictedStop(t)
	hub, fast, full := queueFixture(t, l)
	full()
	hub.edit(func() { hub.remaining = syncNowFloor + 100 })
	fast(false)
	s := l.e.srv
	cred, ok, err := s.scalerCredential(t.Context())
	if err != nil || !ok {
		t.Fatal("credential unavailable", err)
	}
	client, err := s.fastClientKeeping(cred, func(int) { t.Error("shared check used queue reserve") }, queueRequestsOwn/10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.RunsBeforeStop(t.Context(), "acme/web"); err == nil {
		t.Fatal("no room for the queue reader")
	}
	for range 5 {
		l.e.advance(time.Minute)
		fast(false)
		if q, err := l.e.st.QueueRead(t.Context()); err != nil || q.Stale || q.Failed || q.PauseReason != "" {
			t.Fatalf("queue read stopped: %+v, %v", q, err)
		}
	}
}
