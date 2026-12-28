package server

import (
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// The Jobs page and MCP list_jobs, without a status, have a job that an approval
// let go in their period, created long before it, on their last page (#781).
func TestTheListsHaveAJobLetGoInTheirPeriod(t *testing.T) {
	s := jobTestServer(t, true)
	now := s.Now().UTC()
	for i := range int64(3) {
		at := now.Add(-time.Duration(i+1) * time.Hour)
		seedRun(t, s, "acme/web", github.Run{ID: 8000 + i, Name: "CI", Event: "push", Created: at, Updated: at, Status: "queued", Attempt: 1},
			github.Job{ID: 80001 + i, Name: "test", Created: at, Status: "queued"})
	}
	old := now.Add(-20 * 24 * time.Hour)
	for _, status := range []string{"waiting", "queued"} {
		seedRun(t, s, "acme/web", github.Run{ID: 9000, Name: "Deploy", Event: "push", Created: old, Updated: old, Status: status, Attempt: 1},
			github.Job{ID: 90001, Name: "deploy", Created: old, Status: status})
	}
	request := jobEndpointRequests(t, s)
	pages := func(next func(cursor string) ([]int64, string)) (ids []int64) {
		cursor := ""
		for range 50 {
			page, c := next(cursor)
			if ids = append(ids, page...); c == "" {
				return ids
			}
			cursor = c
		}
		t.Fatal("no last page")
		return nil
	}
	for name, ids := range map[string][]int64{
		"list_jobs": pages(func(cursor string) (ids []int64, next string) {
			args := map[string]any{"window": "24h", "limit": 2}
			if cursor != "" {
				args["cursor"] = cursor
			}
			out := structured(t, callTool(t, s, "list_jobs", args))
			for _, it := range items(out, "items") {
				ids = append(ids, int64(it.(map[string]any)["id"].(float64)))
			}
			next, _ = out["next_cursor"].(string)
			return ids, next
		}),
		"Jobs page": pages(func(cursor string) (ids []int64, next string) {
			var out api.JobList
			decodeEndpoint(t, request("/api/ui/jobs?window=24h&limit=2&cursor="+cursor), &out)
			for _, j := range out.Items {
				ids = append(ids, j.ID)
			}
			return ids, out.NextCursor
		}),
	} {
		if n := len(ids); n < 3 || ids[n-1] != 90001 || slices.Index(ids, 90001) != n-1 {
			t.Errorf("%s: jobs %v, want 90001 once, last", name, ids)
		}
	}
}
