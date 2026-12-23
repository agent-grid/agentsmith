package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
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
