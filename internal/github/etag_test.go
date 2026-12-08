package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestETagCacheBoundedLRU(t *testing.T) {
	c := NewETagCache(10)
	c.put(etagEntry{key: "a", etag: "1", body: []byte("1234")})
	c.put(etagEntry{key: "b", etag: "1", body: []byte("1234")})
	c.get("a") // b is now the least recently used
	c.put(etagEntry{key: "c", etag: "1", body: []byte("1234")})
	if _, ok := c.get("b"); ok || c.Len() != 2 {
		t.Fatalf("kept %d entries, b evicted: %v", c.Len(), !ok)
	}
	c.put(etagEntry{key: "big", etag: "1", body: make([]byte, 11)})
	if _, ok := c.get("big"); ok {
		t.Fatal("cached a body over the bound")
	}
}

// A 304 on a listing page reuses its cached body and next link.
func TestRunPage304KeepsPagination(t *testing.T) {
	var ts *httptest.Server
	statuses := []int{}
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"p1"` {
			statuses = append(statuses, 304)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		statuses = append(statuses, 200)
		w.Header().Set("ETag", `"p1"`)
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/web/actions/runs?page=2>; rel="next"`, ts.URL))
		fmt.Fprint(w, `{"total_count":2,"workflow_runs":[{"id":1}]}`)
	}))
	defer ts.Close()
	c, err := New(ts.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	c.ETags, c.ETagKey = NewETagCache(1<<20), "key"
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	for range 2 {
		listing := NewRunListing(now.Add(-time.Hour), now)
		runs, err := c.RunPage(t.Context(), "acme/web", &listing)
		if err != nil || len(runs) != 1 || runs[0].ID != 1 || len(listing.Slices) != 1 || listing.Slices[0].Next == "" {
			t.Fatalf("runs %+v, listing %+v, error %v", runs, listing, err)
		}
	}
	if len(statuses) != 2 || statuses[1] != 304 {
		t.Fatalf("statuses %v", statuses)
	}
}
