package server

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// seedWaiting stores jobs that wait, one a minute, the first the newest.
func seedWaiting(t *testing.T, s *Server, first int64, jobs ...github.Job) {
	t.Helper()
	now := s.Now().UTC().Truncate(time.Second)
	run := github.Run{ID: first, Name: "CI", Event: "push", Created: now.Add(-3 * time.Hour), Updated: now, Status: "queued", Attempt: 1}
	for i := range jobs {
		jobs[i].ID, jobs[i].Created = first+int64(i), now.Add(-time.Duration(i+1)*time.Minute)
		if jobs[i].Status == "" {
			jobs[i].Status = "queued"
		}
		if jobs[i].Name == "" {
			jobs[i].Name = "test"
		}
	}
	seedRun(t, s, "acme/web", run, jobs...)
}

func listedJobs(t *testing.T, s *Server) map[int64]map[string]any {
	t.Helper()
	out := map[int64]map[string]any{}
	for _, it := range items(structured(t, callTool(t, s, "list_jobs", map[string]any{"window": "24h", "limit": 100})), "items") {
		row := it.(map[string]any)
		out[int64(row["id"].(float64))] = row
	}
	return out
}

func labelNames(n int) (out []string) {
	for i := range n {
		out = append(out, fmt.Sprintf("label-%02d", i))
	}
	return out
}

