package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestRunsSplitsFullTenthPage(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	full := start.Format(time.RFC3339) + ".." + end.Format(time.RFC3339)
	var splits atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		created := q.Get("created")
		var runs []Run
		if created == full {
			page, _ := strconv.Atoi(q.Get("page"))
			page = max(1, page)
			if page < 10 {
				q.Set("page", strconv.Itoa(page+1))
				w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, testutil.FakeURL(r), r.URL.Path, q.Encode()))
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
	listing := NewRunListing(start, end)
	var count int
	for len(listing.Slices) > 0 {
		runs, err := client.RunPage(t.Context(), "acme/web", &listing)
		if err != nil {
			t.Fatal(err)
		}
		count += len(runs)
	}
	if count != 1002 || splits.Load() != 2 || listing.Truncated {
		t.Fatalf("persisted %d runs across %d splits, truncation %v", count, splits.Load(), listing.Truncated)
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
		{"headerless 429", HTTPError{Status: 429}, time.Minute},
		{"body rate limit", HTTPError{Status: 403, RateLimitedBody: true, Remaining: &remaining}, time.Minute},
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

func TestFullLeafAndIncompletePagination(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var response any
		switch {
		case strings.HasSuffix(r.URL.Path, "/jobs"):
			response = map[string]any{"total_count": 2, "jobs": []Job{{ID: 1}}}
		case strings.HasSuffix(r.URL.Path, "/runners"):
			response = map[string]any{"total_count": 2, "runners": []Runner{{ID: 1}, {ID: 1}}}
		default:
			response = map[string]any{"total_count": 1200, "workflow_runs": make([]Run, 100)}
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	defer fake.Close()
	client, err := New(fake.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	listing := NewRunListing(start, start.Add(5*time.Minute))
	page, err := client.RunPage(t.Context(), "acme/web", &listing)
	if err != nil || len(page) != 100 || len(listing.Slices) != 0 || !listing.Truncated {
		t.Fatalf("full leaf stored %d rows, listing %+v, error %v", len(page), listing, err)
	}
	if _, err := client.Jobs(t.Context(), "acme/web", 1, true); err != ErrPagination {
		t.Fatalf("missing jobs page got %v", err)
	}
	if _, err := client.Runners(t.Context(), "acme/web"); err != ErrPagination {
		t.Fatalf("duplicate runners got %v", err)
	}
}

func TestRateLimitBodyReadIsBounded(t *testing.T) {
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(strings.Repeat("x", 4096) + " rate limit"))
	}))
	defer fake.Close()
	client, err := New(fake.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Repo(t.Context(), "acme/web")
	failure, ok := err.(*HTTPError)
	if !ok || failure.RateLimitedBody {
		t.Fatal("body beyond the first 4 KiB changed classification")
	}
}

// The hooks get the path below the API base, also on a server whose API has a
// path of its own, and what GitHub calls the counter.
func TestRateNamesItsRequest(t *testing.T) {
	// Not testutil.NewServer: one base has no path. This fake neither counts nor
	// judges what it is asked.
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Resource", "core")
		_, _ = w.Write([]byte(`{"id":1,"login":"octocat"}`))
	}))
	defer fake.Close()
	for _, base := range []string{fake.URL, fake.URL + "/api/v3"} {
		client, err := New(base, "asa_TESTTOKEN", "test")
		if err != nil {
			t.Fatal(err)
		}
		var before string
		var after Rate
		client.BeforeRequest = func(_ context.Context, path string) error { before = path; return nil }
		client.AfterResponse = func(_ context.Context, rate Rate, _ *HTTPError) error { after = rate; return nil }
		if _, err := client.User(t.Context()); err != nil {
			t.Fatal(err)
		}
		if before != "/user" || after.Path != "/user" || after.Resource != "core" {
			t.Errorf("%s: before %q, after %+v", base, before, after)
		}
	}
}
