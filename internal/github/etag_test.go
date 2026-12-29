package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/testutil"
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
	ts = testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

// A 200 without an ETag, a 404 or a 410 drops the stored entry.
func TestETagEntryDroppedWithoutETagOrOnGone(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusGone} {
		var plain atomic.Bool
		ts := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !plain.Load() {
				w.Header().Set("ETag", `"r1"`)
				fmt.Fprint(w, `{"id":1}`)
				return
			}
			w.WriteHeader(status)
			fmt.Fprint(w, `{"id":1}`)
		}))
		c, err := New(ts.URL, "asa_TESTTOKEN", "test")
		if err != nil {
			t.Fatal(err)
		}
		c.ETags, c.ETagKey = NewETagCache(1<<20), "key"
		if _, err := c.Run(t.Context(), "acme/web", 1); err != nil || c.ETags.Len() != 1 {
			t.Fatalf("not cached: %v", err)
		}
		plain.Store(true)
		_, _ = c.Run(t.Context(), "acme/web", 1)
		if c.ETags.Len() != 0 {
			t.Fatalf("HTTP %d kept the stale entry", status)
		}
		ts.Close()
	}
}

func TestETagCacheClone(t *testing.T) {
	c := NewETagCache(6)
	c.put(etagEntry{key: "a", etag: `"1"`, next: "/2", body: []byte("aa")})
	c.put(etagEntry{key: "b", etag: `"2"`, body: []byte("bb")})
	c.put(etagEntry{key: "c", etag: `"3"`, body: []byte("cc")})
	c.get("a") // b is now the oldest
	clone := c.Clone()
	if e, ok := clone.get("b"); !ok || e.etag != `"2"` || string(e.body) != "bb" {
		t.Fatalf("b in the clone: %+v, %v", e, ok)
	}
	if e, ok := clone.get("a"); !ok || e.etag != `"1"` || e.next != "/2" || string(e.body) != "aa" {
		t.Fatalf("a in the clone: %+v, %v", e, ok)
	}
	c = c.Clone() // b is no longer the oldest in the first clone, but still in c

	// The clone evicts in the order of the original, and counts its bytes.
	c.put(etagEntry{key: "d", body: []byte("dd")})
	for key, want := range map[string]bool{"a": true, "b": false, "c": true, "d": true} {
		if _, ok := c.get(key); ok != want {
			t.Errorf("%s kept: %v, want %v", key, ok, want)
		}
	}

	// Neither changes the other, bodies included.
	e, _ := c.get("a")
	e.body[0] = 'x'
	c.drop("c")
	if e, ok := clone.get("a"); !ok || string(e.body) != "aa" {
		t.Errorf("a in the other cache: %q, %v", e.body, ok)
	}
	if _, ok := clone.get("c"); !ok {
		t.Error("c left the other cache too")
	}
	if _, ok := clone.get("b"); !ok {
		t.Error("b left the other cache too")
	}
}
