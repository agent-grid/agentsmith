package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

type fakeTelegramCollector struct {
	srv  *httptest.Server
	mu   sync.Mutex
	msgs []string
}

func newFakeTelegramCollector(t *testing.T) *fakeTelegramCollector {
	t.Helper()
	c := &fakeTelegramCollector{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(raw, &body)
		c.mu.Lock()
		c.msgs = append(c.msgs, body.Text)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *fakeTelegramCollector) waitCount(t *testing.T, want int) []string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		n := len(c.msgs)
		c.mu.Unlock()
		if n >= want {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.msgs) != want {
		t.Fatalf("captured %d telegram messages, want %d:\n%s", len(c.msgs), want, strings.Join(c.msgs, "\n---\n"))
	}
	out := make([]string, len(c.msgs))
	copy(out, c.msgs)
	return out
}

func (c *fakeTelegramCollector) takeAll(t *testing.T) []string {
	t.Helper()
	time.Sleep(40 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.msgs))
	copy(out, c.msgs)
	c.msgs = nil
	return out
}

func configureAllTelegramEvents(t *testing.T, s *Server, collector *fakeTelegramCollector, gran string) {
	t.Helper()
	s.tg.baseURL = collector.srv.URL
	s.tg.minInterval = -1
	t.Cleanup(s.closeTelegram)

	ctx := t.Context()
	if err := s.Store.PutSecret(ctx, store.SecretTelegramToken, "123456:TESTTELEGRAMTOKEN"); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSetting(ctx, store.SettingTelegram, api.TelegramSettings{
		Enabled:             true,
		ChatID:              "-1001234567890",
		CIGranularity:       gran,
		NotifyCIStart:       true,
		NotifyCIEnd:         true,
		NotifyMachineDown:   true,
		NotifyMachineUp:     true,
		NotifyMachineAdded:  true,
		NotifyRepoAdded:     true,
		NotifyPressure:      true,
		NotifyRunnerFailing: true,
		NotifyPollerPaused:  true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.syncTelegramConfig(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestTelegramCIEventsAndBaselining(t *testing.T) {
	s := jobTestServer(t, false)
	s.Cfg.PublicURL = "https://dash.example.com"
	collector := newFakeTelegramCollector(t)
	configureAllTelegramEvents(t, s, collector, api.TelegramCIGranularityBoth)

	ctx := t.Context()
	start := s.Now()
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "ghp_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SaveSettings(ctx, api.Settings{
		WatchedRepos:  []string{"acme/web"},
		PollIntervalS: 60,
		BackfillHours: 24,
	}); err != nil {
		t.Fatal(err)
	}

	var phase atomic.Int32
	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4500")
		p := phase.Load()
		run100Done := start.Add(-20 * time.Minute)
		run101Start := start.Add(-5 * time.Minute)
		run102Start := start
		run102End := start.Add(45 * time.Second)

		runs := []github.Run{
			{
				ID: 100, Name: "Old CI", Event: "push", Branch: "main", Status: "completed", Conclusion: "success",
				Attempt: 1, Created: start.Add(-30 * time.Minute), Started: &run100Done, Updated: run100Done,
			},
		}
		if p == 0 {
			runs = append(runs, github.Run{
				ID: 101, Name: "Build", Event: "pull_request", Branch: "feat/a", Status: "in_progress",
				Attempt: 1, Created: run101Start, Started: &run101Start, Updated: run101Start,
			})
		} else {
			runs = append(runs,
				github.Run{
					ID: 101, Name: "Build", Event: "pull_request", Branch: "feat/a", Status: "completed", Conclusion: "failure",
					Attempt: 1, Created: run101Start, Started: &run101Start, Updated: start,
				},
				github.Run{
					ID: 102, Name: `Deploy <prod> & "canary"`, Event: "push", Branch: "main", Status: "in_progress",
					Attempt: 1, Created: run102Start, Started: &run102Start, Updated: run102End,
				},
			)
		}

		switch r.URL.Path {
		case "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []github.Runner{}})
		case "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": runs})
		case "/repos/acme/web/actions/runs/100/jobs":
			testJSON(t, w, map[string]any{"jobs": []github.Job{
				{ID: 1000, Attempt: 1, Name: "old-job", Status: "completed", Conclusion: "success", Created: start.Add(-30 * time.Minute), Started: &run100Done, Completed: &run100Done},
			}})
		case "/repos/acme/web/actions/runs/101/jobs":
			j := github.Job{ID: 1001, Attempt: 1, Name: "unit", Status: "in_progress", Created: run101Start, Started: &run101Start, RunnerName: "runner-1"}
			if p >= 1 {
				j.Status = "completed"
				j.Conclusion = "failure"
				j.Completed = &start
			}
			testJSON(t, w, map[string]any{"jobs": []github.Job{j}})
		case "/repos/acme/web/actions/runs/102/jobs":
			testJSON(t, w, map[string]any{"jobs": []github.Job{
				{ID: 1002, Attempt: 1, Name: "deploy <job>", Status: "in_progress", Created: run102Start, Started: &run102Start, RunnerName: "runner-2"},
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeGH.Close()
	s.jobs.githubBase = fakeGH.URL

	// Cycle 1: baseline existing historical + open runs without sending notifications.
	if _, err := s.pollCycle(ctx); err != nil {
		t.Fatal(err)
	}
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("baseline poll sent %d messages, want 0:\n%v", len(got), got)
	}

	// Cycle 2: run 101 + job 1001 complete, run 102 + job 1002 start -> 4 notifications.
	phase.Store(1)
	if _, err := s.pollCycle(ctx); err != nil {
		t.Fatal(err)
	}
	msgs := collector.waitCount(t, 4)
	joined := strings.Join(msgs, "\n")
	for _, want := range []string{
		"CI finished: failure",
		"Job finished: failure",
		"CI started",
		"Deploy &lt;prod&gt; &amp; &quot;canary&quot;",
		"Job started",
		"deploy &lt;job&gt;",
		"https://dash.example.com/#/jobs",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in messages:\n%s", want, joined)
		}
	}
	collector.takeAll(t)

	// Cycle 3: steady state produces zero duplicate notifications.
	if _, err := s.pollCycle(ctx); err != nil {
		t.Fatal(err)
	}
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("repeat poll sent %d duplicate messages, want 0", len(got))
	}
}

func TestTelegramCIGranularityRunVsJob(t *testing.T) {
	for _, tc := range []struct {
		gran     string
		wantSub  string
		forbid   string
		wantMsgs int
	}{
		{api.TelegramCIGranularityRun, "CI started", "Job started", 1},
		{api.TelegramCIGranularityJob, "Job started", "CI started", 1},
	} {
		t.Run(tc.gran, func(t *testing.T) {
			s := jobTestServer(t, false)
			collector := newFakeTelegramCollector(t)
			configureAllTelegramEvents(t, s, collector, tc.gran)

			ctx := t.Context()
			start := s.Now()
			if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "ghp_TESTTOKEN"); err != nil {
				t.Fatal(err)
			}
			if err := s.Store.SaveSettings(ctx, api.Settings{
				WatchedRepos:  []string{"acme/web"},
				PollIntervalS: 60,
				BackfillHours: 24,
			}); err != nil {
				t.Fatal(err)
			}

			var phase atomic.Int32
			fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-RateLimit-Remaining", "4500")
				var runs []github.Run
				if phase.Load() >= 1 {
					runs = []github.Run{{ID: 201, Name: "CI", Event: "push", Branch: "main", Status: "in_progress", Attempt: 1, Created: start, Started: &start, Updated: start}}
				}
				switch r.URL.Path {
				case "/repos/acme/web":
					testJSON(t, w, github.Repo{DefaultBranch: "main"})
				case "/repos/acme/web/actions/runners":
					testJSON(t, w, map[string]any{"runners": []github.Runner{}})
				case "/repos/acme/web/actions/runs":
					testJSON(t, w, map[string]any{"workflow_runs": runs})
				case "/repos/acme/web/actions/runs/201/jobs":
					testJSON(t, w, map[string]any{"jobs": []github.Job{
						{ID: 2001, Attempt: 1, Name: "lint", Status: "in_progress", Created: start, Started: &start},
					}})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer fakeGH.Close()
			s.jobs.githubBase = fakeGH.URL

			// Baseline empty repo.
			if _, err := s.pollCycle(ctx); err != nil {
				t.Fatal(err)
			}
			collector.takeAll(t)

			// Add new active run+job.
			phase.Store(1)
			if _, err := s.pollCycle(ctx); err != nil {
				t.Fatal(err)
			}
			msgs := collector.waitCount(t, tc.wantMsgs)
			if !strings.Contains(msgs[0], tc.wantSub) || strings.Contains(msgs[0], tc.forbid) {
				t.Fatalf("granularity %s got %q", tc.gran, msgs[0])
			}
		})
	}
}

func TestTelegramMachineDownUpAndPressureAndFailingRunner(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	collector := newFakeTelegramCollector(t)
	configureAllTelegramEvents(t, e.srv, collector, api.TelegramCIGranularityRun)

	ctx := t.Context()
	now := e.now()

	// Seed an already-offline machine and an online machine before startup baseline.
	if _, err := e.st.DB.ExecContext(ctx,
		`INSERT INTO machines(id, display_name, hostname, os, arch, cores, mem_total, agent_version, token_hash, created_at, last_seen_at)
		 VALUES ('m_old', 'old-box', 'old-box', 'linux', 'amd64', 4, 8000000000, '0.1.0', 'h1', ?, ?),
		        ('m_live', 'live-box', 'live-box', 'linux', 'amd64', 4, 8000000000, '0.1.0', 'h2', ?, ?)`,
		now.Add(-time.Hour).Unix(), now.Add(-10*time.Minute).Unix(),
		now.Add(-time.Hour).Unix(), now.Unix(),
	); err != nil {
		t.Fatal(err)
	}

	e.srv.baselineTelegramState(ctx)
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("baseline sent %d messages, want 0", len(got))
	}

	// Advance past attnOfflineAfter -> m_live goes offline; m_old was already offline so it stays silent.
	e.advance(attnOfflineAfter + 10*time.Second)
	e.srv.checkTelegramFleetEvents(ctx)
	msgs := collector.waitCount(t, 1)
	if !strings.Contains(msgs[0], "Machine offline") || !strings.Contains(msgs[0], "live-box") {
		t.Fatalf("unexpected down message: %q", msgs[0])
	}
	collector.takeAll(t)

	// Repeat check does not spam.
	e.srv.checkTelegramFleetEvents(ctx)
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("repeat offline check sent %d messages, want 0", len(got))
	}

	// Heartbeat brings live-box back online and reports a failing managed runner + 96% disk usage.
	hbAt := e.now()
	if _, err := e.st.ApplyHeartbeat(ctx, "m_live", hbAt, api.Heartbeat{
		ProtocolVersion: api.ProtocolVersion,
		SentAt:          hbAt,
		Host:            api.Host{Hostname: "live-box", OS: "linux", Arch: "amd64", Cores: 4, MemTotal: 8000000000, AgentVersion: "0.1.0"},
		Samples:         []api.Sample{{T: hbAt, DiskTotal: 1000, DiskUsed: 960}},
		RunnersOK:       true,
		Runners: []api.RunnerState{
			{RootHash: "abcdef012345", Name: "r-fail", Scope: "acme/web", Managed: true, Failing: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	e.srv.onTelegramHeartbeat(ctx, "m_live", api.Heartbeat{
		RunnersOK: true,
		Runners: []api.RunnerState{
			{RootHash: "abcdef012345", Name: "r-fail", Scope: "acme/web", Managed: true, Failing: true},
		},
	})
	msgs = collector.waitCount(t, 2)
	joined := strings.Join(msgs, "\n")
	if !strings.Contains(joined, "Machine online") || !strings.Contains(joined, "Runner failing") || !strings.Contains(joined, "r-fail") {
		t.Fatalf("expected online + runner failing, got:\n%s", joined)
	}
	collector.takeAll(t)

	// Repeat failing heartbeat -> no duplicate runner failing alert.
	e.srv.onTelegramHeartbeat(ctx, "m_live", api.Heartbeat{
		RunnersOK: true,
		Runners: []api.RunnerState{
			{RootHash: "abcdef012345", Name: "r-fail", Scope: "acme/web", Managed: true, Failing: true},
		},
	})
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("repeat failing heartbeat sent %d messages", len(got))
	}

	// Fleet check catches critical disk_full pressure once.
	e.srv.checkTelegramFleetEvents(ctx)
	msgs = collector.waitCount(t, 1)
	if !strings.Contains(msgs[0], "Machine pressure (critical)") || !strings.Contains(msgs[0], "disk_full") {
		t.Fatalf("unexpected pressure msg: %q", msgs[0])
	}
	collector.takeAll(t)

	e.srv.checkTelegramFleetEvents(ctx)
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("repeat pressure check sent %d messages", len(got))
	}
}

func TestTelegramEnrollWatchAndPollerPause(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	collector := newFakeTelegramCollector(t)
	configureAllTelegramEvents(t, e.srv, collector, api.TelegramCIGranularityRun)

	// Watch a repo via PATCH -> RepoAdded notification.
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{
		Watch: &api.WatchChange{Repo: "acme/web", Watch: true},
	})
	msgs := collector.waitCount(t, 1)
	if !strings.Contains(msgs[0], "Repository watched") || !strings.Contains(msgs[0], "acme/web") {
		t.Fatalf("unexpected repo added msg: %q", msgs[0])
	}
	collector.takeAll(t)

	// Enroll a machine (without runner spec so no GitHub registration call needed).
	jt := e.joinToken(api.JoinTokenRequest{Uses: 1})
	code, er := e.enroll(jt.Token)
	if code != http.StatusOK || er.MachineID == "" {
		t.Fatalf("enroll failed: %d", code)
	}
	msgs = collector.waitCount(t, 1)
	if !strings.Contains(msgs[0], "Machine enrolled") {
		t.Fatalf("unexpected enroll msg: %q", msgs[0])
	}
	collector.takeAll(t)

	// First heartbeat for newly enrolled machine does not fire Machine online.
	e.heartbeat(er.AgentToken, api.Heartbeat{
		ProtocolVersion: api.ProtocolVersion,
		SentAt:          e.now(),
		Host:            api.Host{Hostname: "build-1", OS: "linux", Arch: "amd64", Cores: 4, MemTotal: 8 << 30, AgentVersion: api.Version},
	})
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("first heartbeat fired unexpected messages: %v", got)
	}

	// Poller pause is edge-triggered.
	resume := e.now().Add(10 * time.Minute)
	if err := e.srv.saveGitHubStatus(t.Context(), api.GitHubStatus{
		PauseReason: api.GitHubPauseBudget,
		NextRetryAt: &resume,
		LastError:   "hourly budget reached",
	}); err != nil {
		t.Fatal(err)
	}
	msgs = collector.waitCount(t, 1)
	if !strings.Contains(msgs[0], "GitHub poller paused") || !strings.Contains(msgs[0], "budget") {
		t.Fatalf("unexpected poller pause msg: %q", msgs[0])
	}
	collector.takeAll(t)

	if err := e.srv.saveGitHubStatus(t.Context(), api.GitHubStatus{
		PauseReason: api.GitHubPauseBudget,
		NextRetryAt: &resume,
	}); err != nil {
		t.Fatal(err)
	}
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("repeat poller pause sent %d messages", len(got))
	}
}

