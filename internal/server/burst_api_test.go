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
	"sync"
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
		"sync paused":        {api.BurstOn, func(e *loopEnv) { e.synced(func(g *api.GitHubStatus) { g.PauseReason = "rate_limit" }) }, want{"sync_stale", "", ""}},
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

	// A VM that ran for a minute is not nothing.
	short := newLoopEnv(t, api.BurstOn)
	short.row(burst.Busy, func(r *burst.Row) { r.CreatingAt, r.USDPerHour = short.now().Add(-time.Minute), 0.1 })
	if d := short.status().Day; d.VMHours != 0.02 || d.USD == nil || *d.USD != 0.01 {
		t.Errorf("a minute: %+v", d)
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
	e.store(func(b *api.BurstSettings) { b.Pools, b.Azure = nil, nil })
	if got := e.status(); !slices.Equal(got.Blocked, []string{"azure_unset", "no_pools"}) || len(got.Pools) != 0 || len(got.VMs) != 1 {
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
	unknown := func(name string, e *loopEnv, sent bool) {
		t.Helper()
		code, body := e.deleteAll()
		e.srv.Wait()
		says := "this request sent no delete"
		if sent {
			says = "this request is sending deletes"
		}
		if p, err := e.srv.burst.engine.PauseState(t.Context()); code != http.StatusInternalServerError || !strings.Contains(string(body), "burst_state_unknown") || !strings.Contains(string(body), says) || err != nil || p.Reason != burst.PauseDeleteAll {
			t.Errorf("%s: %d %s, paused by %q, %v", name, code, body, p.Reason, err)
		}
	}
	_, err = e.st.DB.Exec(`DROP TRIGGER no_audit`)
	e.ok(err)
	unknown("rows that can't be read", e, false)

	// While the settings can't be read, the clients made before still delete.
	e = newLoopEnv(t, api.BurstOn)
	e.srv.passBurst(t.Context())
	e.row(burst.Busy, nil)
	_, err = e.st.DB.Exec(`UPDATE settings SET value_json = 'broken' WHERE key = 'burst'`)
	e.ok(err)
	if unknown("settings that can't be read", e, true); len(e.out.vms) != 0 {
		t.Errorf("settings that can't be read: %d VMs", len(e.out.vms))
	}
	e = newLoopEnv(t, api.BurstOn) // after a restart there are no clients
	e.row(burst.Busy, nil)
	_, err = e.st.DB.Exec(`UPDATE settings SET value_json = 'broken' WHERE key = 'burst'`)
	e.ok(err)
	if unknown("settings, and no clients", e, false); e.states() != "deleting delete_all" {
		t.Errorf("not marked: %s", e.states())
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

// A server that stops during the first delete has marked every VM, so the next
// start deletes the others. Wait waits for the delete under way, and none
// starts after it.
func TestBurstDeleteAllAndStop(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	for i := range 2 {
		vm := e.row(burst.Busy, func(r *burst.Row) { r.RunnerID = int64(i + 1) })
		e.out.runners[vm.Name] = burst.Runner{ID: int64(i + 1), Name: vm.Name, Online: true, Busy: true} // the loops leave it alone
	}
	ctx, stop := context.WithCancel(t.Context())
	deleting, goOn := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(goOn) })
	defer func() { stop(); letGo(); e.srv.Wait() }() // also when a check stops the test
	e.out.onDrop = func() { close(deleting); <-goOn }
	// The loops' first runs wait for the stop, or they could send a delete too.
	e.srv.burst.ticks = func(time.Duration) (<-chan time.Time, func()) { <-ctx.Done(); return nil, func() {} }
	e.srv.startBurst(ctx)
	code, body := e.deleteAll()
	if got := decode[api.BurstDeleteAll](t, body); code != http.StatusOK || got.Result != "deleting" || got.Status.States["deleting"] != 2 {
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
	letGo()
	<-waited
	if e.out.lastErr == nil || len(e.out.vms) != 1 {
		t.Errorf("the deletes go on after the server stopped: %d VMs left", len(e.out.vms))
	}

	// A request that outlasts the stop marks, and joins nothing.
	e.out.onDrop = nil
	late := e.row(burst.Busy, nil)
	logs := e.captureLogs()
	code, body = e.deleteAll()
	if got := decode[api.BurstDeleteAll](t, body); code != http.StatusOK || got.Status.States["deleting"] != 3 || !strings.Contains(logs.String(), "the server is stopping") || len(e.out.vms) != 2 {
		t.Errorf("after the stop: %d %s, %d VMs, log %s", code, body, len(e.out.vms), logs)
	}

	srv, err := New(e.srv.Cfg, e.st, nil)
	e.ok(err)
	srv.Now, srv.burst.open = e.now, e.out.open
	srv.passBurst(t.Context())
	if len(e.out.vms) != 0 || !slices.Contains(e.out.did, "delete "+late.Name) {
		t.Errorf("after the restart: %d VMs left", len(e.out.vms))
	}
}

// -0 == 0, so only the JSON itself tells them apart.
func TestBurstDayWithoutVMs(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	if body := e.mustStatus(http.StatusOK, "GET", "/api/ui/burst", nil); !strings.Contains(string(body), `"day":{"vm_hours":0,"usd":0}`) {
		t.Errorf("no VM ran: %s", body)
	}
	for x, want := range map[float64]float64{1e-9: 0.01, 0.01: 0.01, 0.011: 0.02, 2.5: 2.5} {
		if got := roundUp(x); got != want {
			t.Errorf("roundUp(%v) = %v, want %v", x, got, want)
		}
	}
}

// A Resume while the deletes are sent stays.
func TestBurstResumeDuringDeletes(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	e.row(burst.Busy, nil)
	deleting, goOn := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(goOn) })
	defer func() { letGo(); e.srv.Wait() }() // also when a check stops the test
	e.out.onDrop = func() { close(deleting); <-goOn }
	e.deleteAll()
	<-deleting
	e.mustStatus(http.StatusOK, "POST", "/api/ui/burst/resume", api.BurstConfirm{Password: testPassword})
	letGo()
	e.srv.Wait()
	if got := e.status(); got.Pause != nil || e.actions() != "dashboard burst_delete_all, dashboard burst_pause, dashboard burst_resume" || len(e.out.vms) != 0 {
		t.Errorf("paused again: %+v; %s; %d VMs", got.Pause, e.actions(), len(e.out.vms))
	}
}

