package github

import (
	"io"
	"net/http"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Silence is nil, never no, and a 304 repeats what was said: a cached answer
// without the field stays nil. A failed read has no answer.
func TestRunsForkPRs(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name, body string
		want       *bool
	}{
		{"yes", `{"run_workflows_from_fork_pull_requests":true}`, &yes},
		{"no", `{"run_workflows_from_fork_pull_requests":false}`, &no},
		{"field missing", `{"send_secrets_to_workflows":false}`, nil},
		{"null", `{"run_workflows_from_fork_pull_requests":null}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var statuses []int
			down := false
			ts := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/acme/web/actions/permissions/fork-pr-workflows-private-repos" {
					t.Errorf("read %s", r.URL.Path)
				}
				status := http.StatusOK
				if down {
					status = http.StatusForbidden
				} else if r.Header.Get("If-None-Match") == `"p1"` {
					status = http.StatusNotModified
				}
				statuses = append(statuses, status)
				w.Header().Set("ETag", `"p1"`)
				w.WriteHeader(status)
				if status == http.StatusOK {
					_, _ = io.WriteString(w, tc.body)
				}
			}))
			defer ts.Close()
			c, err := New(ts.URL, "asa_TESTTOKEN", "test")
			if err != nil {
				t.Fatal(err)
			}
			c.ETags, c.ETagKey = NewETagCache(1<<20), "key"
			for range 2 {
				got, err := c.RunsForkPRs(t.Context(), "acme/web")
				if err != nil || (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
					t.Fatalf("got %v, %v", got, err)
				}
			}
			if len(statuses) != 2 || statuses[1] != http.StatusNotModified {
				t.Errorf("statuses %v: the second read was not conditional", statuses)
			}
			down = true
			if got, err := c.RunsForkPRs(t.Context(), "acme/web"); err == nil || got != nil {
				t.Errorf("a failed read gave %v, %v", got, err)
			}
		})
	}
	c, err := New("", "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.RunsForkPRs(t.Context(), "acme"); err == nil {
		t.Error("read a repository without a name")
	}
}