// list_jobs says which labels a job that has not started asks for (#944):
// as get_job gives them, [] for none, and no field when they are not known.
func TestMCPListJobsLabels(t *testing.T) {
	s := jobTestServer(t, false)
	// GitHub's own answers: a list, an empty one, and no list at all.
	fromGitHub := func(labels string) (j github.Job) {
		if err := json.Unmarshal([]byte(`{`+labels+`}`), &j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	full := labelNames(mcpMaxLabels)
	seedWaiting(t, s, 100,
		fromGitHub(`"labels":["self-hosted","linux","size-m"]`),
		fromGitHub(`"labels":[]`), // names only a runner group
		fromGitHub(`"labels":null`),
		fromGitHub(``),
		github.Job{Labels: full},
		github.Job{Labels: labelNames(mcpMaxLabels + 3)},
		github.Job{Labels: []string{"linux", "linux", "x64"}},       // a repeated label is not a missing one
		github.Job{Labels: []string{"linux", "\u200b"}},             // nothing of it can be shown
		github.Job{Labels: []string{"\u200b"}},                      // must not read as "none"
		github.Job{Labels: []string{"macOS"}, Status: "waiting"},    // held for an approval
		github.Job{Labels: []string{"windows"}, Status: "pending"},  // held by its concurrency group
		github.Job{Labels: []string{"linux", " 192.0.2.9 ", "arm"}}, // cleaned as in get_job
		github.Job{Labels: []string{"linux", "linux\u200b"}},        // one label once cleaned: none is missing
		github.Job{Labels: append(labelNames(mcpMaxLabels+1), "label-00\u200b")},
		github.Job{Labels: []string{"linux", "\u200b", "\u200b\u200b"}},
	)
	now := s.Now().UTC().Truncate(time.Second)
	start, done := now.Add(-time.Hour), now.Add(-30*time.Minute)
	seedRun(t, s, "acme/web", github.Run{ID: 200, Name: "CI", Event: "push", Created: start, Updated: done, Status: "in_progress", Attempt: 1},
		github.Job{ID: 200, Name: "running", RunnerName: "runner-1", Created: start, Started: &start, Status: "in_progress", Labels: []string{"linux"}},
		github.Job{ID: 201, Name: "done", RunnerName: "runner-1", Created: start, Started: &start, Completed: &done, Status: "completed", Conclusion: "success", Labels: []string{"linux"}},
		github.Job{ID: 202, Name: "cancelled", Created: start, Completed: &done, Status: "completed", Conclusion: "cancelled", Labels: []string{"linux"}})

	anys := func(in ...string) []any {
		out := make([]any, len(in))
		for i, l := range in {
			out[i] = l
		}
		return out
	}
	rows := listedJobs(t, s)
	for id, c := range map[int64]struct {
		labels any // nil: the field is absent
		more   any
	}{
		100: {labels: anys("self-hosted", "linux", "size-m")},
		101: {labels: anys()},
		102: {},
		103: {},
		104: {labels: anys(full...)},
		105: {labels: anys(full...), more: 3.0},
		106: {labels: anys("linux", "x64")},
		107: {labels: anys("linux"), more: 1.0},
		108: {more: 1.0},
		109: {labels: anys("macOS")},
		110: {labels: anys("windows")},
		111: {labels: anys("linux", "[ip]", "arm")},
		112: {labels: anys("linux")},
		113: {labels: anys(full...), more: 1.0},
		114: {labels: anys("linux"), more: 2.0},
		200: {},
		201: {},
		202: {},
	} {
		row := rows[id]
		if row == nil {
			t.Errorf("job %d not listed", id)
			continue
		}
		got, has := row["labels"]
		if has != (c.labels != nil) || !reflect.DeepEqual(got, c.labels) || !reflect.DeepEqual(row["more_labels"], c.more) {
			t.Errorf("job %d: labels %v (present %v), more_labels %v; want %v, %v", id, got, has, row["more_labels"], c.labels, c.more)
		}
		// get_job has the labels beside its row, never in it, and the same ones.
		detail := structured(t, callTool(t, s, "get_job", map[string]any{"job_id": id}))
		if inner := detail["job"].(map[string]any); inner["labels"] != nil || inner["more_labels"] != nil {
			t.Errorf("get_job %d repeats the labels in job: %v", id, inner)
		}
		if want, _ := detail["labels"].([]any); has && len(got.([]any))+len(want) > 0 && !reflect.DeepEqual(got, any(want)) {
			t.Errorf("job %d: list_jobs %v, get_job %v", id, got, want)
		}
	}
}

// A job that GitHub has not taken up yet can be asked for by its status.
func TestMCPListJobsRequested(t *testing.T) {
	s := jobTestServer(t, false)
	seedWaiting(t, s, 100, github.Job{Status: "requested"}, github.Job{Status: "pending"})
	rows := items(structured(t, callTool(t, s, "list_jobs", map[string]any{"status": "requested"})), "items")
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != float64(100) {
		t.Errorf("%v, want only job 100", rows)
	}
}

// An answer of GitHub without a labels field says nothing: it never replaces
// what an earlier one said, and a later one with the field always counts.
func TestMCPListJobsLabelsAfterLaterRead(t *testing.T) {
	s := jobTestServer(t, false)
	for i, c := range []struct {
		name  string
		reads [][]string // nil: no labels field
		want  any        // nil: the field is absent
	}{
		{"labels, then no field", [][]string{{"linux", "x64"}, nil}, []any{"linux", "x64"}},
		{"none, then no field", [][]string{{}, nil}, []any{}},
		{"no field, then labels", [][]string{nil, {"linux", "x64"}}, []any{"linux", "x64"}},
		{"no field, then none", [][]string{nil, {}}, []any{}},
		{"no field twice", [][]string{nil, nil}, nil},
	} {
		id := int64(100 * (i + 1))
		for _, labels := range c.reads {
			seedWaiting(t, s, id, github.Job{Labels: labels})
		}
		row := listedJobs(t, s)[id]
		if row == nil {
			t.Fatalf("%s: job not listed", c.name)
		}
		if got, has := row["labels"]; has != (c.want != nil) || !reflect.DeepEqual(got, c.want) || row["more_labels"] != nil {
			t.Errorf("%s: labels %v (present %v), more_labels %v; want %v", c.name, got, has, row["more_labels"], c.want)
		}
	}
}

// Anyone who can push a workflow can queue jobs with long labels. A full page
// of them stays within MaxResult, no job is lost and no list is shortened.
func TestMCPListJobsLongLabelsFitCap(t *testing.T) {
	for _, c := range []struct {
		name  string
		char  string
		count int
		jobs  int
	}{
		{"two short labels", "", 2, 100},
		{"four full labels", "a", 4, 100},
		{"every label full", "a", mcpMaxLabels, 100},
		// "<" is escaped in JSON, and again in the text copy: one job must
		// still fit. Each fills a page, and a token has mcp.CallBurst calls at once.
		{"every label escaped", "<", mcpMaxLabels, 10},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := jobTestServer(t, false)
			long := func(p string) string {
				if c.char == "" {
					return p
				}
				return p + strings.Repeat(c.char, mcp.MaxText-len(p))
			}
			jobs := make([]github.Job, c.jobs)
			for i := range jobs {
				jobs[i].Name, jobs[i].Workflow, jobs[i].Branch = long("job"), long("CI"), long("main")
				for l := range c.count {
					jobs[i].Labels = append(jobs[i].Labels, long(fmt.Sprintf("label-%02d-", l)))
				}
			}
			seedWaiting(t, s, 1000, jobs...)
			seen, cursor, pages, largest := map[float64]bool{}, "", 0, 0
			for {
				args := map[string]any{"limit": 100, "status": "queued"}
				if cursor != "" {
					args["cursor"] = cursor
				}
				res := callTool(t, s, "list_jobs", args)
				sc := structured(t, res)
				raw, _ := json.Marshal(res) // the whole tool result, text copy included
				if len(raw) > mcp.MaxResult {
					t.Fatalf("page %d: %d bytes", pages, len(raw))
				}
				pages, largest = pages+1, max(largest, len(raw))
				for _, it := range items(sc, "items") {
					row := it.(map[string]any)
					if seen[row["id"].(float64)] {
						t.Fatalf("job %v repeated", row["id"])
					}
					seen[row["id"].(float64)] = true
					if n := len(items(row, "labels")); n != c.count || row["more_labels"] != nil {
						t.Fatalf("job %v: %d labels, more_labels %v; want all %d", row["id"], n, row["more_labels"], c.count)
					}
				}
				if cursor, _ = sc["next_cursor"].(string); cursor == "" {
					break
				}
			}
			if len(seen) != len(jobs) {
				t.Fatalf("paged through %d of %d jobs", len(seen), len(jobs))
			}
			t.Logf("%d pages, the largest %d of %d bytes", pages, largest, mcp.MaxResult)
		})
	}
}
