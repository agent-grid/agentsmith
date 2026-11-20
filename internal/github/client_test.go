package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunsSplitsFullTenthPage(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	full := start.Format(time.RFC3339) + ".." + end.Format(time.RFC3339)
	var splits atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		created := q.Get("created")
		var runs []Run
		if created == full {
			page, _ := strconv.Atoi(q.Get("page"))
			page = max(1, page)
			if page < 10 {
				q.Set("page", strconv.Itoa(page+1))
				w.Header().Set("Link", fmt.Sprintf(`<%s?%s>; rel="next"`, r.URL.Path, q.Encode()))
			}
			runs = make([]Run, 100)
		} else {
			n := splits.Add(1)
			parts := strings.Split(created, "..")
			if len(parts) != 2 || parts[0] == parts[1] {
				t.Errorf("invalid split range %q", created)
			}
			runs = []Run{{ID: int64(n)}}
		}
		w.Header().Set("X-RateLimit-Remaining", "7")
		if err := json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs}); err != nil {
			t.Error(err)
		}
	}))
	defer fake.Close()
	client, err := New(fake.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := client.Runs(t.Context(), "acme/web", start, end)
	if err != nil || len(runs) != 2 || runs[0].ID == runs[1].ID || splits.Load() != 2 {
		t.Fatalf("split result count %d, splits %d, error %v", len(runs), splits.Load(), err)
	}
	if client.Remaining == nil || *client.Remaining != 7 {
		t.Fatal("missing remaining budget")
	}
}

func TestRetryAt(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	zero, remaining := 0, 100
	for _, tc := range []struct {
		name  string
		err   HTTPError
		delay time.Duration
	}{
		{"permission", HTTPError{Status: 403, Remaining: &remaining, Reset: now.Add(time.Hour)}, 0},
		{"primary", HTTPError{Status: 403, Remaining: &zero, Reset: now.Add(time.Hour)}, time.Hour},
		{"retry seconds", HTTPError{Status: 429, RetryAfter: "75"}, 75 * time.Second},
		{"retry date", HTTPError{Status: 403, RetryAfter: now.Add(3 * time.Minute).Format(http.TimeFormat)}, 3 * time.Minute},
		{"missing reset", HTTPError{Status: 429, Remaining: &zero}, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retry, ok := tc.err.RetryAt(now)
			if ok != (tc.delay != 0) || (ok && !retry.Equal(now.Add(tc.delay))) {
				t.Fatalf("retry %v, throttled %v", retry, ok)
			}
		})
	}
}
