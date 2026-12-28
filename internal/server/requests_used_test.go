package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// requests_used is what GitHub charged this server, for each of its two caps:
// no 304, nothing over an hour old and nothing of another credential.
func TestRequestsUsed(t *testing.T) {
	s := jobTestServer(t, false)
	now := s.Now().UTC().Truncate(time.Minute)
	s.Now = func() time.Time { return now }
	unchanged, sent := false, 0
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent++
		if unchanged && r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"one"`)
		testJSON(t, w, github.Repo{DefaultBranch: "main"})
	}))
	configurePollTest(t, s, fake.URL, "asa_TESTTOKEN", []string{"acme/web"})
	if err := s.Store.PutSetting(t.Context(), store.SettingGitHubRequestsPerHour, 1400); err != nil {
		t.Fatal(err)
	}
	read := func(repo string, fast bool) {
		t.Helper()
		cred, err := s.pollingCredential(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		client, err := s.fastClientKeeping(cred, func(int) {}, 0)
		if !fast {
			client, err = s.newGitHubClient(cred, func(int) {})
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Repo(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when string, sync, queue int) {
		t.Helper()
		all := api.GitHubRequests{Sync: sync, SyncCap: 1400, Queue: queue, QueueCap: 1400}
		status, err := s.githubStatus(t.Context())
		if err != nil || status.RequestsUsed == nil || *status.RequestsUsed != all {
			t.Fatalf("%s: overview %+v, %v, want %+v", when, status.RequestsUsed, err, all)
		}
		settings, err := s.githubSync(t.Context())
		if err != nil || settings.RequestsUsed == nil || *settings.RequestsUsed != all {
			t.Fatalf("%s: settings %+v, %v, want %+v", when, settings.RequestsUsed, err, all)
		}
		if u := mcpSync(status, now).RequestsUsed; u == nil || api.GitHubRequests(*u) != all {
			t.Fatalf("%s: MCP %+v, want %+v", when, u, all)
		}
	}
	want("before the first request", 0, 0)
	read("acme/web", false)
	read("acme/api", false)
	read("acme/docs", true)
	want("three answers", 2, 1)

	unchanged = true
	read("acme/web", false)
	read("acme/docs", true)
	if sent != 5 {
		t.Fatalf("%d requests sent, want 5", sent)
	}
	want("two that changed nothing", 2, 1)

	// The count is stored: a restart keeps it.
	old := s
	var err error
	if s, err = New(old.Cfg, old.Store, nil); err != nil {
		t.Fatal(err)
	}
	s.Now, s.jobs.githubBase = old.Now, old.jobs.githubBase
	want("after a restart", 2, 1)

	unchanged = false
	now = now.Add(30 * time.Minute)
	read("acme/web", true)
	want("half an hour later", 2, 2)
	now = now.Add(31 * time.Minute)
	want("61 minutes after the first", 0, 1)

	if err := s.Store.PutSecret(context.Background(), store.SecretGitHubToken, "asa_TESTOTHER"); err != nil {
		t.Fatal(err)
	}
	want("with another credential", 0, 0)

	if err := s.Store.DeleteSecret(t.Context(), store.SecretGitHubToken); err != nil {
		t.Fatal(err)
	}
	if status, err := s.githubStatus(t.Context()); err != nil || status.RequestsUsed != nil {
		t.Fatalf("without a credential: %+v, %v", status.RequestsUsed, err)
	}
}

// It is computed on every read, and the poller never stores it.
func TestRequestsUsedNotStored(t *testing.T) {
	s := jobTestServer(t, false)
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/runs") {
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}})
			return
		}
		testJSON(t, w, map[string]any{"default_branch": "main", "runners": []any{}})
	}))
	configurePollTest(t, s, fake.URL, "asa_TESTTOKEN", []string{"acme/web"})
	_, status := quotaCycle(t, s)
	if status.RequestsUsed != nil {
		t.Errorf("stored: %+v", status.RequestsUsed)
	}
	got, err := s.githubStatus(t.Context())
	if err != nil || got.RequestsUsed == nil || got.RequestsUsed.Sync == 0 {
		t.Fatalf("after a sync: %+v, %v", got.RequestsUsed, err)
	}
	b, err := json.Marshal(got.RequestsUsed)
	if err != nil || strings.Contains(string(b), "asa_") || strings.Contains(string(b), "github_budget") {
		t.Errorf("%s, %v", b, err)
	}
}
