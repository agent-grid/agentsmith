package server

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// quotaGitHub is GitHub with an ETag on every answer, a remaining count the
// test sets, and a busy repository: 50 listed open runs of three jobs each,
// and 50 older open runs that changed since the last read.
type quotaGitHub struct {
	now       *time.Time
	remaining int
	listed    int            // open runs in the listing
	changed   int            // of them, those whose updated_at is now
	sent      map[string]int // by kind, 304s included
	counted   int            // answers other than 304
	fail      func(http.ResponseWriter) bool
}

const quotaRuns, quotaJobsPerRun = 50, 3

// A personal token, whose quota the person's other tools share, and an
// installation token, which has its own.
const quotaUser, quotaOwn = "asa_TESTQUOTA", "ghs_TESTQUOTA"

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
			for i := range q.listed {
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
func quotaServer(t *testing.T, token string) (*Server, *quotaGitHub, *time.Time) {
	t.Helper()
	s := jobTestServer(t, false)
	now := jobTestNow
	s.Now = func() time.Time { return now }
	q := &quotaGitHub{now: &now, remaining: 4800, listed: quotaRuns, sent: map[string]int{}}
	fake := testutil.NewServer(t, q)
	t.Cleanup(fake.Close)
	configurePollTest(t, s, fake.URL, token, []string{"acme/web"})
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
// GitHub has left. On a user login all polling stops at the reserve, which is
// for that person's other tools; with a quota of its own, the listing and the
// changed runs go on down to the floor.
func TestCycleRequestsShrinkAsQuotaFalls(t *testing.T) {
	for _, c := range []struct {
		token      string
		remaining  int
		runs, jobs int // requests sent: old open runs by id, job lists
		counted    int // of all requests, those GitHub counts; 0 = paused
	}{
		// 5 changed runs; re-reads of the 45 unchanged ones are answered 304.
		{quotaUser, 4800, 16, 50 + 16, 1 + 5 + 16 + 16},
		{quotaUser, 1750, 8, 5 + 8, 1 + 5 + 8 + 8},
		{quotaUser, 1000, 0, 0, 0},
		{quotaUser, 900, 0, 0, 0},
		{quotaOwn, 4800, 50, 50 + 50, 1 + 5 + 50 + 50},
		{quotaOwn, 1750, 25, 5 + 25, 1 + 5 + 25 + 25},
		{quotaOwn, 900, 0, 5, 1 + 5},
		{quotaOwn, 200, 0, 0, 0},
	} {
		t.Run(fmt.Sprintf("%s %d", c.token[:3], c.remaining), func(t *testing.T) {
			t.Parallel()
			s, q, now := quotaServer(t, c.token)
			*now = now.Add(6 * time.Minute)
			q.changed, q.remaining = 5, c.remaining
			s.jobs.cycles = 1 // not a runner-list cycle
			// Another tool's use reached us before this cycle.
			if err := s.editGitHubBudget(t.Context(), budgetKey(c.token), func(b *githubBudget) error {
				b.Remaining = &c.remaining
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			delay, status := quotaCycle(t, s)
			t.Logf("sent %v, counted %d, next in %s", q.sent, q.counted, delay)
			if q.sent["run"] != c.runs || q.sent["jobs"] != c.jobs || q.counted != c.counted {
				t.Errorf("sent %v, counted %d; want %d runs, %d job lists, %d counted", q.sent, q.counted, c.runs, c.jobs, c.counted)
			}
			queued, err := s.Store.QueuedSummary(t.Context(), jobTestNow.Add(-24*time.Hour), "", "")
			if err != nil || queued.Jobs != quotaRuns*quotaJobsPerRun {
				t.Errorf("%+v queued jobs, want 150 (%v)", queued, err)
			}
			if c.counted == 0 {
				if len(q.sent) != 0 || status.PauseReason != api.GitHubPauseReserve || !status.Stale || status.SlowedBy != "" {
					t.Errorf("not paused: sent %v, status %+v", q.sent, status)
				}
				return
			}
			if status.Stale || status.LastSuccessAt == nil || !status.LastSuccessAt.Equal(*now) || status.PauseReason != "" {
				t.Errorf("not a current sync: %+v", status)
			}
		})
	}
}

// A cycle later than the interval in effect says so, and by what; the next
// one on time clears it.
func TestSlowedSyncIsSaid(t *testing.T) {
	s, q, now := quotaServer(t, quotaUser)
	if _, err := s.Store.DB.Exec(`DELETE FROM runs WHERE id >= 1000`); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSetting(t.Context(), store.SettingGitHubRequestsPerHour, 300); err != nil {
		t.Fatal(err)
	}
	cycle := func(changed, remaining int) (time.Duration, api.GitHubStatus) {
		t.Helper()
		*now = now.Add(6 * time.Minute)
		q.changed, q.remaining = changed, remaining
		s.jobs.cycles = 1
		return quotaCycle(t, s)
	}
	said := func(delay time.Duration, st api.GitHubStatus, by string) {
		t.Helper()
		if st.SlowedBy != by || st.NextSyncAt == nil || !st.NextSyncAt.Equal(now.Add(delay)) || delay <= 2*time.Minute || st.NextRetryAt != nil || st.Stale {
			t.Fatalf("next in %s, want slowed by %s: %+v", delay, by, st)
		}
		note := "Sync slowed to save GitHub requests: next at " + st.NextSyncAt.Format("15:04") + " UTC"
		if sync := mcpSync(st, *now); sync.SlowedBy != by || !strings.HasPrefix(sync.Note, note) || mcpOpenJobs(st, *now, *now).Note != sync.Note {
			t.Fatalf("MCP: %+v", sync)
		}
		if got, err := s.githubSync(t.Context()); err != nil || got.SlowedBy != by || got.NextSyncAt == nil {
			t.Fatalf("Settings: %+v (%v)", got, err)
		}
	}
	delay, st := cycle(20, 4800) // 21 requests at 300/h
	said(delay, st, api.GitHubPauseBudget)
	delay, st = cycle(20, 1100) // 21 requests, 25 to spend until the reset
	said(delay, st, api.GitHubPauseReserve)
	*now = jobTestNow.Add(51 * time.Minute) // GitHub's reset
	cycle(0, 4800)                          // the 20 runs change back
	if delay, st = cycle(0, 4800); st.SlowedBy != "" || st.NextSyncAt != nil || delay != 2*time.Minute || slowedNote(st) != "" {
		t.Fatalf("back on time, next in %s: %+v", delay, st)
	}
}

// Cycles move apart as the shared quota falls, so the poller takes at most a
// quarter of what is left above the credential's floor.
func TestQuotaDelay(t *testing.T) {
	now := jobTestNow
	b := func(remaining int) githubBudget {
		return githubBudget{rateReading: rateReading{Remaining: &remaining, Reset: now.Add(time.Hour)}}
	}
	for _, c := range []struct {
		remaining, floor int
		want             time.Duration
	}{{4000, 200, 0}, {2500, 200, 0}, {1000, 200, 3 * time.Minute}, {600, 200, 6 * time.Minute}, {210, 200, time.Hour},
		{1800, 1000, 3 * time.Minute}, {1010, 1000, time.Hour}} {
		if got := quotaDelay(10, b(c.remaining), c.floor, now); got != c.want {
			t.Errorf("%d left: %s, want %s", c.remaining, got, c.want)
		}
	}
	if got := quotaDelay(10, githubBudget{}, githubRateFloor, now); got != 0 {
		t.Errorf("unknown count: %s", got)
	}
}

// A restart loses the ETag cache only: the listing is read again, stored jobs
// and history are not.
func TestRestartReadsNoStoredRunsAgain(t *testing.T) {
	s, q, now := quotaServer(t, quotaUser)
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
	s, q, now := quotaServer(t, quotaUser)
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
	if delay != pauseCheckEvery || !status.NextRetryAt.Equal(now.Add(20*time.Minute)) || status.PauseReason != api.GitHubPauseRetry || !status.Stale {
		t.Fatalf("throttled: next in %s, status %+v", delay, status)
	}
	q.fail = nil
	q.reset()
	*now = now.Add(16 * time.Minute)
	if delay, _ = quotaCycle(t, s); len(q.sent) != 0 || delay != 4*time.Minute {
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
	s, q, now := quotaServer(t, quotaUser)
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

// slowedServer has just synced runs open runs, all of them changed, with a
// request each and one for the listing. At the default cap of a user login (400
// an hour, nine seconds a request) 119 runs put the next cycle 18 minutes off;
// with remaining just above the reserve a few put it at GitHub's reset. The
// jobs were two minutes old at that sync.
func slowedServer(t *testing.T, runs, remaining int) (s *Server, q *quotaGitHub, now *time.Time, delay time.Duration) {
	t.Helper()
	s, q, now = quotaServer(t, quotaUser)
	if _, err := s.Store.DB.Exec(`DELETE FROM jobs; DELETE FROM runs`); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	q.listed, q.changed, q.remaining = runs, runs, remaining
	s.jobs.cycles = 1 // not a runner-list cycle
	delay, st := quotaCycle(t, s)
	if q.counted != runs+1 || st.LastSuccessAt == nil || !st.LastSuccessAt.Equal(*now) || st.PauseReason != "" {
		t.Fatalf("%d counted requests, want %d: %+v", q.counted, runs+1, st)
	}
	if _, err := s.Store.DB.Exec(`UPDATE jobs SET created_at=?`, now.Add(-2*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	return s, q, now, delay
}

// #507: what a healthy but slowed cycle read is current for every reader until
// the next one was due plus a margin, and never for more than 15 minutes,
// however far off that is: with 1,010 requests left it is at GitHub's reset.
// Then it is last known, once, with waits as they were at the sync and the
// time of the next one, until that one succeeds.
func TestSlowedCycleIsCurrentForAtMost15Minutes(t *testing.T) {
	for _, c := range []struct {
		runs, remaining int
		next            time.Duration
	}{{119, 4800, 18 * time.Minute}, {3, 1010, 49 * time.Minute}} {
		t.Run(fmt.Sprint(c.remaining, " left"), func(t *testing.T) {
			t.Parallel()
			s, q, now, delay := slowedServer(t, c.runs, c.remaining)
			last := *now
			if delay != c.next {
				t.Fatalf("next in %s, want %s", delay, c.next)
			}
			check := func(after time.Duration, stale bool) {
				t.Helper()
				*now = last.Add(after)
				st, err := s.Store.JobGitHubStatus(t.Context())
				if err != nil || st.Stale != stale || st.CurrentUntil == nil || !st.CurrentUntil.Equal(last.Add(15*time.Minute)) {
					t.Fatalf("%s after the sync: want stale %v: %+v (%v)", after, stale, st, err)
				}
				ov, err := s.computeOverview(t.Context(), "1h", time.Hour)
				if err != nil || ov.GitHub.Stale != stale || ov.Waiting.Stale != stale || ov.Live.Waiting != c.runs*quotaJobsPerRun {
					t.Fatalf("%s: overview github %v, waiting %v, live %+v (%v)", after, ov.GitHub.Stale, ov.Waiting.Stale, ov.Live, err)
				}
				for _, j := range ov.Running {
					if j.Unconfirmed != stale {
						t.Fatalf("%s: job %d unconfirmed %v", after, j.ID, j.Unconfirmed)
					}
				}
				if set, err := s.githubSync(t.Context()); err != nil || set.Stale != stale {
					t.Fatalf("%s: Settings stale %v (%v)", after, set.Stale, err)
				}
				sync := mcpSync(st, *now)
				if sync.OK == stale || !strings.HasPrefix(sync.Note, "Sync slowed to save GitHub requests: next at "+last.Add(c.next).Format("15:04")) {
					t.Fatalf("%s: MCP sync %+v", after, sync)
				}
				// #648: a wait is as old as the read that saw it, while that
				// read is current and when it is last known.
				wait := 2 * time.Minute
				if got := mcpLive(ov.Live).OldestWaitS; got == nil || *got != int64(wait.Seconds()) {
					t.Fatalf("%s: oldest wait %v, want %s", after, got, wait)
				}
				att, err := s.attention(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				kinds := map[string]bool{}
				for _, it := range att.Items {
					kinds[it.Kind] = true
				}
				if kinds["github_sync_stale"] != stale || kinds["queue_rising"] != (wait > 10*time.Minute) {
					t.Fatalf("%s: attention items %v", after, kinds)
				}
			}
			// One change per cycle: current, then last known until the next.
			for _, m := range []int{1, 7, 15} {
				check(time.Duration(m)*time.Minute, false)
			}
			check(15*time.Minute+time.Second, true)
			for m := 16 * time.Minute; m <= c.next; m += 11 * time.Minute {
				check(m, true)
			}
			*now, q.remaining = last.Add(c.next), 4800
			if _, st := quotaCycle(t, s); st.Stale || !st.LastSuccessAt.Equal(*now) {
				t.Fatalf("the next cycle: %+v", st)
			}
		})
	}
}

// #507: the time a slowed cycle was good for ends with a failed cycle and with
// a pause, and one stored by a server since stopped does not outlive the cap.
func TestCurrentUntilEndsEarly(t *testing.T) {
	stale := func(t *testing.T, s *Server, want bool) {
		t.Helper()
		if st, err := s.Store.JobGitHubStatus(t.Context()); err != nil || st.Stale != want {
			t.Fatalf("want stale %v: %+v (%v)", want, st, err)
		}
	}
	t.Run("failed cycle", func(t *testing.T) {
		t.Parallel()
		s, q, now, _ := slowedServer(t, 119, 4800)
		last := *now
		*now = last.Add(7 * time.Minute)
		stale(t, s, false)
		q.fail = func(w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		if _, st := quotaCycle(t, s); st.LastError == "" || !st.LastSuccessAt.Equal(last) || st.CurrentUntil != nil || !st.Stale {
			t.Fatalf("after a failed cycle: %+v", st)
		}
	})
	t.Run("pause", func(t *testing.T) {
		t.Parallel()
		s, _, now, _ := slowedServer(t, 3, 1010)
		*now = now.Add(time.Minute)
		left := 1000 // another tool's use
		if err := s.editGitHubBudget(t.Context(), budgetKey(quotaUser), func(b *githubBudget) error {
			b.Remaining = &left
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, st := quotaCycle(t, s); st.PauseReason != api.GitHubPauseReserve || st.CurrentUntil != nil || !st.Stale {
			t.Fatalf("paused: %+v", st)
		}
	})
	t.Run("restart", func(t *testing.T) {
		t.Parallel()
		s, _, now, _ := slowedServer(t, 119, 4800)
		st, err := s.Store.JobGitHubStatus(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		until := now.Add(51 * time.Minute)
		st.CurrentUntil = &until
		if err := s.Store.PutState(t.Context(), "github_status", st); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(16 * time.Minute)
		next, err := New(s.Cfg, s.Store, s.Log)
		if err != nil {
			t.Fatal(err)
		}
		next.Now, next.jobs.githubBase = s.Now, s.jobs.githubBase
		stale(t, next, true)
		if _, st := quotaCycle(t, next); st.Stale || !st.LastSuccessAt.Equal(*now) {
			t.Fatalf("its first cycle: %+v", st)
		}
	})
	t.Run("back on time", func(t *testing.T) {
		t.Parallel()
		s, q, now, _ := slowedServer(t, 119, 4800)
		q.changed = 0
		*now = now.Add(2 * time.Hour)
		quotaCycle(t, s) // the 119 runs change back
		*now = now.Add(2 * time.Hour)
		if delay, st := quotaCycle(t, s); delay != 2*time.Minute || st.CurrentUntil != nil || st.Stale {
			t.Fatalf("next in %s: %+v", delay, st)
		}
	})
}