func TestTelegramCIPruneByAge(t *testing.T) {
	s := jobTestServer(t, false)
	collector := newFakeTelegramCollector(t)
	configureAllTelegramEvents(t, s, collector, api.TelegramCIGranularityBoth)

	ctx := t.Context()
	now := s.Now()
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "ghp_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SaveSettings(ctx, api.Settings{
		WatchedRepos:  []string{"acme/web"},
		PollIntervalS: 60,
		BackfillHours: 24,
	}); err != nil {
		t.Fatal(err)
	}

	// Recent completed run & job (1 hour ago) and one new run to trigger a live poll page.
	recentTime := now.Add(-time.Hour)
	var phase atomic.Int32
	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4500")
		runs := []github.Run{
			{ID: 500, Name: "Recent", Event: "push", Branch: "main", Status: "completed", Conclusion: "success", Attempt: 1, Created: recentTime, Started: &recentTime, Updated: recentTime},
		}
		if phase.Load() >= 1 {
			runs = append(runs, github.Run{ID: 501, Name: "Fresh", Event: "push", Branch: "main", Status: "completed", Conclusion: "success", Attempt: 1, Created: now, Started: &now, Updated: now})
		}
		switch r.URL.Path {
		case "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []github.Runner{}})
		case "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": runs})
		case "/repos/acme/web/actions/runs/500/jobs":
			testJSON(t, w, map[string]any{"jobs": []github.Job{
				{ID: 5000, Attempt: 1, Name: "recent-job", Status: "completed", Conclusion: "success", Created: recentTime, Started: &recentTime, Completed: &recentTime},
			}})
		case "/repos/acme/web/actions/runs/501/jobs":
			testJSON(t, w, map[string]any{"jobs": []github.Job{
				{ID: 5001, Attempt: 1, Name: "fresh-job", Status: "completed", Conclusion: "success", Created: now, Started: &now, Completed: &now},
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeGH.Close()
	s.jobs.githubBase = fakeGH.URL

	// Cycle 1 baselines run 500 & job 5000.
	if _, err := s.pollCycle(ctx); err != nil {
		t.Fatal(err)
	}
	collector.takeAll(t)

	// Fill seenRuns and seenJobs past maxTrackedCIEntries with old (>48h) completed entries.
	ev := s.eventsState()
	oldTime := now.Add(-(ciSeenRetention + time.Hour))
	ev.mu.Lock()
	for i := 0; i < maxTrackedCIEntries+50; i++ {
		ev.seenRuns[ciRunKey{id: int64(10000 + i), attempt: 1}] = ciNotifyState{started: true, completed: true, seenAt: oldTime}
		ev.seenJobs[ciJobKey{id: int64(20000 + i), attempt: 1}] = ciNotifyState{started: true, completed: true, seenAt: oldTime}
	}
	ev.mu.Unlock()

	// Cycle 2 adds run 501 + job 5001 (triggering pruneCIRuns/pruneCIJobs) and re-lists run 500.
	phase.Store(1)
	if _, err := s.pollCycle(ctx); err != nil {
		t.Fatal(err)
	}
	msgs := collector.waitCount(t, 2) // only run 501 and job 5001, never run 500 or job 5000!
	joined := strings.Join(msgs, "\n")
	if strings.Contains(joined, "Recent") || strings.Contains(joined, "recent-job") {
		t.Fatalf("recent completed run/job was re-announced after prune:\n%s", joined)
	}

	ev.mu.Lock()
	if _, ok := ev.seenRuns[ciRunKey{id: 10000, attempt: 1}]; ok {
		ev.mu.Unlock()
		t.Fatal("expected >48h completed run to be pruned")
	}
	if _, ok := ev.seenRuns[ciRunKey{id: 500, attempt: 1}]; !ok {
		ev.mu.Unlock()
		t.Fatal("expected recent completed run 500 to be retained")
	}
	if _, ok := ev.seenJobs[ciJobKey{id: 20000, attempt: 1}]; ok {
		ev.mu.Unlock()
		t.Fatal("expected >48h completed job to be pruned")
	}
	if _, ok := ev.seenJobs[ciJobKey{id: 5000, attempt: 1}]; !ok {
		ev.mu.Unlock()
		t.Fatal("expected recent completed job 5000 to be retained")
	}
	ev.mu.Unlock()
}

func TestTelegramInactiveSkipsAndRebaselinesOnEnable(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	collector := newFakeTelegramCollector(t)
	e.srv.tg.baseURL = collector.srv.URL
	e.srv.tg.minInterval = -1
	t.Cleanup(e.srv.closeTelegram)

	ctx := t.Context()
	now := e.now()
	if _, err := e.st.DB.ExecContext(ctx,
		`INSERT INTO machines(id, display_name, hostname, os, arch, cores, mem_total, agent_version, token_hash, created_at, last_seen_at)
		 VALUES ('m_off', 'off-box', 'off-box', 'linux', 'amd64', 4, 8000000000, '0.1.0', 'h1', ?, ?)`,
		now.Add(-time.Hour).Unix(), now.Add(-10*time.Minute).Unix(),
	); err != nil {
		t.Fatal(err)
	}

	// While Telegram is disabled, fleet monitor tick does nothing and leaves baselined=false.
	e.srv.checkTelegramFleetEvents(ctx)
	ev := e.srv.eventsState()
	ev.mu.Lock()
	if ev.baselined {
		ev.mu.Unlock()
		t.Fatal("expected baselined=false while Telegram is disabled")
	}
	ev.mu.Unlock()
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("disabled monitor sent %d messages", len(got))
	}

	// Now configure and enable Telegram; the first active tick re-baselines silently without
	// firing a stale offline alert for m_off.
	configureAllTelegramEvents(t, e.srv, collector, api.TelegramCIGranularityRun)
	e.srv.checkTelegramFleetEvents(ctx)
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("re-baseline tick fired stale messages: %v", got)
	}
	ev.mu.Lock()
	if !ev.baselined {
		ev.mu.Unlock()
		t.Fatal("expected baselined=true after first active tick")
	}
	ev.mu.Unlock()
}

