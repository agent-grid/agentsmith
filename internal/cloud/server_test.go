package cloud

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type offlineTransport struct{}

func (offlineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no external network in cloud fixtures")
}

func testServer(t *testing.T) *Server {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "storage")
	db, err := openControl(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Server{DB: db, Config: Config{Origin: "https://example.com", DataDir: dir, GoogleClientID: "test-google", GitHubClientID: "test-github", AppID: "123", AppSlug: "test-app", AppClientID: "test-app"}, Now: time.Now, Client: &http.Client{Transport: offlineTransport{}}}
}

func TestCloudGatewayBoundary(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	for _, tc := range []struct {
		method, path, origin, typ string
		want                      int
	}{
		{"GET", "/healthz", "", "", 204},
		{"GET", "/readyz", "", "", 204},
		{"GET", "/api/account", "", "", 401},
		{"GET", "/api/ui/settings", "", "", 404},
		{"GET", "/api/ui/api-tokens", "", "", 404},
		{"POST", "/api/ui/api-tokens", s.Config.Origin, "application/json", 404},
		{"PUT", "/api/ui/settings/mcp-operate", s.Config.Origin, "application/json", 404},
		{"POST", "/mcp", s.Config.Origin, "application/json", 404},
		{"GET", "/debug/pprof/", "", "", 404},
		{"GET", "/install.sh", "", "", 404},
		{"GET", "/join/example", "", "", 404},
		{"POST", "/api/agent/v1/enroll", s.Config.Origin, "application/json", 404},
		{"POST", "/api/logout", "", "application/json", 403},
		{"POST", "/api/logout", "https://other.example.com", "application/json", 403},
		{"POST", "/api/logout", s.Config.Origin, "text/plain", 415},
		{"HEAD", "/auth/github/start", "", "", 405},
		{"GET", "/api//account", "", "", 400},
	} {
		req := httptest.NewRequest(tc.method, s.Config.Origin+tc.path, strings.NewReader("{}"))
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Content-Type", tc.typ)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("%s %s got %d want %d and security headers", tc.method, tc.path, w.Code, tc.want)
		}
	}
	req := httptest.NewRequest("GET", "https://other.example.com/api/account", nil)
	req.Header.Set("X-Forwarded-Host", "example.com")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatal("accepted unexpected host")
	}
}

