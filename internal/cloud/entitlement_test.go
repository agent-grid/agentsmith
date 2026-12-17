package cloud

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func (f *oidcFixture) mockPlans(sub string, reply func() (int, string)) {
	f.s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
		id, secret, ok := r.BasicAuth()
		c := f.s.Config
		_, bounded := r.Context().Deadline()
		body, err := io.ReadAll(r.Body)
		if !ok || !bounded || id != c.AgentGridClientID || secret != c.AgentGridClientSecret ||
			r.Method != "POST" || r.URL.String() != c.AgentGridIssuer+"/api/v1/agentsmith/plan" ||
			r.Header.Get("Cookie") != "" || r.Header.Get("Cache-Control") != "no-store" || r.Header.Get("Content-Type") != "application/json" ||
			err != nil || string(body) != authTestJSON(f.t, map[string]string{"sub": sub}) {
			f.t.Fatal("unsafe entitlement lookup")
		}
		status, data := reply()
		res := authReply(data)
		res.StatusCode = status
		res.Header.Set("Content-Type", "application/json; charset=utf-8")
		res.Header.Set("Cache-Control", "no-store")
		if status == 307 {
			res.Header.Set("Location", "https://other.example.com/")
		}
		return res
	})
}

func TestEntitlementFreshness(t *testing.T) {
	f := setupOIDC(t)
	session := f.login()
	uid := f.account(session).ID
	calls := 0
	plan := "pro"
	f.mockPlans(f.sub, func() (int, string) {
		calls++
		return 200, fmt.Sprintf(`{"plan":%q,"checkedAt":%d}`, plan, f.now.Unix())
	})
	check := func(force, pro bool, want int) {
		t.Helper()
		got, verified, denied := f.s.resolvePlan(t.Context(), uid, force)
		if !verified || denied || got != pro || calls != want {
			t.Fatalf("wrong plan or lookup count at call %d", want)
		}
	}
	check(false, true, 1)
	f.now = f.now.Add(299 * time.Second)
	check(false, true, 1)
	plan = "free"
	f.now = f.now.Add(time.Second)
	check(false, false, 2)
	plan = "pro"
	check(true, true, 3)
	plan = "free"
	check(true, false, 4)
	check(false, false, 4)
	if p, v, d := f.s.resolvePlan(t.Context(), "unknown", true); p || v || !d || calls != 4 {
		t.Fatal("used an unverified identity")
	}
}

func TestEntitlementInvalidResponses(t *testing.T) {
	f := setupOIDC(t)
	a, b := f.login(), f.login()
	uid := f.account(a).ID
	now := f.now.Unix()
	valid := fmt.Sprintf(`{"plan":"pro","checkedAt":%d}`, now)
	status, data := 200, valid
	calls := 0
	f.mockPlans(f.sub, func() (int, string) { calls++; return status, data })
	for i, tc := range []struct {
		code int
		raw  string
	}{
		{400, `{"error":"invalid_request"}`},
		{401, `{"error":"invalid_client"}`},
		{404, "missing"},
		{404, `{"error":"not_found"}`},
		{404, `{"error":"not_found","code":"wrong"}`},
		{404, `{"error":"not_found","code":"agentsmith_grant_not_found","extra":true}`},
		{404, `{"error":"not_found","code":"agentsmith_grant_not_found","code":"wrong"}`},
		{404, `{"code":"agentsmith_grant_not_found"}`},
		{500, grantMissing},
		{404, `{"error":"not_found","extra":true}`},
		{503, `{"error":"not_found"}`},
		{307, valid},
		{500, valid},
		{200, strings.Replace(valid, "pro", "unknown", 1)}, {200, valid + valid}, {200, strings.Repeat(" ", 4096) + valid},
		{200, strings.Replace(valid, "{", `{"Plan":"free",`, 1)},
		{200, fmt.Sprintf(`{"plan":"pro","checkedAt":%d}`, now-3)},
		{200, fmt.Sprintf(`{"plan":"pro","checkedAt":%d}`, now+3)},
		{200, fmt.Sprintf(`{"plan":"pro","checkedAt":%d}`, now+120)},
		{200, `{"plan":"pro","checkedAt":"invalid"}`},
	} {
		status, data = 200, valid
		if p, v, d := f.s.resolvePlan(t.Context(), uid, true); !p || !v || d {
			t.Fatal("invalid initial allowance")
		}
		status, data = tc.code, tc.raw
		for _, force := range []bool{true, false} {
			before := calls
			if p, v, d := f.s.resolvePlan(t.Context(), uid, force); p || v || d || calls != before+1 {
				t.Fatalf("unsafe fallback case %d", i)
			}
		}
		f.request(200, "GET", "/api/account", "", a)
		if alert := f.s.plans.clientError.Swap(false); alert != (tc.code == 400 || tc.code == 401) {
			t.Fatal("wrong configuration alert")
		}
	}
	status, data = 404, grantMissing
	if p, v, d := f.s.resolvePlan(t.Context(), uid, true); p || v || !d {
		t.Fatal("lost grant accepted")
	}
	for _, session := range []*http.Cookie{a, b} {
		f.request(401, "GET", "/api/account", "", session)
	}
}

