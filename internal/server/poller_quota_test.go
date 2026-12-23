package server

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// quotaGitHub is GitHub with an ETag on every answer, a remaining count the
// test sets, and a busy repository: 50 listed open runs of three jobs each,
// and 50 older open runs that changed since the last read.
type quotaGitHub struct {
	now       *time.Time
	remaining int
	changed   int            // listed runs whose updated_at is now
	sent      map[string]int // by kind, 304s included
	counted   int            // answers other than 304
	fail      func(http.ResponseWriter) bool
}

const quotaRuns, quotaJobsPerRun = 50, 3

func (q *quotaGitHub) run(id int64) github.Run {
	run := github.Run{ID: id, Attempt: 1, Status: "in_progress", Created: jobTestNow.Add(-time.Hour), Updated: jobTestNow.Add(-time.Hour)}
	if id >= 1000 {
		run.Created, run.Updated = jobTestNow.Add(-48*time.Hour), *q.now
	} else if id <= int64(q.changed) {
		run.Updated = *q.now
	}
	return run
}

func (q *quotaGitHub) reset() { q.sent, q.counted = map[string]int{}, 0 }

func (q *quotaGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const runs = "/repos/acme/web/actions/runs"
	kind, body := "", any(nil)
	id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, runs+"/"), "/jobs"), 10, 64)
	switch {
	case r.URL.Path == runs:
		var list []github.Run
		// The live window ends in the future; history has nothing.
		_, until, _ := strings.Cut(r.URL.Query().Get("created"), "..")
		if end, err := time.Parse(time.RFC3339, until); err != nil || end.After(jobTestNow) {
			for i := range quotaRuns {
				list = append(list, q.run(int64(i+1)))
			}
		}
		kind, body = "listing", map[string]any{"workflow_runs": list}
	case strings.HasSuffix(r.URL.Path, "/jobs"):
		// The list differs whenever the run does.
		run := q.run(id)
		var jobs []github.Job
		for i := range quotaJobsPerRun {
			jobs = append(jobs, github.Job{ID: id*10 + int64(i), Attempt: 1, Status: "queued", Name: fmt.Sprintf("test (%d)", i), Branch: run.Updated.Format("150405"), Created: run.Created, Labels: []string{"self-hosted"}})
		}
		kind, body = "jobs", map[string]any{"jobs": jobs}
	case strings.HasPrefix(r.URL.Path, runs+"/"):
		kind, body = "run", q.run(id)
	case r.URL.Path == "/repos/acme/web/actions/runners":
		kind, body = "runners", map[string]any{"runners": []github.Runner{}}
	default:
		kind, body = "repo", json.RawMessage(`{"id":1,"full_name":"acme/web","default_branch":"main","owner":{"type":"User"}}`)
	}
	q.sent[kind]++
	if q.fail != nil && q.fail(w) {
		return
	}
	raw, _ := json.Marshal(body)
	sum := fnv.New64a()
	_, _ = sum.Write(raw)
	etag := fmt.Sprintf(`W/"%x"`, sum.Sum64())
	w.Header().Set("ETag", etag)
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(q.remaining))
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(jobTestNow.Add(50*time.Minute).Unix(), 10))
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	q.counted++
	_, _ = w.Write(raw)
}

// quotaServer is a server that has synced quotaGitHub's repository once.
func quotaServer(t *testing.T) (*Server, *quotaGitHub, *time.Time) {
	t.Helper()
	s := jobTestServer(t, false)
	now := jobTestNow
	s.Now = func() time.Time { return now }
	q := &quotaGitHub{now: &now, remaining: 4800, sent: map[string]int{}}
	fake := httptest.NewServer(q)
	t.Cleanup(fake.Close)
	configurePollTest(t, s, fake.URL, "asa_TESTQUOTA", []string{"acme/web"})
	quotaCycle(t, s)
	for i := range quotaRuns {
		run := q.run(int64(1000 + i))
		run.Updated = run.Created
		if err := s.Store.UpsertPollRun(t.Context(), "acme/web", run); err != nil {
			t.Fatal(err)
		}
	}
	q.reset()
	return s, q, &now
}

