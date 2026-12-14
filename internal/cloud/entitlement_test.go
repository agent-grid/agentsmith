package cloud

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func (f *oidcFixture) mockPlans(sub string, reply func() (int, string)) {
	f.s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
		id, secret, ok := r.BasicAuth()
		c := f.s.Config
		_, bounded := r.Context().Deadline()
		body, err := io.ReadAll(r.Body)
		if !ok || !bounded || id != url.QueryEscape(c.AgentGridClientID) || secret != url.QueryEscape(c.AgentGridClientSecret) ||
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
		{400, `{"error":"invalid_request"}`}, {401, `{"error":"invalid_client"}`}, {404, "missing"},
		{404, `{"error":"not_found","extra":true}`}, {503, `{"error":"not_found"}`}, {307, valid}, {500, valid},
		{200, strings.Replace(valid, "pro", "unknown", 1)}, {200, valid + valid}, {200, strings.Repeat(" ", 4096) + valid},
		{200, strings.Replace(valid, "{", `{"Plan":"free",`, 1)},
		{200, fmt.Sprintf(`{"plan":"pro","checkedAt":%d}`, now-30)},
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
	status, data = 404, `{"error":"not_found"}`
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
