package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/store"
)

func (e *loopEnv) status() api.BurstStatus {
	e.t.Helper()
	return decode[api.BurstStatus](e.t, e.mustStatus(http.StatusOK, "GET", "/api/ui/burst", nil))
}

func (e *loopEnv) deleteAll() (int, []byte) {
	e.t.Helper()
	resp, body := e.do("POST", "/api/ui/burst/delete-all", api.BurstConfirm{Password: testPassword})
	return resp.StatusCode, body
}

func (e *loopEnv) pauseFor(reason string) {
	e.t.Helper()
	p := burst.Pause{At: e.now(), Reason: reason}
	if reason == burst.PauseFailures {
		p.Pool = &burst.Pool{Org: "acme", Group: "ci", Labels: []string{"big"}}
	}
	e.ok(e.st.PauseBurst(e.t.Context(), p))
}

// actions is every audit row of a pause, Resume or Delete all, oldest first.
func (e *loopEnv) actions() string {
	e.t.Helper()
	rows, err := e.st.AuditLog(e.t.Context(), "")
	e.ok(err)
	var out []string
	for _, r := range rows {
		if slices.Contains([]string{store.AuditBurstPause, store.AuditBurstResume, store.AuditBurstDeleteAll}, r.Action) {
			out = append(out, r.Actor+" "+r.Action)
		}
	}
	return strings.Join(out, ", ")
}

// What the state says in each situation, and that reading it changes nothing.
func TestBurstStatus(t *testing.T) {
	type want struct{ blocked, pool, pause string }
	unset := func(key string) func(*loopEnv) {
		return func(e *loopEnv) { e.ok(e.st.PutSecret(e.t.Context(), key, "")) }
	}
	paused := func(reason string) func(*loopEnv) { return func(e *loopEnv) { e.pauseFor(reason) } }
	for name, tc := range map[string]struct {
		mode string
		set  func(*loopEnv)
		want want
	}{
		"off":                {api.BurstOff, nil, want{"", "off", ""}},
		"dry run":            {api.BurstDryRun, nil, want{"", "off", ""}},
		"on":                 {api.BurstOn, nil, want{"", "", ""}},
		"paused: failures":   {api.BurstOn, paused(burst.PauseFailures), want{"", "paused", "failures"}},
		"paused: quota":      {api.BurstOn, paused(burst.PauseQuota), want{"", "paused", "quota"}},
		"paused: credential": {api.BurstOn, paused(burst.PauseCredential), want{"", "paused", "credential"}},
		"paused: delete all": {api.BurstOff, paused(burst.PauseDeleteAll), want{"", "paused", "delete_all"}},
		"this version":       {api.BurstOn, func(e *loopEnv) { e.srv.burst.closed = true }, want{"unavailable", "", ""}},
		"demo":               {api.BurstDryRun, func(e *loopEnv) { e.srv.Cfg.Demo = true }, want{"unavailable", "off", ""}},
		"no Azure settings":  {api.BurstOn, func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.Azure = nil }) }, want{"azure_unset", "", ""}},
		"no client secret":   {api.BurstOn, unset(store.SecretBurstAzure), want{"azure_secret_missing", "", ""}},
		"no GitHub token":    {api.BurstOn, unset(store.SecretBurstGitHub), want{"github_token_missing", "", ""}},
		"sync outdated":      {api.BurstOn, func(e *loopEnv) { e.advance(time.Hour) }, want{"sync_stale", "", ""}},
		"never synced":       {api.BurstOn, func(e *loopEnv) { e.synced(func(g *api.GitHubStatus) { g.LastSuccessAt = nil }) }, want{"sync_stale", "", ""}},
		"max_vms":            {api.BurstOn, func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.MaxVMs = 1 }) }, want{"", "max_vms", ""}},
		"hours cap":          {api.BurstOn, func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.MaxVMHoursPerDay = 1 }) }, want{"", "hours_cap", ""}},
		"spend cap":          {api.BurstOn, func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.MaxUSDPerDay = 1 }) }, want{"", "spend_cap", ""}},
		"an ended VM":        {api.BurstOn, func(e *loopEnv) { e.row(burst.Deleting, func(r *burst.Row) { r.EndReason = burst.EndIdle }) }, want{"", "backoff", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLoopEnv(t, tc.mode)
			began := e.now().Add(-150 * time.Minute)
			vm := e.row(burst.Busy, func(r *burst.Row) { r.CreatedAt, r.CreatingAt, r.USDPerHour = began, began, 0.5 })
			if tc.set != nil {
				tc.set(e)
			}
			got := e.status()
			pause := ""
			if got.Pause != nil {
				pause = got.Pause.Reason
			}
			if g := (want{strings.Join(got.Blocked, " "), got.Pools[0].Reason, pause}); g != tc.want || got.Mode != tc.mode {
				t.Errorf("mode %s, %+v, want %+v", got.Mode, g, tc.want)
			}
			if pause == burst.PauseFailures && (got.Pause.Pool == nil || got.Pause.Pool.Group != "ci") {
				t.Errorf("the pool that failed: %+v", got.Pause.Pool)
			}
			if v := got.VMs[0]; v.Name != vm.Name || v.State != "busy" || !v.CreatedAt.Equal(began) || len(v.Labels) != 3 || v.Repo != "acme/web" || got.States["busy"] != 1 {
				t.Errorf("VM %+v, states %v", v, got.States)
			}
			if name != "sync outdated" && (got.Day.VMHours != 2.5 || got.Day.USD == nil || *got.Day.USD != 1.25) {
				t.Errorf("day %+v", got.Day)
			}
			if len(e.out.opened) != 0 || e.states() == "" {
				t.Error("reading the state did something")
			}
		})
	}

	// Unknown is absent, never 0; and what can't be read is an error.
	e := newLoopEnv(t, api.BurstOn)
	e.row(burst.Busy, func(r *burst.Row) { r.CreatingAt = e.now().Add(-time.Hour) })
	if raw := string(e.mustStatus(http.StatusOK, "GET", "/api/ui/burst", nil)); strings.Contains(raw, `"usd"`) || strings.Contains(raw, "fake-") || strings.Contains(raw, testUUID) {
		t.Errorf("a VM without a price: %s", raw)
	}
	e.srv.Cfg.Dev = true // its sessions are others
	got, err := e.srv.burstStatus(t.Context())
	if ready, _ := e.srv.burstReady(t.Context()); err != nil || ready || !slices.Equal(got.Blocked, []string{"unavailable"}) {
		t.Errorf("development: %v, ready %v, %v", got.Blocked, ready, err)
	}
	e.srv.Cfg.Dev = false
	e.row(burst.Deleted, func(r *burst.Row) { r.EndReason, r.DeletedAt = burst.EndDone, e.now() }) // not listed any more
	e.store(func(b *api.BurstSettings) { b.Pools = nil })
	if got := e.status(); !slices.Equal(got.Blocked, []string{"no_pools"}) || len(got.Pools) != 0 || len(got.VMs) != 1 {
		t.Errorf("no pools: %+v", got)
	}
	e.hideVMs()
	e.mustStatus(http.StatusInternalServerError, "GET", "/api/ui/burst", nil)
}

