package cloud

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestRemovalPairLookup(t *testing.T) {
	for _, pressure := range []string{"storage", "transfer"} {
		t.Run(pressure, func(t *testing.T) {
			f := newDeviceFixture(t)
			proof, start := f.start("ci")
			f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 200, nil)
			req := api.ReportPoll{Code: start.Code}
			var poll api.ReportPollResponse
			f.post(devicePollPath, proof, req, 200, &poll)
			_, pending := f.start("personal")
			other := "/api/workspaces/" + extraWorkspace(f) + "/pair/lookup"
			if pressure == "storage" {
				f.s.pressure.storageFull.Store(true)
			} else {
				f.s.Config.TXBudgetBytes = 31 * 24 * 102400
				f.s.accountTX(f.now, 1<<30)
			}
			lookup := func(code string) *httptest.ResponseRecorder {
				body := authTestJSON(t, api.ReportPoll{Code: code})
				return removalRead(t, f.s, "POST", f.ws("/pair/lookup"), f.cookie, body)
			}
			for _, code := range []string{pending.Code, "unknown"} {
				w := lookup(code)
				if w.Code != 503 || w.Header().Get("Retry-After") != "30" || strings.TrimSpace(w.Body.String()) != `{"error":"capacity"}` {
					t.Fatal("pressure allowed an ordinary preview")
				}
			}
			pressureCount(t, f.s.DB, 1, "SELECT count(*) FROM device_pairs WHERE state='pending' AND workspace_id IS NULL")
			f.check(removalRead(t, f.s, "POST", other, f.cookie, authTestJSON(t, req)), 503, nil)
			var preview map[string]json.RawMessage
			f.check(lookup(start.Code), 200, &preview)
			if len(preview) != 5 || string(preview["approved"]) != "true" || preview["match"] != nil {
				t.Fatal("expected only an approved withdrawal preview")
			}
			pressureCount(t, f.s.DB, 1, "SELECT count(*) FROM device_pairs WHERE ticket_hash=?", digest(poll.Ticket))
			f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(pending), 503, nil)
			f.post(f.ws("/pair/deny"), f.cookie, req, 200, nil)
			f.check(lookup(start.Code), 503, nil)
			pressureCount(t, f.s.DB, 1, "SELECT count(*) FROM device_pairs WHERE state='denied' AND ticket_hash IS NULL")
		})
	}
}

func TestRemovalDisconnectView(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	f.s.Config.TXBudgetBytes = 31 * 24 * 102400
	f.s.accountTX(f.now, 1<<30)
	calls := f.calls
	path := "/api/workspaces/" + f.wid + "/github"
	w := removalRead(t, f.s, "GET", path, f.owner, "")
	var v ghView
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.SelectionVersion == "" ||
		!v.Stale || v.Error != "capacity" || v.Connected || v.LastSync != 0 ||
		v.Repos == nil || len(v.Repos) != 0 || v.Jobs == nil || len(v.Jobs) != 0 {
		t.Fatalf("missing restricted disconnect view, status %d", w.Code)
	}
	f.s.Config.TXBudgetBytes = 0
	f.request(f.owner, "POST", "/repos", ghSelectionBody(v.SelectionVersion), 409)
	f.s.pressure.storageFull.Store(true)
	exhaustPressureTX(f.s, f.now)
	f.request(f.owner, "DELETE", "", "{}", 409)
	f.request(f.owner, "DELETE", "", ghDisconnectBody(v.SelectionVersion), 200)
	if f.calls != calls {
		t.Fatal("disconnect view or version used provider quota")
	}
	f.empty()
	pressureCount(t, f.s.DB, 0, "SELECT count(*) FROM gh_links")
}

func removalRead(t *testing.T, s *Server, method, path, session, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, s.Config.Origin+path, strings.NewReader(body))
	r.Header.Set("Origin", s.Config.Origin)
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: authCookie, Value: session})
	w := httptest.NewRecorder()
	if s.Config.TXBudgetBytes == 0 {
		s.Handler().ServeHTTP(w, r)
		return w
	}
	// Exercise the fallback at the TX boundary with the dashboard depleted.
	class, uid := s.txIdentity(r)
	if class != txDashboard {
		t.Fatal("ordinary reads must start on dashboard capacity")
	}
	if _, ok := s.beginTX(s.Now(), class, "source", uid); ok {
		t.Fatal("dashboard still has capacity")
	}
	serve, tr, ok := s.beginRemovalTX(r, "source", uid)
	if !ok || tr.pool != &s.pressure.tx[txRemoval] || tr.source == nil || tr.account == nil {
		t.Fatal("missing metered removal read")
	}
	serve(w, r)
	s.finishTX(tr, int64(w.Body.Len()))
	return w
}

func TestRemovalReadLimits(t *testing.T) {
	f := newDeviceFixture(t)
	_, viewer, cookie := f.owner()
	f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'viewer')", f.wid, viewer)
	f.s.Config.TXBudgetBytes = 31 * 24 * 102400
	f.s.accountTX(f.now, 1<<30)
	for _, tc := range []struct{ method, path, session string }{
		{"GET", "/github", cookie},
		{"GET", "/github", secret()},
		{"POST", "/pair/lookup", cookie},
		{"GET", "/pair/lookup", f.cookie},
		{"GET", "/extra/github", f.cookie},
		{"POST", "/extra/pair/lookup", f.cookie},
		{"POST", "/pair/approve", f.cookie},
		{"POST", "/github/repos", f.cookie},
		{"POST", "/github/connect", f.cookie},
		{"GET", "/export", f.cookie},
	} {
		r := httptest.NewRequest(tc.method, f.s.Config.Origin+f.ws(tc.path), nil)
		r.AddCookie(&http.Cookie{Name: authCookie, Value: tc.session})
		_, uid := f.s.txIdentity(r)
		if _, _, ok := f.s.beginRemovalTX(r, "source", uid); ok || protectedTX(r) {
			t.Fatal("ordinary request received removal capacity")
		}
	}
	if len(f.s.pressure.tx[txRemoval].actors) != 0 {
		t.Fatal("ineligible request allocated a removal bucket")
	}
	for _, route := range []struct{ method, path string }{{"GET", "/github"}, {"POST", "/pair/lookup"}} {
		r := httptest.NewRequest(route.method, f.s.Config.Origin+f.ws(route.path), nil)
		if protectedTX(r) {
			t.Fatal("unmetered removal read")
		}
		exhaustPressureTX(f.s, f.now)
		if _, _, ok := f.s.beginRemovalTX(r, "source", f.uid); ok {
			t.Fatal("exhausted removal pool admitted a request")
		}
	}
}
