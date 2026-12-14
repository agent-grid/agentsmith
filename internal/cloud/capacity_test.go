package cloud

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCapacityStorage(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	baseline, err := dataBytes(ctx, s.Config.DataDir)
	if err != nil {
		t.Fatal("storage check")
	}
	s.Config.StorageBudgetBytes = 2 * baseline
	if s.measureStorage(ctx) {
		t.Fatal("initial snapshot")
	}
	// An offline backup left on this volume also consumes room.
	archive := filepath.Join(s.Config.DataDir, "archive")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal("create fixture")
	}
	if f.Truncate(baseline) != nil || f.Close() != nil {
		t.Fatal("size fixture")
	}
	if !s.measureStorage(ctx) {
		t.Fatal("archive not counted")
	}
	if checkOfflineBudget(16<<20, s.Config.DataDir, archive) != errOfflineCapacity || checkOfflineBudget((16<<20)+10*baseline, s.Config.DataDir, archive) != nil {
		t.Fatal("wrong maintenance reserve")
	}
	h := s.Handler()
	check := func(method, path string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, s.Config.Origin+path, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", s.Config.Origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("status %d, expected %d", w.Code, want)
		}
		if want == 503 && (w.Header().Get("Retry-After") != "30" || !strings.Contains(w.Body.String(), "capacity")) {
			t.Fatal("missing backpressure")
		}
	}
	check("POST", "/report/v1/start", 503)
	check("POST", "/report/v1/heartbeat", 503)
	check("POST", "/api/workspaces", 503)
	check("GET", "/readyz", 204)
	check("POST", "/connect/github/webhook", 401)
	if err := os.Remove(archive); err != nil || s.measureStorage(ctx) {
		t.Fatal("capacity did not recover")
	}
	check("POST", "/api/workspaces", 400)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if !s.measureStorage(cancelled) {
		t.Fatal("failed measurement allowed new writes")
	}
}

func TestCapacityTX(t *testing.T) {
	s := testServer(t)
	now := s.Now()
	s.Config.TXBudgetBytes = 31 * 24 * 4096
	if !s.accountTX(now, 4095) || s.accountTX(now, 2) || s.accountTX(now, 0) || !s.accountTX(now.Add(time.Hour), 1) {
		t.Fatal("wrong burst accounting")
	}
	if s.accountTX(now.Add(time.Hour), 8192) {
		t.Fatal("unexpected burst")
	}
	s.Now = func() time.Time { return now.Add(time.Hour) }
	for _, test := range []struct {
		method, path string
		blocked      bool
	}{
		{"GET", "/api/workspaces/example/export", true},
		{"POST", "/report/v1/start", true},
		{"DELETE", "/api/account", false},
		{"DELETE", "/api/workspaces/example/devices/id", false},
		{"POST", "/api/logout", false},
		{"GET", "/auth/agentgrid/start", false},
		{"POST", "/connect/github/webhook", false},
	} {
		r := httptest.NewRequest(test.method, s.Config.Origin+test.path, nil)
		if s.overloaded(r) != test.blocked {
			t.Errorf("wrong decision for %s", test.path)
		}
	}
}

func TestCapacityOwnerCanDelete(t *testing.T) {
	f := setupOIDC(t)
	session := f.login()
	f.s.pressure.storageFull.Store(true)
	f.s.Config.TXBudgetBytes = 31 * 24
	f.s.accountTX(f.now, 100)
	f.request(http.StatusOK, "GET", "/api/workspaces", "", session)
	f.request(http.StatusServiceUnavailable, "GET", "/", "")
	var wid string
	if err := f.s.DB.QueryRow("SELECT id FROM workspaces LIMIT 1").Scan(&wid); err != nil {
		t.Fatal("workspace missing")
	}
	f.request(http.StatusOK, "GET", "/api/workspaces/"+wid+"/devices", "", session)
	f.request(http.StatusOK, "DELETE", "/api/account", "{}", session)
	f.request(http.StatusUnauthorized, "GET", "/api/account", "", session)
}