// Resume ends every pause, needs no credential and says who; without a pause
// it changes nothing.
func TestBurstResume(t *testing.T) {
	for _, reason := range []string{burst.PauseFailures, burst.PauseQuota, burst.PauseCredential, burst.PauseDeleteAll, ""} {
		e := newLoopEnv(t, api.BurstOff)
		e.ok(e.st.PutSecret(t.Context(), store.SecretBurstAzure, ""))
		want := ""
		if reason != "" {
			e.pauseFor(reason)
			want = "server burst_pause, dashboard burst_resume"
		}
		got := decode[api.BurstStatus](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/burst/resume", api.BurstConfirm{Password: testPassword}))
		if got.Pause != nil || e.status().Pause != nil || e.actions() != want {
			t.Errorf("%q: %+v; %s", reason, got.Pause, e.actions())
		}
	}
}

// Delete all always pauses and says who asked, and says what became of the VMs.
func TestBurstDeleteAll(t *testing.T) {
	closed := func(e *loopEnv) { e.srv.burst.closed, e.srv.burst.open = true, openBurst }
	for name, tc := range map[string]struct {
		mode    string
		vms     int
		set     func(*loopEnv)
		result  string
		blocked string
	}{
		"off":              {api.BurstOff, 2, nil, "deleting", ""},
		"dry run":          {api.BurstDryRun, 1, nil, "deleting", ""},
		"on":               {api.BurstOn, 1, nil, "deleting", ""},
		"already paused":   {api.BurstOn, 1, func(e *loopEnv) { e.pauseFor(burst.PauseQuota) }, "deleting", ""},
		"already empty":    {api.BurstOn, 0, nil, "nothing", ""},
		"this version":     {api.BurstOff, 1, closed, "unreachable", "unavailable"},
		"empty as well":    {api.BurstOff, 0, closed, "nothing", "unavailable"},
		"no client secret": {api.BurstOn, 1, func(e *loopEnv) { e.ok(e.st.PutSecret(t.Context(), store.SecretBurstAzure, "")) }, "unreachable", "azure_secret_missing"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLoopEnv(t, tc.mode)
			for range tc.vms {
				e.row(burst.Busy, nil)
			}
			if tc.set != nil {
				tc.set(e)
			}
			code, body := e.deleteAll()
			e.srv.Wait()
			got := decode[api.BurstDeleteAll](t, body)
			if code != http.StatusOK || got.Result != tc.result || strings.Join(got.Status.Blocked, " ") != tc.blocked {
				t.Fatalf("%d %s, blocked %v", code, got.Result, got.Status.Blocked)
			}
			reason, want := burst.PauseDeleteAll, "dashboard burst_delete_all, dashboard burst_pause"
			if name == "already paused" {
				reason, want = burst.PauseQuota, "server burst_pause, dashboard burst_delete_all"
			}
			if p := got.Status.Pause; p == nil || p.Reason != reason || e.actions() != want {
				t.Errorf("pause %+v; %s", p, e.actions())
			}
			if left := len(e.out.vms); left != 0 && tc.result == "deleting" || left != tc.vms && tc.result == "unreachable" {
				t.Errorf("%d VMs left; %s", left, e.states())
			}
		})
	}

	// Neither the audit row nor the pause nor the rows can hold it back.
	e := newLoopEnv(t, api.BurstOn)
	e.row(burst.Busy, nil)
	_, err := e.st.DB.Exec(`CREATE TRIGGER no_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(FAIL, 'full'); END`)
	e.ok(err)
	code, body := e.deleteAll()
	e.srv.Wait()
	if got := decode[api.BurstDeleteAll](t, body); code != http.StatusOK || got.Status.Pause == nil || len(e.out.vms) != 0 {
		t.Errorf("without an audit row: %d %s, %d VMs", code, body, len(e.out.vms))
	}
	e.hideVMs()
	if code, body := e.deleteAll(); code != http.StatusInternalServerError || !strings.Contains(string(body), "burst_state_unknown") {
		t.Errorf("rows that can't be read: %d %s", code, body)
	}
	e.srv.Wait()

	// While the settings can't be read, the clients made before still delete.
	e = newLoopEnv(t, api.BurstOn)
	e.srv.passBurst(t.Context())
	e.row(burst.Busy, nil)
	_, err = e.st.DB.Exec(`UPDATE settings SET value_json = 'broken' WHERE key = 'burst'`)
	e.ok(err)
	code, body = e.deleteAll()
	e.srv.Wait()
	if code != http.StatusInternalServerError || !strings.Contains(string(body), "burst_state_unknown") || len(e.out.vms) != 0 {
		t.Errorf("settings that can't be read: %d %s, %d VMs", code, body, len(e.out.vms))
	}
}