// What Delete all can't promise, it says.
func TestBurstDeleteAllSaysWhatIsLeft(t *testing.T) {
	ask := func(e *loopEnv, result string, unmarked int) api.BurstDeleteAll {
		t.Helper()
		code, body := e.deleteAll()
		e.srv.Wait()
		got := decode[api.BurstDeleteAll](t, body)
		if code != http.StatusOK || got.Result != result || got.Unmarked != unmarked || got.Status.Pause == nil {
			t.Errorf("%d %s, want %s, %d not marked", code, body, result, unmarked)
		}
		return got
	}
	// One row that can't be written: the others are marked, and every VM goes.
	e := newLoopEnv(t, api.BurstOn)
	stuck := e.row(burst.Busy, nil)
	e.row(burst.Busy, nil)
	_, err := e.st.DB.Exec(`CREATE TRIGGER stuck BEFORE UPDATE ON burst_vms WHEN OLD.id = '` + stuck.ID + `' BEGIN SELECT RAISE(FAIL, 'full'); END`)
	e.ok(err)
	if ask(e, "incomplete", 1); len(e.out.vms) != 0 || !strings.Contains(e.states(), "deleting delete_all") {
		t.Errorf("%d VMs left; %s", len(e.out.vms), e.states())
	}

	// Only the reaper's last list knows a VM.
	e = newLoopEnv(t, api.BurstOn)
	e.ok(e.st.BurstVMsListed(t.Context(), 1, e.now()))
	if got := ask(e, "leftover", 0); got.Status.LastList == nil || got.Status.LastList.VMs != 1 || !got.Status.LastList.At.Equal(e.now()) {
		t.Errorf("last list %+v", got.Status.LastList)
	}
	e.ok(e.st.PutSecret(t.Context(), store.SecretBurstAzure, ""))
	ask(e, "unreachable", 0)
	e.ok(e.st.BurstVMsListed(t.Context(), 0, e.now()))
	ask(e, "nothing", 0)

	// No clients for a reason that the state can't know by itself.
	e = newLoopEnv(t, api.BurstOn)
	e.row(burst.Busy, nil)
	_, err = e.st.DB.Exec(`UPDATE state SET value_json = 'broken' WHERE key = ?`, stateBurstInstall)
	e.ok(err)
	if got := ask(e, "unreachable", 0); !slices.Equal(got.Status.Blocked, []string{"clients_failed"}) || e.states() != "deleting delete_all" {
		t.Errorf("blocked %v; %s", got.Status.Blocked, e.states())
	}
	e.ok(e.st.PutState(t.Context(), stateBurstInstall, testInstall))
	if e.srv.passBurst(t.Context()); len(e.status().Blocked) != 0 || len(e.out.vms) != 0 {
		t.Errorf("blocked %v, %d VMs", e.status().Blocked, len(e.out.vms))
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
		if got := post(""); got != "401 wrong_password" {
			t.Errorf("%s without a password: %s", path, got)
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
	const bad = "\u202e"
	dirty := burst.Pool{Org: "ac" + bad + "me", Group: "c" + bad + "i", Labels: []string{"b" + bad + "ig"}}
	e.ok(e.st.PauseBurst(t.Context(), burst.Pause{At: e.now(), Reason: burst.PauseFailures, Pool: &dirty}))
	e.ok(e.st.BurstVMsListed(t.Context(), 40, e.now()))
	e.store(func(b *api.BurstSettings) {
		b.Pools[0].Repos, b.Pools[0].Group, b.Pools[0].Labels = []string{dirty.Org + "/web"}, dirty.Group, dirty.Labels
	})
	for range 40 {
		e.row(burst.Busy, func(r *burst.Row) {
			r.Repo, r.Org, r.Group, r.Labels = "acme/we"+bad+"b", dirty.Org, dirty.Group, slices.Clone(dirty.Labels)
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
	if got["pause"].(map[string]any)["reason"] != "failures" || got["last_list"].(map[string]any)["vms"] != 40.0 {
		t.Errorf("%v, %v", got["pause"], got["last_list"])
	}
	for what, v := range map[string]any{"pause": got["pause"].(map[string]any)["pool"], "pools": got["pools"].([]any)[0], "vms": vms[0]} {
		m := v.(map[string]any)
		for _, key := range []string{"org", "group", "labels", "repo"} {
			if text := fmt.Sprint(m[key]); strings.Contains(text, bad) || m[key] == nil && (key != "repo" || what == "vms") {
				t.Errorf("%s: %s is %q", what, key, text)
			}
		}
	}
	for _, tool := range e.srv.mcpTools() {
		if strings.Contains(tool.Name, "burst") && tool.Name != "burst_status" {
			t.Errorf("a tool changes on-demand VMs: %s", tool.Name)
		}
	}
}