func TestTelegramPollerPauseBaselinedAtStartup(t *testing.T) {
	st, err := openMigratedStore(t.TempDir() + "/agentsmith.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := t.Context()
	resume := jobTestNow.Add(15 * time.Minute)
	if err := st.PutState(ctx, "github_status", api.GitHubStatus{
		PauseReason: api.GitHubPauseReserve,
		NextRetryAt: &resume,
	}); err != nil {
		t.Fatal(err)
	}

	s, err := New(Config{Listen: "127.0.0.1:7878"}, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	collector := newFakeTelegramCollector(t)
	configureAllTelegramEvents(t, s, collector, api.TelegramCIGranularityRun)

	// Same pause reason persisted before startup must not re-notify.
	if err := s.saveGitHubStatus(ctx, api.GitHubStatus{
		PauseReason: api.GitHubPauseReserve,
		NextRetryAt: &resume,
	}); err != nil {
		t.Fatal(err)
	}
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("startup pause re-announced: %v", got)
	}
}

func TestTelegramPressureCooldown(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	collector := newFakeTelegramCollector(t)
	configureAllTelegramEvents(t, e.srv, collector, api.TelegramCIGranularityRun)

	ctx := t.Context()
	now := e.now()
	if _, err := e.st.DB.ExecContext(ctx,
		`INSERT INTO machines(id, display_name, hostname, os, arch, cores, mem_total, agent_version, token_hash, created_at, last_seen_at)
		 VALUES ('m_disk', 'disk-box', 'disk-box', 'linux', 'amd64', 4, 8000000000, '0.1.0', 'h1', ?, ?)`,
		now.Add(-time.Hour).Unix(), now.Unix(),
	); err != nil {
		t.Fatal(err)
	}
	e.srv.baselineTelegramState(ctx)

	pushDisk := func(used uint64) {
		at := e.now()
		if _, err := e.st.ApplyHeartbeat(ctx, "m_disk", at, api.Heartbeat{
			ProtocolVersion: api.ProtocolVersion,
			SentAt:          at,
			Host:            api.Host{Hostname: "disk-box", OS: "linux", Arch: "amd64", Cores: 4, MemTotal: 8000000000, AgentVersion: "0.1.0"},
			Samples:         []api.Sample{{T: at, DiskTotal: 1000, DiskUsed: used}},
		}); err != nil {
			t.Fatal(err)
		}
		e.srv.checkTelegramFleetEvents(ctx)
	}

	// Cross warning threshold (91%) -> 1 alert.
	e.advance(5 * time.Second)
	pushDisk(910)
	collector.waitCount(t, 1)
	collector.takeAll(t)

	// Drop below threshold (80%) then spike back to 91% within cooldown -> suppressed.
	e.advance(10 * time.Second)
	pushDisk(800)
	e.advance(10 * time.Second)
	pushDisk(910)
	if got := collector.takeAll(t); len(got) != 0 {
		t.Fatalf("flapping pressure alert bypassed cooldown: %v", got)
	}

	// Escalating to critical (96%) bypasses cooldown immediately.
	e.advance(10 * time.Second)
	pushDisk(960)
	msgs := collector.waitCount(t, 1)
	if !strings.Contains(msgs[0], "critical") {
		t.Fatalf("expected critical escalation alert, got %q", msgs[0])
	}
}
