package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// #507: while GitHub sync is paused, every reader of open jobs keeps the last
// known ones and says so (stale, as_of); none answers a zero as if it were
// current. The runners matched against them stay live. However long the pause
// lasts, the jobs do not age out into a zero.
func TestPausedSyncKeepsLastKnownJobs(t *testing.T) {
	f := newWaitingFixture(t)
	e := f.e
	last := e.now()
	status, err := e.st.JobGitHubStatus(t.Context())
	if err != nil || status.Stale {
		t.Fatalf("before the pause: %+v %v", status, err)
	}
	until := last.Add(45 * time.Minute)
	status.PauseReason, status.NextRetryAt = api.GitHubPauseReserve, &until
	if err := e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
	tool := func(name string) map[string]any {
		t.Helper()
		out, ok := callTool(t, e.srv, name, map[string]any{})["structuredContent"].(map[string]any)
		if !ok {
			t.Fatalf("%s: no structured result", name)
		}
		return out
	}
	check := func(when string) {
		t.Helper()
		ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		if w := ov.Waiting; !ov.GitHub.Stale || !w.Stale || w.AsOf == nil || !w.AsOf.Equal(last.Truncate(time.Second)) || w.Jobs != 3 {
			t.Fatalf("%s: github stale %v, waiting %+v", when, ov.GitHub.Stale, w)
		}
		lastKnown := map[int64]bool{}
		for _, j := range ov.Running {
			if !j.Unconfirmed {
				t.Errorf("%s: job %d reads as confirmed", when, j.ID)
			}
			lastKnown[j.ID] = j.LastKnown
		}
		// 205 was not read by the last sync: listed, never counted.
		for id, want := range map[int64]bool{201: true, 202: true, 203: true, 204: true, 205: false} {
			if got, ok := lastKnown[id]; !ok || got != want {
				t.Errorf("%s: job %d listed %v, last known %v, want %v", when, id, ok, got, want)
			}
		}
		if len(ov.Capability) == 0 || ov.Capability[0].Waiting != 3 {
			t.Errorf("%s: capability %+v", when, ov.Capability)
		}
		for name, field := range map[string]string{"fleet_summary": "", "list_jobs": "", "what_needs_attention": "", "queue_times": "queued_now"} {
			res := tool(name)
			open, _ := res["open_jobs"].(map[string]any)
			if open["stale"] != true || open["as_of"] == nil || open["pause_reason"] != api.GitHubPauseReserve {
				t.Errorf("%s: %s open_jobs %v", when, name, open)
			}
			if field != "" && res[field] != float64(3) {
				t.Errorf("%s: %s %s = %v, want 3", when, name, field, res[field])
			}
		}
	}
	check("just paused")
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if ov.Runners.Online != 6 || ov.Runners.Busy != 2 {
		t.Fatalf("agent-reported runners: %+v", ov.Runners)
	}
	stale := 0
	for _, m := range decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items {
		if m.Waiting != nil {
			if !m.Waiting.Stale || m.Waiting.AsOf == nil {
				t.Errorf("machine %s: %+v", m.ID, m.Waiting)
			}
			stale++
		}
	}
	if stale == 0 {
		t.Error("no machine row says what waits")
	}
	// The stalled queue stays an item, said as last known.
	found := false
	for _, x := range tool("what_needs_attention")["items"].([]any) {
		it := x.(map[string]any)
		if ev := it["evidence"].(map[string]any); it["kind"] == "queue_rising" {
			found = ev["stale"] == true && ev["as_of"] != nil
		}
	}
	if !found {
		t.Error("what_needs_attention lost the stalled queue, or says it as current")
	}

	e.advance(100 * time.Hour)
	check("100 h later")
}

// A disconnected GitHub is not current either, and one that never synced has
// no time to give: its zero is marked, not stated.
func TestNeverSyncedIsStaleWithoutTime(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if !ov.GitHub.Stale || !ov.Waiting.Stale || ov.Waiting.AsOf != nil {
		t.Fatalf("github %+v, waiting %+v", ov.GitHub, ov.Waiting)
	}
}