// A development server may run on a copy of a real database: Delete all pauses
// there and reaches no cloud.
func TestBurstDeleteAllInDev(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	e.row(burst.Busy, nil)
	e.srv.Cfg.Dev = true
	w, r := httptest.NewRecorder(), httptest.NewRequest("POST", "/api/ui/burst/delete-all", strings.NewReader(`{"password":"`+testPassword+`"}`))
	r.Header.Set("Content-Type", "application/json")
	e.srv.handleBurstDeleteAll(w, r) // the test's session is not one of a development server
	e.srv.Wait()
	got := decode[api.BurstDeleteAll](t, w.Body.Bytes())
	if w.Code != http.StatusOK || got.Result != "unreachable" || got.Status.Pause == nil || len(e.out.opened) != 0 || len(e.out.did) != 0 || len(e.out.vms) != 1 {
		t.Errorf("%d %s, opened %d, did %v", w.Code, w.Body, len(e.out.opened), e.out.did)
	}
}

// The deletes end with the server, and Wait waits for them, so none runs when
// the store is closed.
func TestBurstDeleteAllAndStop(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	vm := e.row(burst.Busy, nil)
	e.out.runners[vm.Name] = burst.Runner{ID: 1, Name: vm.Name, Online: true, Busy: true} // the loops leave it alone
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	e.srv.startBurst(ctx)
	deleting, goOn := make(chan struct{}), make(chan struct{})
	e.out.onDrop = func() { close(deleting); <-goOn }
	if code, body := e.deleteAll(); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	<-deleting
	stop()
	waited := make(chan struct{})
	go func() { e.srv.Wait(); close(waited) }()
	select {
	case <-waited:
		t.Error("Wait returned during a delete")
	case <-time.After(100 * time.Millisecond): // only a wrong Wait returns
	}
	close(goOn)
	<-waited
	if e.out.lastErr == nil {
		t.Error("a delete goes on after the server stopped")
	}
}

