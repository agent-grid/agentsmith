package cloud

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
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
	s.Config.TXBudgetBytes = 31 * 24 * 10240
	// Dashboard pool gets 4096 bytes/hour. Even extreme in-flight debt
	// cannot make recovery take longer than a minute plus a refill.
	if !s.accountTX(now, 4095) || s.accountTX(now, 2) || s.accountTX(now, 0) || !s.accountTX(now.Add(time.Hour), 1) {
		t.Fatal("wrong burst accounting")
	}
	if s.accountTX(now.Add(time.Hour), 1<<50) || !s.accountTX(now.Add(time.Hour+61*time.Second), 0) {
		t.Fatal("aggregate debt unbounded")
	}
}

func TestCapacityTXConcurrentDebt(t *testing.T) {
	s := testServer(t)
	now := s.Now()
	s.Now = func() time.Time { return now }
	s.Config.TXBudgetBytes = 31 * 24 * 102400
	for class := range txClasses {
		var pending []transfer
		for range 6 {
			tr, ok := s.beginTX(now, class, "one", "first")
			if !ok {
				t.Fatal("premature rejection")
			}
			pending = append(pending, tr)
		}
		for _, tr := range pending {
			s.finishTX(tr, 1<<50)
		}
		if s.pressure.tx[class].shared.available < s.txBurst(class)*0.75 {
			t.Fatal("one actor spent another's allowance")
		}
		if _, ok := s.beginTX(now, class, "two", "first"); ok {
			t.Fatal("changed source bypassed account debt")
		}
		if _, ok := s.beginTX(now, class, "one", "second"); ok {
			t.Fatal("changed account bypassed source debt")
		}
		if _, ok := s.beginTX(now, class, "two", "second"); !ok {
			t.Fatal("unrelated account blocked")
		}
		if _, ok := s.beginTX(now.Add(2*time.Hour), class, "one", "first"); !ok {
			t.Fatal("actor never recovered")
		}
	}
}

func TestCapacityTXPoolRecovery(t *testing.T) {
	s := testServer(t)
	now := s.Now()
	s.Now = func() time.Time { return now }
	s.Config.TXBudgetBytes = 31 * 24 * 102400
	var pending []transfer
	for i := range 5 {
		tr, ok := s.beginTX(now, txDashboard, strconv.Itoa(i), strconv.Itoa(i))
		if !ok {
			t.Fatal("failed to reserve response headers")
		}
		pending = append(pending, tr)
	}
	for _, tr := range pending {
		s.finishTX(tr, 1<<40)
	}
	if _, ok := s.beginTX(now, txDashboard, "new", "new"); ok || s.accountTX(now, 0) {
		t.Fatal("aggregate pressure did not pause new requests and polling")
	}
	for _, class := range []txClass{txRemoval, txHeartbeat, txPublic} {
		if _, ok := s.beginTX(now, class, "new", "new"); !ok {
			t.Fatal("dashboard traffic consumed another pool")
		}
	}
	now = now.Add(61 * time.Second)
	if _, ok := s.beginTX(now, txDashboard, "new", "new"); !ok {
		t.Fatal("aggregate pressure did not recover")
	}
}

func TestCapacityTXBounded(t *testing.T) {
	s := testServer(t)
	now := s.Now()
	s.Now = func() time.Time { return now }
	s.Config.TXBudgetBytes = 31 * 24 * 1_000_000_000
	for i := range txKeys {
		tr, ok := s.beginTX(now, txPublic, strconv.Itoa(i), "")
		if !ok {
			t.Fatal("premature saturation")
		}
		s.finishTX(tr, 0)
	}
	if _, ok := s.beginTX(now, txPublic, "new", ""); ok {
		t.Fatal("unbounded source map")
	}
	pending, ok := s.beginTX(now, txPublic, "0", "")
	if !ok {
		t.Fatal("existing source evicted")
	}
	if _, ok := s.beginTX(now, txDashboard, "new", "account"); !ok {
		t.Fatal("anonymous churn blocked accounts")
	}
	now = now.Add(time.Minute)
	if _, ok := s.beginTX(now, txPublic, "new", ""); !ok || len(s.pressure.tx[txPublic].actors) != 2 {
		t.Fatal("idle sources not reclaimed or in-flight key evicted")
	}
	s.finishTX(pending, 1<<50)
	if _, ok := s.beginTX(now, txPublic, "0", ""); ok {
		t.Fatal("lost pending debit during cleanup")
	}
}

