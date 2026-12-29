package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// Not to keep: it always fails, so that CI prints the sizes for #944. It adds
// the labels to the rows list_jobs gives today and goes with the change.
func TestMCPListJobsMeasureLabels(t *testing.T) {
	for _, c := range []struct {
		name, char string
		count      int
		finished   bool
	}{
		{"waiting, 3 usual labels", "", 3, false},
		{"finished, 3 usual labels", "", 3, true},
		{"waiting, 4 labels of 128 bytes", "a", 4, false},
		{"waiting, 32 labels of 128 bytes", "a", 32, false},
		{"waiting, 32 labels of 128 bytes, escaped", "<", 32, false},
	} {
		s := jobTestServer(t, false)
		now := s.Now().UTC().Truncate(time.Second)
		long := func(p string) string {
			if c.char == "" {
				return p
			}
			return p + strings.Repeat(c.char, mcp.MaxText-len(p))
		}
		labels := []any{"self-hosted", "linux", "size-m"}
		if c.char != "" {
			labels = nil
			for i := range c.count {
				labels = append(labels, long(fmt.Sprintf("label-%02d-", i)))
			}
		}
		jobs := make([]github.Job, 100)
		for i := range jobs {
			created := now.Add(-time.Duration(i+1) * time.Minute)
			started, done := created.Add(20*time.Second), created.Add(50*time.Second)
			jobs[i] = github.Job{ID: int64(9000000000 + i), Name: long("test (linux)"), Workflow: long("CI"), Branch: long("fix-the-build"), Created: created, Status: "queued"}
			if c.finished {
				jobs[i].Status, jobs[i].Conclusion, jobs[i].Started, jobs[i].Completed, jobs[i].RunnerName = "completed", "success", &started, &done, "build-1-runner-1"
			}
		}
		run := github.Run{ID: 8000000000, Name: "CI", Event: "push", Created: now.Add(-3 * time.Hour), Updated: now, Status: "in_progress", Attempt: 1}
		seedRun(t, s, "acme/web", run, jobs...)
		var rows []any
		var res map[string]any
		for cursor := ""; ; {
			args := map[string]any{"limit": 100}
			if cursor != "" {
				args["cursor"] = cursor
			}
			res = callTool(t, s, "list_jobs", args)
			sc := structured(t, res)
			rows = append(rows, items(sc, "items")...)
			if cursor, _ = sc["next_cursor"].(string); cursor == "" {
				break
			}
		}
		size := func(rows []any, with bool) int {
			list := []any{}
			for _, r := range rows {
				row := maps.Clone(r.(map[string]any))
				if with {
					row["labels"] = labels
				}
				list = append(list, row)
			}
			sc := maps.Clone(res["structuredContent"].(map[string]any))
			sc["items"], sc["next_cursor"] = list, strings.Repeat("A", 22)
			text, _ := json.Marshal(sc)
			out := maps.Clone(res)
			out["structuredContent"], out["content"] = sc, []any{map[string]any{"type": "text", "text": string(text)}}
			raw, _ := json.Marshal(out)
			return len(raw)
		}
		for _, with := range []bool{false, true} {
			fit := 0
			for fit < len(rows) && size(rows[:fit+1], with) <= mcp.MaxResult {
				fit++
			}
			t.Errorf("MEASURE %s, with labels %v: no job %d bytes, 1 job %d, %d jobs %d; %d fit in %d",
				c.name, with, size(nil, with), size(rows[:1], with), len(rows), size(rows, with), fit, mcp.MaxResult)
		}
	}
}