func TestCloudFleetIsolationAndTombstone(t *testing.T) {
	s := testServer(t)
	ctx := t.Context()
	a, b := randomID(), randomID()
	for _, id := range []string{a, b} {
		if _, err := s.DB.Exec("INSERT INTO workspaces(id,name,created_at) VALUES(?,?,?)", id, "example", s.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		seedStoredFleet(t, s, id)
		if err := s.fleet(ctx, id, func(db *sql.DB) error {
			_, err := db.Exec("CREATE TABLE marker(id TEXT NOT NULL)")
			if err != nil {
				return err
			}
			_, err = db.Exec("INSERT INTO marker VALUES(?)", id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.destroyFleet(ctx, b); err == nil {
		t.Fatal("removed live database")
	}
	if _, err := s.DB.Exec("UPDATE workspaces SET deleted_at=? WHERE id=?", s.Now().Unix(), a); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a, randomID(), "../control", strings.ToUpper(a) + "X"} {
		if err := s.fleet(ctx, id, func(*sql.DB) error { t.Fatal("entered unauthorized database"); return nil }); !errors.Is(err, errWorkspace) {
			t.Fatal("accepted invalid workspace")
		}
	}
	if err := s.sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Config.DataDir, "fleets", a+".db")); !os.IsNotExist(err) {
		t.Fatal("deleted workspace still on disk")
	}
	if err := s.fleet(ctx, b, func(db *sql.DB) error {
		var id string
		if err := db.QueryRow("SELECT id FROM marker").Scan(&id); err != nil {
			return err
		}
		if id != b {
			t.Fatal("wrong fleet data")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCloudConcurrentRemoval(t *testing.T) {
	s := testServer(t)
	wid := randomID()
	if _, err := s.DB.Exec("INSERT INTO workspaces(id,name,created_at) VALUES(?,?,?)", wid, "example", s.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.fleet(ctx, wid, func(db *sql.DB) error {
			close(started)
			select {
			case <-release:
				return db.PingContext(ctx)
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("fleet did not open")
	}
	if _, err := s.DB.Exec("DELETE FROM workspaces WHERE id=?", wid); err != nil {
		t.Fatal(err)
	}
	removed := make(chan error, 1)
	go func() { removed <- s.destroyFleet(ctx, wid) }()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if err := s.fleet(ctx, wid, func(*sql.DB) error { return nil }); err == nil {
		t.Fatal("reopened removed database")
	}
}

func TestCloudOriginAndLimits(t *testing.T) {
	for _, bad := range []string{"http://example.com", "https://example.com/", "https://example.com?q", "https://example.com#frag", "https://example.com/other", "https://example.com:", "https://@example.com"} {
		if validOrigin(bad) {
			t.Errorf("unexpectedly accepted %q", bad)
		}
	}
	var l limiter
	r := httptest.NewRequest("POST", "https://example.com/api/recovery", nil)
	now := time.Now()
	for i := 0; i < 30; i++ {
		if l.admit(r.RemoteAddr, r.URL.Path, now, false) != 0 {
			t.Fatal("limited too early")
		}
	}
	r.Header.Set("X-Forwarded-For", "example.com")
	if l.admit(r.RemoteAddr, r.URL.Path, now, false) != time.Minute || l.admit(r.RemoteAddr, r.URL.Path, now.Add(time.Minute), false) != 0 {
		t.Fatal("wrong limit window")
	}
}

func TestCloudExportImportBoundary(t *testing.T) {
	f := newDeviceFixture(t)
	_, viewer, viewerCookie := f.owner()
	f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'viewer')", f.wid, viewer)
	device := f.pair("personal")
	f.post(deviceBeatPath, device.Token, map[string]any{"sent_at": f.now.Unix(), "cpu_pct": 21, "discovery": "unknown"}, 200, nil)
	export := f.ws("/export")
	f.check(f.request("GET", export, viewerCookie, nil), 403, nil)
	owner := f.request("GET", export, f.cookie, nil)
	f.check(owner, 200, nil)
	if owner.Header().Get("Content-Disposition") == "" {
		t.Fatal("missing download disposition")
	}
	for _, value := range []string{device.Token, digest(device.Token), f.cookie, viewer, viewerCookie, digest(f.cookie)} {
		if strings.Contains(owner.Body.String(), value) {
			t.Fatal("credential or membership metadata appeared in export")
		}
	}
	var snapshot historyExport
	if !decodeHistory(owner.Body.Bytes(), &snapshot) || len(snapshot.Devices) != 1 || len(snapshot.Devices[0].Samples) != 1 || snapshot.Devices[0].ID != device.DeviceID {
		t.Fatal("live export not consumable by offline reader")
	}
	f.now = f.now.Add(11 * time.Minute)
	f.check(f.request("GET", export, f.cookie, nil), 403, nil)
	if err := f.s.maintenance(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestCloudRejectsAmbiguousRequestBody(t *testing.T) {
	for _, body := range []string{"{} {}", "{\"extra\":true}", strings.Repeat(" ", 256<<10) + "{}"} {
		req := httptest.NewRequest("POST", "https://example.com/api/logout", strings.NewReader(body))
		w := httptest.NewRecorder()
		if decode(w, req, &struct{}{}) || w.Code != 400 {
			t.Fatal("accepted invalid body")
		}
	}
}

func TestCloudPollIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	items := [][2]string{{"first", "owner"}, {"second", "other"}}
	done := make(chan struct{})
	failure := errors.New("first sync failed")
	err := pollWorkspaces(ctx, items, func(ctx context.Context, wid, uid string) error {
		switch [2]string{wid, uid} {
		case items[0]:
			select {
			case <-done:
				return failure
			case <-ctx.Done():
				return ctx.Err()
			}
		case items[1]:
			close(done)
			return nil
		default:
			t.Error("wrong workspace owner")
			return nil
		}
	})
	if !errors.Is(err, failure) {
		t.Fatal("independent workspace blocked or failure not reported")
	}
}