func TestEntitlementSharedUpgrade(t *testing.T) {
	for _, existing := range []bool{true, false} {
		f := setupOIDC(t)
		session := f.login()
		plan := "free"
		if existing {
			plan = "pro"
		}
		calls := 0
		f.mockPlans(f.sub, func() (int, string) {
			calls++
			return 200, authTestJSON(t, map[string]any{"plan": plan, "checkedAt": f.now.Unix()})
		})
		read := func(method, path string, want string, limit int, destination string) {
			t.Helper()
			w := f.request(200, method, path, "{}", session)
			var got accountPlan
			if w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Used != 0 || got.Plan != want ||
				!got.Verified || got.Limit != limit || got.UpgradeURL != f.s.Config.AgentGridIssuer+destination {
				t.Fatal("unexpected shared allowance or action")
			}
		}
		if existing {
			read("GET", "/api/plan", "pro", 25, "/account/billing")
		} else {
			read("GET", "/api/plan", "free", 3, "/pricing")
			f.request(400, "POST", "/api/plan/refresh", `{"plan":"pro"}`, session)
			plan = "pro"
			read("GET", "/api/plan?plan=pro", "free", 3, "/pricing")
			read("POST", "/api/plan/refresh", "pro", 25, "/account/billing")
		}
		plan = "free"
		read("POST", "/api/plan/refresh", "free", 3, "/pricing")
		if existing && calls != 2 || !existing && calls != 3 {
			t.Fatal("refresh did not consult shared entitlement")
		}
	}
}

const grantMissing = `{"error":"not_found","code":"agentsmith_grant_not_found"}`

func TestEntitlementRequiresDefinitiveHeaders(t *testing.T) {
	f := setupOIDC(t)
	session := f.login()
	uid := f.account(session).ID
	for _, tc := range []struct{ content, cache string }{
		{"", "no-store"}, {"text/plain", "no-store"}, {"application/json", ""}, {"application/json", "no-cache"},
		{"application/json", "public, no-store"}, {"application/json", "no-store, max-age=30"},
		{"application/json; charset=invalid", "no-store"}, {"application/json", "duplicate"},
	} {
		for _, status := range []int{200, 404} {
			f.mockPlans(f.sub, func() (int, string) {
				if status == 404 {
					return 404, grantMissing
				}
				return 200, authTestJSON(t, map[string]any{"plan": "pro", "checkedAt": f.now.Unix()})
			})
			transport := f.s.Client.Transport
			f.s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
				reply, _ := transport.RoundTrip(r)
				reply.Header.Set("Content-Type", tc.content)
				reply.Header.Set("Cache-Control", tc.cache)
				if tc.cache == "duplicate" {
					reply.Header.Set("Cache-Control", "no-store")
					reply.Header.Add("Cache-Control", "public")
				}
				return reply
			})
			if pro, verified, denied := f.s.resolvePlan(t.Context(), uid, true); pro || verified || denied {
				t.Fatal("trusted an ambiguous response")
			}
			f.request(200, "GET", "/api/account", "", session)
		}
	}
}

func TestEntitlementGrantRollout(t *testing.T) {
	f := setupOIDC(t)
	old := f.login()
	uid := f.account(old).ID
	var wid string
	if err := f.s.DB.QueryRow("SELECT workspace_id FROM members WHERE user_id=?", uid).Scan(&wid); err != nil {
		t.Fatal("missing workspace")
	}
	// The pre-grant route does not yet distinguish a missing endpoint.
	f.mockPlans(f.sub, func() (int, string) { return 404, `{"error":"not_found"}` })
	d := &deviceFixture{t: t, s: f.s, h: f.mux, now: f.now, wid: wid, uid: uid, cookie: old.Value}
	proof, start := d.start("personal")
	d.post(d.ws("/pair/approve"), old.Value, deviceApproveBody(start), 200, nil)
	var poll api.ReportPollResponse
	d.post(devicePollPath, proof, api.ReportPoll{Code: start.Code}, 200, &poll)
	var pair api.ReportConfirmResponse
	d.post(deviceConfirmPath, proof, api.ReportConfirm{Ticket: poll.Ticket}, 200, &pair)
	// Issue a new session at the same Unix second while the old lookup
	// is in flight. Wall-clock cutoffs cannot distinguish these sessions.
	var fresh *http.Cookie
	f.mockPlans(f.sub, func() (int, string) {
		f.s.Client.Transport = authTransport(f.respond)
		fresh = f.login()
		return 404, grantMissing
	})
	f.request(403, "POST", "/api/plan/refresh", "{}", old)
	f.request(401, "GET", "/api/account", "", old)
	if fresh == nil || f.account(fresh).ID != uid {
		t.Fatal("late denial affected fresh sign-in")
	}
	f.mockPlans(f.sub, func() (int, string) {
		return 200, authTestJSON(t, map[string]any{"plan": "pro", "checkedAt": f.now.Unix()})
	})
	check := func() {
		var got accountPlan
		res := f.request(200, "POST", "/api/plan/refresh", "{}", fresh)
		if json.Unmarshal(res.Body.Bytes(), &got) != nil || !got.Verified || got.Plan != "pro" || got.Used != 1 || got.Limit != 25 {
			t.Fatal("plan or device lost after grant renewal")
		}
	}
	check()
	f.now = f.now.Add(11 * time.Minute)
	check()
	d.post(deviceBeatPath, pair.Token, api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}, 200, nil)
	f.request(200, "GET", d.ws("/devices/"+pair.DeviceID), "", fresh)
}

func TestEntitlementTransientIdentityRead(t *testing.T) {
	f := setupOIDC(t)
	session := f.login()
	uid := f.account(session).ID
	// A temporary local read failure must not be reported as a lost grant.
	if err := f.s.DB.Close(); err != nil {
		t.Fatal("fixture close")
	}
	if p, v, d := f.s.resolvePlan(t.Context(), uid, true); p || v || d {
		t.Fatal("transient failure treated as definitive")
	}
}
