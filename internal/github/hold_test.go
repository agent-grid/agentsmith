package github

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

func holdClient(t *testing.T, answer http.HandlerFunc) *Client {
	t.Helper()
	fake := testutil.NewServer(t, answer)
	t.Cleanup(fake.Close)
	c, err := New(fake.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Every state in which a run can still give a job to a runner is asked for, the
// queue first and last, and then what was created since. Again it costs nothing
// while nothing changes; without the cache every list is read anew.
func TestRunsForHold(t *testing.T) {
	from, to := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	var asked []string
	var conditional int
	c := holdClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q.Get("status")+q.Get("created"))
		if r.Header.Get("If-None-Match") != "" {
			conditional++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"1"`)
		runs := []Run{}
		if s := q.Get("status"); s == "waiting" || s == "" {
			runs = append(runs, Run{ID: 1, Status: "waiting"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "workflow_runs": runs})
	})
	want := []string{"waiting", "pending", "requested", "queued", "in_progress", "queued", "2026-01-01T00:00:00Z..2026-01-01T01:00:00Z"}
	c.ETags, c.ETagKey = NewETagCache(1<<20), "test"
	for i, again := range []int{1, 7} { // the queue is asked for twice in the first read
		asked, conditional = nil, 0
		runs, err := c.RunsForHold(t.Context(), "acme/web", from, to)
		if err != nil || len(runs) != 1 || !slices.Equal(asked, want) || conditional != again {
			t.Fatalf("read %d: %+v, %v, asked %q, %d of them conditional", i, runs, err, asked, conditional)
		}
	}
	c.ETags, conditional = nil, 0
	if _, err := c.RunsForHold(t.Context(), "acme/web", from, to); err != nil || conditional != 0 {
		t.Errorf("%v, %d conditional", err, conditional)
	}
}

// The jobs of the attempts before count too, and a list that GitHub does not
// give whole is no list.
func TestEveryJob(t *testing.T) {
	answer := `{"total_count": 1, "jobs": [{"id": 5, "run_attempt": 1}]}`
	c := holdClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/web/actions/runs/7/jobs" || r.URL.Query().Get("filter") != "all" {
			t.Errorf("asked for %s", r.URL)
		}
		_, _ = w.Write([]byte(answer))
	})
	if jobs, err := c.EveryJob(t.Context(), "acme/web", 7); err != nil || len(jobs) != 1 {
		t.Errorf("%+v, %v", jobs, err)
	}
	for _, answer = range []string{`{"jobs": []}`, `{"total_count": 0}`, `{"total_count": 2, "jobs": [{"id": 5}]}`} {
		if jobs, err := c.EveryJob(t.Context(), "acme/web", 7); !errors.Is(err, ErrPagination) {
			t.Errorf("%s: %+v, %v", answer, jobs, err)
		}
	}
}

// GitHub's links to the next page name the repository or the organization by its
// number. That is the same list; any other path is not.
func TestStrictPagesByNumber(t *testing.T) {
	var next string
	c := holdClient(t, func(w http.ResponseWriter, r *http.Request) {
		page := func(id int) map[string]any {
			item := []map[string]any{{"id": id}}
			return map[string]any{"total_count": 2, "runners": item, "workflow_runs": item, "jobs": item}
		}
		if r.URL.Query().Get("page") == "2" {
			_ = json.NewEncoder(w).Encode(page(2))
			return
		}
		q := r.URL.Query()
		q.Set("page", "2")
		w.Header().Set("Link", "<"+testutil.FakeURL(r)+next+"?"+q.Encode()+`>; rel="next"`)
		_ = json.NewEncoder(w).Encode(page(1))
	})
	runners := func() (int, error) { rs, err := c.OrgRunners(t.Context(), "acme"); return len(rs), err }
	jobs := func() (int, error) { js, err := c.EveryJob(t.Context(), "acme/web", 7); return len(js), err }
	for _, x := range []struct {
		next string
		read func() (int, error)
		ok   bool
	}{
		{"/organizations/12/actions/runners", runners, true},
		{"/orgs/acme/actions/runners", runners, true},
		{"/repositories/34/actions/runs/7/jobs", jobs, true},
		{"/organizations/12/actions/runner-groups", runners, false},
		{"/organizations/other/actions/runners", runners, false},
		{"/repositories/12/actions/runners", runners, false},
		{"/repositories/34/actions/runs/8/jobs", jobs, false},
		{"/organizations/34/actions/runs/7/jobs", jobs, false},
		{"/repos/acme/other/actions/runs/7/jobs", jobs, false},
	} {
		next = x.next
		if n, err := x.read(); (err == nil) != x.ok || x.ok && n != 2 || !x.ok && !errors.Is(err, ErrPagination) {
			t.Errorf("next page at %s: %d items, %v", x.next, n, err)
		}
	}
}

// What a hold needs of a runner: which labels GitHub itself gave it, and its
// group. An answer without them says that neither is known.
func TestOrgRunnerLabelsAndGroup(t *testing.T) {
	c := holdClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"total_count": 2, "runners": [
			{"id": 1, "runner_group_id": 7, "labels": [{"name": "Linux", "type": "read-only"}, {"name": "docs", "type": "custom"}]},
			{"id": 2, "labels": [{"name": "docs"}]}]}`))
	})
	rs, err := c.OrgRunners(t.Context(), "acme")
	if err != nil || len(rs) != 2 {
		t.Fatalf("%+v, %v", rs, err)
	}
	if rs[0].GroupID != 7 || rs[0].Labels[0].Type != "read-only" || rs[0].Labels[1].Type != "custom" {
		t.Errorf("%+v", rs[0])
	}
	if rs[1].GroupID != 0 || rs[1].Labels[0].Type != "" {
		t.Errorf("%+v", rs[1])
	}
}
