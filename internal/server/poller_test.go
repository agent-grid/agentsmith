package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// jobTestNow is jobTestServer's fixed clock.
var jobTestNow = time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)

func jobTestServer(t *testing.T, demo bool) *Server {
	t.Helper()
	return jobTestServerOn(t, demo, openMigratedStore)
}

// jobTestServerOn is jobTestServer over a store from open (given a path
// in the test's own temp dir).
func jobTestServerOn(t *testing.T, demo bool, open func(path string) (*store.Store, error)) *Server {
	t.Helper()
	st, err := open(filepath.Join(t.TempDir(), dbFileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	s, err := New(Config{Demo: demo, Listen: "127.0.0.1:7878"}, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return jobTestNow }
	return s
}

func TestPollerRetriesCompletedRerunAndThrottles(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	start := s.Now()
	now := start
	s.Now = func() time.Time { return now }
	var phase atomic.Int32
	var requests, secondPages atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer asa_TESTTOKEN" || r.Header.Get("Accept") != "application/vnd.github+json" ||
			r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" || r.Header.Get("User-Agent") != "agentsmith/"+api.Version {
			t.Error("GitHub REST request headers are incomplete")
		}
		step := phase.Load()
		w.Header().Set("X-RateLimit-Remaining", "4200")
		run := github.Run{ID: 11, Name: "Checks", Event: "pull_request", Branch: "topic", Created: start.Add(-time.Hour),
			Updated: start.Add(-time.Minute), Status: "completed", Attempt: 1}
		if step >= 1 {
			run.Updated = start
			run.Attempt = 2
		}
		switch r.URL.Path {
		case "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/repos/acme/web/actions/runners":
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(start.Add(time.Hour).Unix()))
			w.WriteHeader(http.StatusForbidden)
		case "/repos/acme/web/actions/runs":
			if step >= 4 {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("Retry-After", "75")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.URL.Query().Get("created") == "" || r.URL.Query().Get("per_page") != "100" {
				t.Error("missing run query")
			}
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{run}})
		case "/repos/acme/web/actions/runs/11":
			testJSON(t, w, run)
		case "/repos/acme/web/actions/runs/11/jobs", "/repositories/10/actions/runs/11/jobs":
			if r.URL.Query().Get("filter") != "all" || r.URL.Query().Get("per_page") != "100" {
				t.Error("missing jobs query")
			}
			created := start.Add(-time.Hour)
			job := github.Job{ID: 21, Attempt: 1, Name: "Test", Status: "completed", Conclusion: "success", Created: created}
			jobs := []github.Job{job}
			if step >= 1 {
				if r.URL.Query().Get("page") == "2" {
					secondPages.Add(1)
					if step == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					jobs = []github.Job{{ID: 123, Attempt: 2, Name: "Queue", Status: "queued", Created: created}}
				} else {
					w.Header().Set("Link", "<"+testutil.FakeURL(r)+`/repositories/10/actions/runs/11/jobs?filter=all&per_page=100&page=2>; rel="next"`)
					for id := int64(23); id < 123; id++ {
						now := created.Add(12 * time.Second)
						jobs = append(jobs, github.Job{ID: id, Attempt: 2, Name: "Matrix", Status: "completed", Conclusion: "success",
							Created: created, Started: &now, Completed: &now})
					}
					jobs = jobs[1:]
				}
			}
			testJSON(t, w, map[string]any{"jobs": jobs})
		default:
			t.Errorf("unexpected GitHub endpoint %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	poll := func() {
		t.Helper()
		if _, err := s.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint := func(wantAttempt int64, wantSynced int64, wantCount int) {
		t.Helper()
		var attempt int64
		var synced, updated sql.NullInt64
		err := s.Store.DB.QueryRowContext(ctx, `SELECT run_attempt,jobs_synced_attempt,jobs_synced_updated_at FROM runs WHERE id=11`).Scan(&attempt, &synced, &updated)
		if err != nil {
			t.Fatal(err)
		}
		if !synced.Valid || !updated.Valid || attempt != wantAttempt || synced.Int64 != wantSynced {
			t.Fatalf("checkpoint attempt %d, synced %v, updated %v", attempt, synced, updated)
		}
		jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{})
		if err != nil || len(jobs) != wantCount {
			t.Fatalf("jobs count = %d, want %d, error = %v", len(jobs), wantCount, err)
		}
	}
	poll()
	checkpoint(1, 1, 1)
	phase.Store(1)
	poll()
	checkpoint(2, 1, 1)
	phase.Store(2)
	now = now.Add(time.Minute)
	poll()
	checkpoint(2, 2, 102)
	if got := secondPages.Load(); got != 2 {
		t.Fatalf("page two requests = %d, want 2", got)
	}
	queued, err := s.Store.QueryJobs(ctx, store.JobQuery{Status: "queued"})
	if err != nil || len(queued) != 1 {
		t.Fatalf("queued jobs = %v, error = %v", queued, err)
	}
	job := queued[0]
	if job.RunnerID != nil || job.StartedAt != nil || job.CompletedAt != nil || job.RanOn != "" || job.Workflow != "Checks" || job.Branch != "topic" {
		t.Fatalf("queued job = %+v", job)
	}
	poll()
	poll()
	status, err := s.Store.JobGitHubStatus(ctx)
	if err != nil || status.NextRetryAt != nil || status.LastError != "" || status.LastSuccessAt == nil {
		t.Fatalf("runner permission status = %+v, error = %v", status, err)
	}
	var runnersStatus runnerPollStatus
	if _, err := s.Store.GetState(ctx, "github_runners_status/acme/web", &runnersStatus); err != nil || !strings.Contains(runnersStatus.Error, "HTTP 403") {
		t.Fatalf("optional runner status = %+v, error = %v", runnersStatus, err)
	}
	phase.Store(4)
	poll()
	status, err = s.Store.JobGitHubStatus(ctx)
	if err != nil || status.NextRetryAt == nil || !status.NextRetryAt.Equal(now.Add(75*time.Second)) ||
		status.RateRemaining == nil || *status.RateRemaining != 0 {
		t.Fatalf("throttle status = %+v, error = %v", status, err)
	}
	before := requests.Load()
	poll()
	if requests.Load() != before {
		t.Fatal("called GitHub during throttle")
	}
}

func TestRegistrationUsesProvisionToken(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/acme/web/actions/runners/registration-token" {
			t.Error("wrong registration request")
		}
		if r.Header.Get("Authorization") != "Bearer asa_TESTPROVISION" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		testJSON(t, w, github.Registration{Token: "asa_TESTREGISTRATION", Expires: s.Now().Add(time.Hour)})
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTPOLL"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.mintRegistrationToken(ctx, "acme/web"); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatal("expected HTTP 403 when falling back to poll token")
	}
	if err := s.Store.PutSecret(ctx, store.SecretGitHubProvisionToken, "asa_TESTPROVISION"); err != nil {
		t.Fatal(err)
	}
	token, expires, err := s.mintRegistrationToken(ctx, "acme/web")
	if err != nil || token != "asa_TESTREGISTRATION" || !expires.Equal(s.Now().Add(time.Hour)) {
		t.Fatal("expected the registration token and expiration")
	}
}

func testJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Error(err)
	}
}