func quotaCycle(t *testing.T, s *Server) (time.Duration, api.GitHubStatus) {
	t.Helper()
	delay, err := s.pollCycle(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	status, err := s.Store.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return delay, status
}

// #507: with 150 open jobs in 50 listed runs, one cycle costs less the less
// GitHub has left, down to the listing and the changed runs alone; the sync
// stays current until the floor.
func TestCycleRequestsShrinkAsQuotaFalls(t *testing.T) {
	last := 1 << 30
	for _, c := range []struct {
		remaining, runs, jobs int // requests sent: old open runs by id, job lists
		counted               int // of all requests, those GitHub counts
	}{
		// 5 changed runs; re-reads of the 45 unchanged ones are answered 304.
		{4800, 16, 50 + 16, 1 + 5 + 16 + 16},
		{1750, 8, 5 + 8, 1 + 5 + 8 + 8},
		{900, 0, 5, 1 + 5},
	} {
		s, q, now := quotaServer(t)
		*now = now.Add(6 * time.Minute)
		q.changed, q.remaining = 5, c.remaining
		s.jobs.cycles = 1 // not a runner-list cycle
		if c.remaining < 4800 {
			// The count of another tool's use reached us before this cycle.
			if err := s.editGitHubBudget(t.Context(), budgetKey("asa_TESTQUOTA"), func(b *githubBudget) error { b.Remaining = &c.remaining; return nil }); err != nil {
				t.Fatal(err)
			}
		}
		delay, status := quotaCycle(t, s)
		if q.sent["listing"] < 1 || q.sent["run"] != c.runs || q.sent["jobs"] != c.jobs {
			t.Errorf("%d left: sent %v, want %d runs and %d job lists", c.remaining, q.sent, c.runs, c.jobs)
		}
		if q.counted != c.counted || q.counted >= last {
			t.Errorf("%d left: %d counted requests, want %d", c.remaining, q.counted, c.counted)
		}
		last = q.counted
		if delay > store.UnconfirmedAfter(status.PollIntervalS) {
			t.Errorf("%d left: next cycle in %s, too late to stay current", c.remaining, delay)
		}
		if status.Stale || status.LastSuccessAt == nil || !status.LastSuccessAt.Equal(*now) || status.PauseReason != "" {
			t.Errorf("%d left: not a current sync: %+v", c.remaining, status)
		}
		queued, _, _, err := s.Store.QueuedSummary(t.Context(), jobTestNow.Add(-24*time.Hour), "", "")
		if err != nil || queued != quotaRuns*quotaJobsPerRun {
			t.Errorf("%d left: %d queued jobs, want 150 (%v)", c.remaining, queued, err)
		}
		t.Logf("%d left: sent %v, counted %d, next in %s", c.remaining, q.sent, q.counted, delay)
	}
	// At the floor nothing is sent and the pause says whose limit it is.
	s, q, now := quotaServer(t)
	*now = now.Add(6 * time.Minute)
	floor := githubRateFloor
	if err := s.editGitHubBudget(t.Context(), budgetKey("asa_TESTQUOTA"), func(b *githubBudget) error {
		b.Remaining, b.RateProbedAt = &floor, *now
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, status := quotaCycle(t, s); len(q.sent) != 0 || status.PauseReason != api.GitHubPauseReserve || !status.Stale {
		t.Errorf("at the floor: sent %v, status %+v", q.sent, status)
	}
}

// Cycles move apart as the shared quota falls, so the poller takes at most a
// quarter of what is left above the floor.
func TestQuotaDelay(t *testing.T) {
	now := jobTestNow
	b := func(remaining int) githubBudget {
		return githubBudget{Remaining: &remaining, Reset: now.Add(time.Hour)}
	}
	for _, c := range []struct {
		remaining int
		want      time.Duration
	}{{4000, 0}, {2500, 0}, {1000, 3 * time.Minute}, {600, 6 * time.Minute}, {210, time.Hour}} {
		if got := quotaDelay(10, b(c.remaining), now); got != c.want {
			t.Errorf("%d left: %s, want %s", c.remaining, got, c.want)
		}
	}
	if got := quotaDelay(10, githubBudget{}, now); got != 0 {
		t.Errorf("unknown count: %s", got)
	}
}

// A restart loses the ETag cache only: the listing is read again, stored jobs
// and history are not.
func TestRestartReadsNoStoredRunsAgain(t *testing.T) {
	s, q, now := quotaServer(t)
	*now = now.Add(time.Minute)
	s.jobs.etags.Clear()
	s.jobs.cycles = 0
	if _, err := s.Store.DB.Exec(`DELETE FROM runs WHERE id >= 1000`); err != nil {
		t.Fatal(err)
	}
	if _, status := quotaCycle(t, s); q.sent["jobs"] != 0 || q.sent["run"] != 0 || q.sent["listing"] != 1 || status.Stale {
		t.Fatalf("after a restart: sent %v, status %+v", q.sent, status)
	}
}

// A pause ends with one cycle, and the next waits by pacedDelay with the cap
// from Settings: missed cycles are not caught up.
func TestPauseEndsWithOnePacedCycle(t *testing.T) {
	s, q, now := quotaServer(t)
	if err := s.Store.PutSetting(t.Context(), store.SettingGitHubRequestsPerHour, 300); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * time.Minute)
	q.fail = func(w http.ResponseWriter) bool {
		w.Header().Set("Retry-After", "1200")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	delay, status := quotaCycle(t, s)
	if delay != 20*time.Minute || status.PauseReason != api.GitHubPauseRetry || !status.Stale {
		t.Fatalf("throttled: next in %s, status %+v", delay, status)
	}
	q.fail = nil
	q.reset()
	*now = now.Add(10 * time.Minute)
	if delay, _ = quotaCycle(t, s); len(q.sent) != 0 || delay != 10*time.Minute {
		t.Fatalf("mid pause: sent %v, next in %s", q.sent, delay)
	}
	*now = now.Add(delay)
	q.changed = 20
	delay, status = quotaCycle(t, s)
	if q.sent["listing"] != 1 || status.PauseReason != "" || status.Stale {
		t.Fatalf("after the pause: sent %v, status %+v", q.sent, status)
	}
	if want := time.Duration(q.counted) * time.Hour / 300; q.counted < 20 || delay != want {
		t.Fatalf("after the pause: next in %s for %d requests, want %s", delay, q.counted, want)
	}
}

// The cap is read from Settings each cycle, and on a user login the sync
// interval is at least two minutes.
func TestRequestCapAndIntervalPerCredential(t *testing.T) {
	s, q, now := quotaServer(t)
	cycle := func(want time.Duration, interval, limit int) {
		t.Helper()
		*now = now.Add(time.Minute)
		q.reset()
		delay, status := quotaCycle(t, s)
		if want == 0 {
			want = max(time.Duration(interval)*time.Second, time.Duration(q.counted)*time.Hour/time.Duration(limit))
		}
		if delay != want || status.PollIntervalS != interval || status.RequestsPerHour != limit {
			t.Fatalf("next in %s, want %s; status %+v, want %d s and %d/h", delay, want, status, interval, limit)
		}
	}
	if _, err := s.Store.DB.Exec(`DELETE FROM runs WHERE id >= 1000`); err != nil {
		t.Fatal(err)
	}
	set := func(key string, v int) {
		t.Helper()
		if err := s.Store.PutSetting(t.Context(), key, v); err != nil {
			t.Fatal(err)
		}
	}
	cycle(2*time.Minute, 120, hourlyGitHubRequestsUser) // Settings says 60
	set(store.SettingPollIntervalS, 180)
	cycle(3*time.Minute, 180, hourlyGitHubRequestsUser)
	set(store.SettingPollIntervalS, 60)
	set(store.SettingGitHubRequestsPerHour, 1000)
	q.changed = 45
	cycle(0, 120, 1000)
	set(store.SettingGitHubRequestsPerHour, 500)
	cycle(0, 120, 500)
	set(store.SettingGitHubRequestsPerHour, 0)

	// An installation token has its own quota: no floor, the higher default.
	own := pollCredential{Source: api.SourcePollToken, Token: "ghs_TESTTOKEN"}
	if own.userLogin() || own.pollIntervalS(60) != 60 || own.defaultHourlyLimit() != hourlyGitHubRequests {
		t.Fatal("an installation token is treated as a user login")
	}
	if app := (pollCredential{Source: api.SourceApp}); !app.userLogin() || app.pollIntervalS(60) != 120 {
		t.Fatal("an app connection acts as a GitHub user")
	}
}