// pauseSync pauses GitHub sync as the poller does at the shared reserve.
func pauseSync(t *testing.T, e *testEnv) {
	t.Helper()
	status, err := e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	until := e.now().Add(45 * time.Minute)
	status.PauseReason, status.NextRetryAt = api.GitHubPauseReserve, &until
	if err := e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
}

func toolResult(t *testing.T, e *testEnv, name string) map[string]any {
	t.Helper()
	out, ok := callTool(t, e.srv, name, map[string]any{})["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("%s: no structured result", name)
	}
	return out
}

// #507: a runner filter keeps the paused picture's mark and time: the scoped
// jobs are last known as of the last sync, never "not synced yet".
func TestScopedPausedOverviewKeepsItsTime(t *testing.T) {
	f := newWaitingFixture(t)
	last := f.e.now().Truncate(time.Second)
	for _, c := range []struct {
		when  string
		stale bool
	}{{"current", false}, {"paused", true}} {
		if c.stale {
			pauseSync(t, f.e)
			f.e.advance(20 * time.Minute)
		}
		// mac-ci: the selected runners match. acme-release: none does.
		for _, q := range []string{"&runner_labels=mac-ci", "&runner_labels=acme-release", ""} {
			w := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h"+q, nil)).Waiting
			if w.Scoped != (q != "") || w.Jobs != 3 || w.Stale != c.stale {
				t.Errorf("%s %q: %+v", c.when, q, w)
			}
			if c.stale && (w.AsOf == nil || !w.AsOf.Equal(last)) {
				t.Errorf("%s %q: as_of %v, want %v", c.when, q, w.AsOf, last)
			}
		}
	}
}

// #507: while sync is paused no wait grows. The fixture's jobs were 12, 5 and
// 2 minutes old at the last sync: hours later the longest wait is still 12
// minutes, a warning, and the other two never become long waits.
func TestPausedWaitsStopAtTheLastSync(t *testing.T) {
	f := newWaitingFixture(t)
	pauseSync(t, f.e)
	for _, by := range []time.Duration{0, 9 * time.Minute, 5 * time.Hour} {
		f.e.advance(by)
		sum := toolResult(t, f.e, "fleet_summary")
		live := sum["live"].(map[string]any)
		group := sum["waiting"].(map[string]any)["groups"].([]any)[0].(map[string]any)
		capability := sum["capability"].([]any)[0].(map[string]any)
		times := toolResult(t, f.e, "queue_times")
		for name, got := range map[string]any{"live": live["oldest_wait_s"], "waiting group": group["oldest_wait_s"],
			"capability": capability["oldest_wait_s"], "queue_times": times["longest_wait_s"]} {
			if got != 720.0 {
				t.Errorf("+%s: %s wait %v, want 720", by, name, got)
			}
		}
		items := 0
		for _, x := range toolResult(t, f.e, "what_needs_attention")["items"].([]any) {
			it := x.(map[string]any)
			if it["kind"] != "queue_rising" {
				continue
			}
			items++
			ev := it["evidence"].(map[string]any)
			if it["severity"] != "warning" || ev["wait_s"] != 720.0 || ev["jobs"] != 1.0 {
				t.Errorf("+%s: %v", by, it)
			}
			if s := it["summary"].(string); !strings.HasPrefix(s, "1 job(s) had waited more than 10 minutes for a self-hosted runner as of the last GitHub sync, ") || !strings.Contains(s, "; the longest 12 minutes by then.") {
				t.Errorf("+%s: summary %q", by, s)
			}
		}
		if items != 1 {
			t.Errorf("+%s: %d queue items, want 1", by, items)
		}
	}
}