func TestCapacityTXIsolation(t *testing.T) {
	f := newDeviceFixture(t)
	_, _, other := f.owner()
	// Each actor can spend 1024 bytes on ordinary dashboard traffic.
	f.s.Config.TXBudgetBytes = 31 * 24 * 10240
	get := func(source, session string, want int) {
		t.Helper()
		r := httptest.NewRequest("GET", f.s.Config.Origin+"/api/plan", nil)
		r.RemoteAddr = source
		if session != "" {
			r.AddCookie(&http.Cookie{Name: authCookie, Value: session})
		}
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != want || want == 503 && (w.Header().Get("Retry-After") != "30" || !strings.Contains(w.Body.String(), "capacity")) {
			t.Fatalf("unexpected transfer decision %d, want %d", w.Code, want)
		}
	}
	get("one", f.cookie, 200)
	get("one", f.cookie, 200)
	get("one", other, 503)
	// A fresh session from another source still charges the same account.
	second := secret()
	f.exec("INSERT INTO sessions(id,user_id,token_hash,created_at,expires_at,authenticated_at) VALUES(?,?,?,?,?,?)",
		randomID(), f.uid, digest(second), f.now.Unix(), f.now.Unix()+86400, f.now.Unix())
	get("two", second, 503)
	get("two", other, 200)
	get("three", "", 401)
	get("three", secret(), 503)
	get("three", other, 200)
	f.now = f.now.Add(time.Hour)
	get("one", f.cookie, 200)
}

func TestCapacityTXHeartbeat(t *testing.T) {
	f := newDeviceFixture(t)
	device := f.pair("personal")
	another := f.pair("personal")
	f.s.Config.TXBudgetBytes = 31 * 24 * 8192
	report := api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}
	// Invalid bearers can spend only anonymous capacity.
	f.post(deviceBeatPath, secret(), report, 401, nil)
	f.post(deviceBeatPath, secret(), report, 503, nil)
	f.check(f.request("GET", "/api/plan", f.cookie, nil), 200, nil)
	f.check(f.request("GET", "/api/plan", f.cookie, nil), 200, nil)
	f.check(f.request("GET", "/api/plan", f.cookie, nil), 503, nil)
	f.post(deviceBeatPath, device.Token, report, 200, nil)
	r := httptest.NewRequest("POST", f.s.Config.Origin+deviceBeatPath, strings.NewReader("{}"))
	r.RemoteAddr = "another"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+another.Token)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	f.check(w, 503, nil)
	f.check(f.request("DELETE", f.ws("/devices/"+device.DeviceID), f.cookie, nil), 200, nil)
	f.now = f.now.Add(time.Minute)
	report.SentAt = f.now.Unix()
	f.post(deviceBeatPath, another.Token, report, 200, nil)
}

func TestCapacityOwnerCanDelete(t *testing.T) {
	f := setupOIDC(t)
	session := f.login()
	f.s.pressure.storageFull.Store(true)
	f.s.Config.TXBudgetBytes = 31 * 24 * 102400
	f.s.accountTX(f.now, 1<<30)
	f.request(503, "GET", "/api/plan", "", session)
	f.request(200, "GET", "/api/workspaces", "", session)
	var wid string
	if err := f.s.DB.QueryRow("SELECT id FROM workspaces LIMIT 1").Scan(&wid); err != nil {
		t.Fatal("workspace missing")
	}
	f.request(200, "GET", "/api/workspaces/"+wid+"/devices", "", session)
	f.request(200, "DELETE", "/api/account", f.deletion(session), session)
	f.request(401, "GET", "/api/account", "", session)
}

func TestCapacityTXProtected(t *testing.T) {
	f := setupAuth(t)
	session := f.authorize("github", "login", nil)
	codes := f.request(200, "POST", "/api/recovery/codes", "{}", session)
	var result struct{ Codes []string }
	if json.Unmarshal(codes.Body.Bytes(), &result) != nil || len(result.Codes) == 0 {
		t.Fatal("no recovery code")
	}
	f.s.Config.TXBudgetBytes = 31 * 24
	f.s.pressure.storageFull.Store(true)
	f.request(401, "GET", "/api/account", "")
	f.request(503, "GET", "/", "")
	f.request(200, "GET", "/api/account", "", session)
	f.request(503, "GET", "/api/account", "", session)
	body := authTestJSON(t, map[string]string{"code": result.Codes[0]})
	next := authTestCookie(t, f.request(200, "POST", "/api/recovery", body), authCookie)
	f.request(200, "POST", "/api/logout", "{}", next)
	if !f.s.accountTX(f.now, 0) {
		t.Fatal("protected or public traffic drained dashboard")
	}

	gh := newGHFixture(t)
	gh.connect(gh.owner, ghCallback, "connected")
	gh.s.Config.TXBudgetBytes = 31 * 24
	gh.s.pressure.storageFull.Store(true)
	gh.s.accountTX(gh.now, 100)
	payload := `{"action":"deleted","installation":{"id":42,"app_id":123}}`
	gh.hook("installation", "invalid", payload, true)
	gh.hook("installation", "signed", payload, false)
	var links int
	if err := gh.s.DB.QueryRow("SELECT count(*) FROM gh_links").Scan(&links); err != nil || links != 0 {
		t.Fatal("signed installation removal failed under pressure")
	}
}