// Who may: the password through the login limiter, never in the demo, and
// nothing happens before.
func TestBurstWritesNeedThePassword(t *testing.T) {
	for _, path := range []string{"/api/ui/burst/resume", "/api/ui/burst/delete-all"} {
		e := newLoopEnv(t, api.BurstOn)
		e.pauseFor(burst.PauseQuota)
		e.row(burst.Busy, nil)
		post := func(password string, opts ...reqOpt) string {
			t.Helper()
			resp, body := e.do("POST", path, api.BurstConfirm{Password: password}, opts...)
			var out struct{ Error struct{ Code string } }
			_ = json.Unmarshal(body, &out)
			return fmt.Sprint(resp.StatusCode, " ", out.Error.Code)
		}
		e.srv.Cfg.Demo = true
		if a, b := post(testPassword), post("wrong"); a != "403 forbidden" || a != b {
			t.Errorf("%s in the demo: %s, %s", path, a, b)
		}
		e.srv.Cfg.Demo = false
		if got := post(testPassword, withHeader("Origin", "https://other.example.com")); !strings.HasPrefix(got, "403") {
			t.Errorf("%s from another origin: %s", path, got)
		}
		if got := post(testPassword, withoutHeader("Content-Type")); got == "200 " {
			t.Errorf("%s without a content type: %s", path, got)
		}
		got := ""
		for range 20 {
			if got = post("wrong"); got != "401 wrong_password" {
				break
			}
		}
		if got != "429 rate_limited" || post(testPassword) != got {
			t.Errorf("%s after many wrong passwords: %s, the right one %s", path, got, post(testPassword))
		}
		if e.actions() != "server burst_pause" || e.states() != "busy" {
			t.Errorf("%s did something: %s; %s", path, e.actions(), e.states())
		}
		client := e.client
		e.client = &http.Client{}
		if got := post(testPassword); got != "401 unauthorized" {
			t.Errorf("%s without a session: %s", path, got)
		}
		e.client = client
	}
}

// A password that changes between the check and the write counts as changed.
func TestBurstPasswordChangesMeanwhile(t *testing.T) {
	for name, send := range map[string]func(*loopEnv) (*http.Response, []byte){
		"resume": func(e *loopEnv) (*http.Response, []byte) {
			return e.do("POST", "/api/ui/burst/resume", api.BurstConfirm{Password: testPassword})
		},
		"delete all": func(e *loopEnv) (*http.Response, []byte) {
			return e.do("POST", "/api/ui/burst/delete-all", api.BurstConfirm{Password: testPassword})
		},
		"settings": func(e *loopEnv) (*http.Response, []byte) {
			b := e.stored()
			b.MaxVMs = 3
			return e.do("PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &b, Password: testPassword})
		},
	} {
		e := newLoopEnv(t, api.BurstOn)
		e.pauseFor(burst.PauseQuota)
		changed := false
		e.srv.Now = func() time.Time {
			// The limiter is told right after the password was compared.
			if !changed && strings.Contains(string(debug.Stack()), "confirmedPasswordHash.func") {
				changed = true
				if _, err := e.st.DB.Exec(`UPDATE settings SET value_json = '"another-hash"' WHERE key = ?`, store.SettingAdminPassword); err != nil {
					t.Error(err)
				}
			}
			return e.now()
		}
		resp, body := send(e)
		e.srv.Wait()
		if !changed || resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "The admin password changed") {
			t.Errorf("%s: changed %v, %d %s", name, changed, resp.StatusCode, body)
		}
		if e.actions() != "server burst_pause" || e.stored().MaxVMs == 3 {
			t.Errorf("%s was carried out: %s", name, e.actions())
		}
	}
}

// MCP reads the same and can't change it; a long list is cut and counted.
func TestBurstStatusMCP(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	e.pauseFor(burst.PauseFailures)
	for range 40 {
		e.row(burst.Busy, func(r *burst.Row) {
			r.Repo = "acme/we\u202eb"
			for i := range 20 {
				r.Labels = append(r.Labels, fmt.Sprintf("%02d-%s", i, strings.Repeat("x", 90)))
			}
		})
	}
	_, token := e.apiToken("reader")
	got := e.mcpCall(token, "burst_status", nil)
	vms := got["vms"].([]any)
	if got["truncated"] != true || len(vms) == 0 || len(vms) >= 40 || got["states"].(map[string]any)["busy"] != 40.0 {
		t.Errorf("%d VMs, truncated %v, states %v", len(vms), got["truncated"], got["states"])
	}
	if got["pause"].(map[string]any)["reason"] != "failures" || strings.Contains(vms[0].(map[string]any)["repo"].(string), "\u202e") {
		t.Errorf("%v", got["pause"])
	}
	for _, tool := range e.srv.mcpTools() {
		if strings.Contains(tool.Name, "burst") && tool.Name != "burst_status" {
			t.Errorf("a tool changes on-demand VMs: %s", tool.Name)
		}
	}
}