// #507: the credential is part of the one staleness rule. Removed, the
// dashboard, every MCP tool and the job rows say so at once, before the
// poller's next cycle has stored it.
func TestRemovedCredentialIsStaleEverywhereAtOnce(t *testing.T) {
	f := newWaitingFixture(t)
	read := func() map[string]bool {
		t.Helper()
		ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		out := map[string]bool{"github": ov.GitHub.Stale, "waiting": ov.Waiting.Stale}
		for _, j := range ov.Running {
			if j.ID == 201 {
				out["job row"] = j.LastKnown
			}
		}
		for _, name := range []string{"fleet_summary", "list_jobs", "what_needs_attention", "queue_times"} {
			out[name] = toolResult(t, f.e, name)["open_jobs"].(map[string]any)["stale"] == true
		}
		if len(out) != 7 {
			t.Fatalf("readers: %v", out)
		}
		return out
	}
	for name, stale := range read() {
		if stale {
			t.Errorf("connected: %s is stale", name)
		}
	}
	if err := f.e.st.PutSecret(t.Context(), store.SecretGitHubToken, ""); err != nil {
		t.Fatal(err)
	}
	for name, stale := range read() {
		if !stale {
			t.Errorf("credential removed: %s still reads as current", name)
		}
	}
}

// #507 with on-demand runners (SPEC.md §3.7): while paused the decision
// calls for nothing, keeps the last known
// jobs, and their waits stop at the last sync on the page and in MCP.
func TestPausedBurstKeepsLastKnownWaits(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = '["self-hosted","linux","big"]' WHERE status = 'queued'`); err != nil {
		t.Fatal(err)
	}
	set := burstDryRun()
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	pauseSync(t, f.e)
	for _, by := range []time.Duration{0, 5 * time.Hour} {
		f.e.advance(by)
		for _, q := range []string{"", "&repos=acme/api", "&runner_labels=gpu"} {
			b := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h"+q, nil)).Burst
			if b == nil || b.Wanted != 0 || b.Reason != api.BurstReasonStale || len(b.Groups) != 1 {
				t.Fatalf("+%s %q: %+v", by, q, b)
			}
			// Only the 12-minute job had waited over 10 minutes by then.
			if g := b.Groups[0]; g.Waiting != 3 || g.Overdue != 1 {
				t.Errorf("+%s %q: %+v", by, q, g)
			}
		}
		g := toolResult(t, f.e, "fleet_summary")["burst"].(map[string]any)["groups"].([]any)[0].(map[string]any)
		if g["oldest_wait_s"] != 720.0 || g["overdue"] != 1.0 {
			t.Errorf("+%s: MCP %v", by, g)
		}
	}
}

// Burst keeps its own, stricter age limit: with syncs slowed, data 7 minutes
// old is still current for the dashboard, and burst calls for no VM on a queue
// read more than 90 seconds ago (#648).
func TestSlowedSyncDoesNotExtendBurst(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = '["self-hosted","linux","big"]' WHERE status = 'queued'`); err != nil {
		t.Fatal(err)
	}
	set := burstDryRun()
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	status, err := f.e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next, until := f.e.now().Add(18*time.Minute), f.e.now().Add(15*time.Minute)
	status.SlowedBy, status.NextSyncAt, status.CurrentUntil = api.GitHubPauseBudget, &next, &until
	if err := f.e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		by     time.Duration // since the last step
		wanted int
		reason string
	}{{80 * time.Second, 1, ""}, {20 * time.Second, 0, api.BurstReasonStale}, {5 * time.Minute, 0, api.BurstReasonStale}} {
		f.e.advance(c.by)
		ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		if ov.GitHub.Stale || ov.Waiting.Stale || ov.Waiting.Jobs != 3 {
			t.Fatalf("the dashboard's data is not current: %+v", ov.GitHub)
		}
		if b := ov.Burst; b == nil || b.Wanted != c.wanted || b.Reason != c.reason {
			t.Errorf("burst %+v, want %d VMs, reason %q", b, c.wanted, c.reason)
		}
		b := toolResult(t, f.e, "fleet_summary")["burst"].(map[string]any)
		if reason, _ := b["reason"].(string); b["wanted"] != float64(c.wanted) || reason != c.reason {
			t.Errorf("MCP burst %v", b)
		}
	}
}
