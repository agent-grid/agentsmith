package github

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Every run of the three lists is there once, at its newest state: the last
// list here is from before run 1 was started again. Run 5 has the same time in
// two lists: the one in progress counts.
func TestRunsBeforeStopKeepsTheNewestState(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	run := func(id int64, status string, attempt int, after time.Duration) Run {
		return Run{ID: id, Status: status, Attempt: attempt, Created: at, Updated: at.Add(after)}
	}
	lists := [][]Run{
		{run(1, "queued", 1, 0), run(2, "queued", 1, 0)},
		{run(1, "in_progress", 2, time.Minute), run(3, "in_progress", 1, 0), run(5, "in_progress", 1, 0)},
		{run(1, "queued", 1, 0), run(2, "queued", 1, time.Minute), run(4, "queued", 1, 0), run(5, "queued", 1, 0)},
	}
	asked := 0
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked >= len(lists) || r.URL.Query().Get("status") != ListsBeforeStop[asked] {
			t.Errorf("request %d: %s", asked, r.URL)
			return
		}
		runs := lists[asked]
		asked++
		if err := json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "workflow_runs": runs}); err != nil {
			t.Error(err)
		}
	}))
	defer fake.Close()
	client, err := New(fake.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.RunsBeforeStop(t.Context(), "acme/web")
	want := []Run{lists[1][0], lists[2][1], lists[1][1], lists[1][2], lists[2][2]}
	if err != nil || asked != 3 || len(got) != len(want) {
		t.Fatalf("%d requests, %+v, %v", asked, got, err)
	}
	for i := range want {
		if g, w := got[i], want[i]; g.ID != w.ID || g.Status != w.Status || g.Attempt != w.Attempt || !g.Updated.Equal(w.Updated) {
			t.Errorf("run %d is %+v, want %+v", i, g, w)
		}
	}
}
