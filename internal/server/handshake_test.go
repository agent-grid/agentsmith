package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// fixedClock pins the server clock so receipt times can share a second.
type fixedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fixedClock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fixedClock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

func pinClock(e *testEnv) *fixedClock {
	c := &fixedClock{t: time.Now().Truncate(time.Second)}
	e.srv.Now = c.now
	return c
}

// hbBody is a heartbeat as a raw JSON object with protocol_version set to p
// (omitted when p is nil).
func hbBody(t *testing.T, p any, hb api.Heartbeat) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(hb)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	delete(m, "protocol_version")
	if p != nil {
		m["protocol_version"] = p
	}
	return m
}

func enrollBody(token string, p any) map[string]any {
	m := map[string]any{"join_token": token, "host": testHost("build-1")}
	if p != nil {
		m["protocol_version"] = p
	}
	return m
}

func (e *testEnv) rawEnroll(body any) (int, []byte) {
	e.t.Helper()
	resp, out := e.do("POST", "/api/agent/v1/enroll", body, withoutHeader("Origin"))
	return resp.StatusCode, out
}

func TestWindowReason(t *testing.T) {
	if api.ProtocolMin != api.ProtocolVersion-1 {
		t.Fatal("the window is S and S − 1")
	}
	for p, want := range map[int]string{
		api.ProtocolMin - 1:     api.ReasonAgentTooOld,
		api.ProtocolMin:         "",
		api.ProtocolVersion:     "",
		api.ProtocolVersion + 1: api.ReasonAgentTooNew,
	} {
		if got := windowReason(p); got != want {
			t.Errorf("windowReason(%d) = %q, want %q", p, got, want)
		}
	}
	for raw, want := range map[string]int{`0`: 1, `1`: 1, `2`: 2, `7`: 7} {
		got, ok := envelopeProtocol(map[string]json.RawMessage{"protocol_version": json.RawMessage(raw)})
		if !ok || got != want {
			t.Errorf("envelopeProtocol(%s) = %d, %v", raw, got, ok)
		}
	}
	if got, ok := envelopeProtocol(map[string]json.RawMessage{}); !ok || got != 1 {
		t.Errorf("missing protocol_version = %d, %v; want legacy 1", got, ok)
	}
	for _, raw := range []string{`-1`, `1.5`, `1e2`, `"2"`, `null`, `true`, `[]`, `{}`, `99999999999`} {
		if _, ok := envelopeProtocol(map[string]json.RawMessage{"protocol_version": json.RawMessage(raw)}); ok {
			t.Errorf("envelopeProtocol(%s) accepted", raw)
		}
	}
}

func TestProtocolWindowTable(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	hb := api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true}
	type tc struct {
		name string
		p    any
		want int
	}
	cases := []tc{
		{"missing", nil, http.StatusOK},
		{"zero", 0, http.StatusOK},
		{"S-1", api.ProtocolVersion - 1, http.StatusOK},
		{"S", api.ProtocolVersion, http.StatusOK},
		{"S+1", api.ProtocolVersion + 1, http.StatusUpgradeRequired},
		{"S+5", api.ProtocolVersion + 5, http.StatusUpgradeRequired},
	}
	for _, c := range cases {
		code, out := e.heartbeat(er.AgentToken, hbBody(t, c.p, hb))
		if code != c.want {
			t.Errorf("heartbeat %s: %d %s", c.name, code, out)
		}
		jt := e.joinToken(api.JoinTokenRequest{})
		code, out = e.rawEnroll(enrollBody(jt.Token, c.p))
		if code != c.want {
			t.Errorf("enroll %s: %d %s", c.name, code, out)
		}
		if code == http.StatusOK {
			var resp api.EnrollResponse
			_ = json.Unmarshal(out, &resp)
			if resp.Server == nil || *resp.Server != e.srv.serverInfo() {
				t.Errorf("enroll %s: server info %+v", c.name, resp.Server)
			}
		}
		if code == http.StatusUpgradeRequired {
			body := decode[api.UpgradeRequired](t, out)
			if body.Error.Code != "upgrade_required" || body.Reason != api.ReasonAgentTooNew || body.Server != e.srv.serverInfo() {
				t.Errorf("%s: 426 body %+v", c.name, body)
			}
		}
	}
	// The accepted heartbeat reply carries the server object.
	code, out := e.heartbeat(er.AgentToken, hbBody(t, api.ProtocolVersion, hb))
	if code != http.StatusOK {
		t.Fatal(code)
	}
	if resp := decode[api.HeartbeatResponse](t, out); resp.Server == nil || *resp.Server != e.srv.serverInfo() {
		t.Fatalf("heartbeat reply server: %+v", resp.Server)
	}
}

func TestUpgradeRequiredEchoesNothing(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	hb := api.Heartbeat{SentAt: e.now(), Host: testHost("build-1")}
	hb.Host.AgentVersion = "v9.9.9\nINJECTED\x1b[31m"
	body := hbBody(t, 3, hb)
	body["display_name"] = "ECHOED-NAME"
	code, out := e.heartbeat(er.AgentToken, body)
	if code != http.StatusUpgradeRequired {
		t.Fatalf("status %d %s", code, out)
	}
	for _, s := range []string{"INJECTED", "ECHOED", "v9.9.9", "build-1"} {
		if strings.Contains(string(out), s) {
			t.Fatalf("426 body echoes agent input %q: %s", s, out)
		}
	}
	if !strings.Contains(string(out), `"reason":"agent_too_new"`) {
		t.Fatalf("426 body: %s", out)
	}
}

func Test400Versus426(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	for name, body := range map[string]any{
		"not an object":       `[1,2]`,
		"string protocol":     `{"protocol_version":"3"}`,
		"negative protocol":   `{"protocol_version":-1}`,
		"fractional protocol": `{"protocol_version":2.5}`,
		"null protocol":       `{"protocol_version":null}`,
		"truncated":           `{"protocol_version":3`,
	} {
		if code, out := e.heartbeat(er.AgentToken, body); code != http.StatusBadRequest {
			t.Errorf("heartbeat %s: %d %s", name, code, out)
		}
	}
	// Today's decoding runs only after the window: a body whose fields would
	// fail it gets 426 when the protocol is outside the window.
	if code, out := e.heartbeat(er.AgentToken, `{"protocol_version":3,"host":"not an object","samples":{"x":1}}`); code != http.StatusUpgradeRequired {
		t.Errorf("unknown host shape out of window: %d %s", code, out)
	}
	if code, out := e.heartbeat(er.AgentToken, `{"protocol_version":2,"host":"not an object"}`); code != http.StatusBadRequest {
		t.Errorf("unknown host shape in window: %d %s", code, out)
	}
	// Bodies over 256 KiB are refused before the window.
	huge := `{"protocol_version":3,"host":{"hostname":"` + strings.Repeat("x", maxHeartbeatBody) + `"}}`
	if code, _ := e.heartbeat(er.AgentToken, huge); code != http.StatusRequestEntityTooLarge {
		t.Errorf("huge body: %d", code)
	}

	jt := e.joinToken(api.JoinTokenRequest{})
	for name, body := range map[string]any{
		"not an object":      `"asj_x"`,
		"numeric join_token": `{"join_token":5,"protocol_version":2}`,
		"string protocol":    `{"join_token":"` + jt.Token + `","protocol_version":"2"}`,
		"too large":          `{"join_token":"` + jt.Token + `","x":"` + strings.Repeat("x", maxJSONBody) + `"}`,
	} {
		if code, out := e.rawEnroll(body); code != http.StatusBadRequest && code != http.StatusRequestEntityTooLarge {
			t.Errorf("enroll %s: %d %s", name, code, out)
		}
	}
	if code, out := e.rawEnroll(`{"join_token":"` + jt.Token + `","protocol_version":3,"host":[1]}`); code != http.StatusUpgradeRequired {
		t.Errorf("enroll out of window with odd host: %d %s", code, out)
	}
}

func TestBadCredentialIs401WhateverTheProtocol(t *testing.T) {
	e := newTestEnv(t)
	e.mustEnroll()
	for _, p := range []any{nil, 0, 1, 2, 3, "x"} {
		if code, _ := e.heartbeat("asa_TESTTOKENunknown0000", hbBody(t, p, api.Heartbeat{})); code != http.StatusUnauthorized {
			t.Errorf("protocol %v: %d", p, code)
		}
	}
	// An unusable join token is 401 before the window.
	if code, _ := e.rawEnroll(enrollBody("asj_TESTTOKENunknown0000", 3)); code != http.StatusUnauthorized {
		t.Errorf("enroll unknown token out of window: %d", code)
	}
}

func TestEnroll426ConsumesNothing(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	mints := e.fakeRegistration()
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	st.WatchedRepos = []string{"acme/web"}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st)
	jt := e.joinToken(api.JoinTokenRequest{Runner: &api.RunnerSpec{Repo: "acme/web"}})
	var usesBefore int
	if err := e.st.DB.QueryRow(`SELECT uses_left FROM join_tokens`).Scan(&usesBefore); err != nil {
		t.Fatal(err)
	}
	if code, out := e.rawEnroll(enrollBody(jt.Token, api.ProtocolVersion+1)); code != http.StatusUpgradeRequired {
		t.Fatalf("enroll: %d %s", code, out)
	}
	var uses, machines int
	_ = e.st.DB.QueryRow(`SELECT uses_left FROM join_tokens`).Scan(&uses)
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM machines`).Scan(&machines)
	if uses != usesBefore || machines != 0 || mints.Load() != 0 {
		t.Fatalf("426 changed state: uses %d→%d machines %d mints %d", usesBefore, uses, machines, mints.Load())
	}
	// The same token still enrolls inside the window.
	if code, out := e.rawEnroll(enrollBody(jt.Token, api.ProtocolVersion)); code != http.StatusOK {
		t.Fatalf("enroll after 426: %d %s", code, out)
	}
}

// machineState is everything a refused heartbeat must not change.
func machineState(t *testing.T, e *testEnv, id string) string {
	t.Helper()
	var hostname, cpu string
	var cores int
	var seen, sent sql.NullInt64
	if err := e.st.DB.QueryRow(`SELECT hostname, cpu_model, cores, last_seen_at, runners_sent_at FROM machines WHERE id = ?`, id).
		Scan(&hostname, &cpu, &cores, &seen, &sent); err != nil {
		t.Fatal(err)
	}
	var samples int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM samples WHERE machine_id = ?`, id).Scan(&samples)
	rows, err := e.st.DB.Query(`SELECT root_hash, name, listener, busy, last_seen_at FROM runners WHERE machine_id = ? ORDER BY root_hash`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var runners []string
	for rows.Next() {
		var root, name string
		var l, b bool
		var ls int64
		_ = rows.Scan(&root, &name, &l, &b, &ls)
		runners = append(runners, fmt.Sprint(root, name, l, b, ls))
	}
	return fmt.Sprint(hostname, cpu, cores, seen, sent, samples, runners)
}

func TestRefusedHeartbeatStoresOnlyItsRefusal(t *testing.T) {
	e := newTestEnv(t)
	clock := pinClock(e)
	er := e.mustEnroll()
	t0 := clock.now()
	busy := api.Heartbeat{SentAt: t0, Host: testHost("build-1"), RunnersOK: true,
		Samples: []api.Sample{sampleAt(t0, intp(1), intp(1))},
		Runners: []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Name: "build-1-a", Listener: true, Busy: true}}}
	if code, out := e.heartbeat(er.AgentToken, hbBody(t, 2, busy)); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	before := machineState(t, e, er.MachineID)

	t1 := t0.Add(time.Second)
	clock.set(t1)
	refused := busy
	refused.SentAt = t1
	refused.Host = testHost("renamed-host")
	refused.Host.CPUModel = "other cpu"
	refused.Host.AgentVersion = "v9.0.0"
	refused.Samples = []api.Sample{sampleAt(t1, intp(0), intp(0))}
	refused.Runners = nil
	if code, out := e.heartbeat(er.AgentToken, hbBody(t, 3, refused)); code != http.StatusUpgradeRequired {
		t.Fatalf("%d %s", code, out)
	}
	if after := machineState(t, e, er.MachineID); after != before {
		t.Fatalf("refused heartbeat changed state:\n%s\n%s", before, after)
	}
	m, err := e.st.GetMachine(context.Background(), er.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	if m.ProtocolVersion != 3 || m.Host.AgentVersion != "v9.0.0" || m.Rejected == nil ||
		m.Rejected.Reason != api.ReasonAgentTooNew || !m.Rejected.Since.Equal(t1) || !m.Rejected.LastAt.Equal(t1) {
		t.Fatalf("refusal not recorded: %+v %+v", m, m.Rejected)
	}

	// A second refusal keeps since and moves last_at.
	t2 := t1.Add(5 * time.Second)
	clock.set(t2)
	refused.Host.AgentVersion = strings.Repeat("v", maxString+1) // unreadable: the stored version stays
	if code, _ := e.heartbeat(er.AgentToken, hbBody(t, 3, refused)); code != http.StatusUpgradeRequired {
		t.Fatal(code)
	}
	m, _ = e.st.GetMachine(context.Background(), er.MachineID)
	if !m.Rejected.Since.Equal(t1) || !m.Rejected.LastAt.Equal(t2) || m.Host.AgentVersion != "v9.0.0" {
		t.Fatalf("second refusal: %+v %q", m.Rejected, m.Host.AgentVersion)
	}

	// The next accepted heartbeat clears it.
	t3 := t2.Add(time.Second)
	clock.set(t3)
	busy.SentAt = t3
	if code, _ := e.heartbeat(er.AgentToken, hbBody(t, 2, busy)); code != http.StatusOK {
		t.Fatal(code)
	}
	m, _ = e.st.GetMachine(context.Background(), er.MachineID)
	if m.Rejected != nil || m.ProtocolVersion != 2 || m.Host.AgentVersion != testHost("").AgentVersion {
		t.Fatalf("accepted heartbeat did not clear the refusal: %+v %+v", m, m.Rejected)
	}
}

func TestReceiptOrdering(t *testing.T) {
	ctx := context.Background()
	refuse := store.Refusal{ProtocolVersion: 3, Reason: api.ReasonAgentTooNew}
	setup := func(t *testing.T) (*testEnv, *fixedClock, api.EnrollResponse) {
		e := newTestEnv(t)
		clock := pinClock(e)
		er := e.mustEnroll()
		return e, clock, er
	}
	accept := func(t *testing.T, e *testEnv, er api.EnrollResponse, at time.Time) {
		t.Helper()
		if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, at, api.Heartbeat{SentAt: at, Host: testHost("build-1"), ProtocolVersion: 2}); err != nil {
			t.Fatal(err)
		}
	}
	current := func(t *testing.T, e *testEnv, er api.EnrollResponse, now time.Time) (bool, *api.AgentRejection) {
		t.Helper()
		m, err := e.st.GetMachine(ctx, er.MachineID)
		if err != nil {
			t.Fatal(err)
		}
		return m.Current(now), m.Rejected
	}

	t.Run("accept then refuse", func(t *testing.T) {
		e, c, er := setup(t)
		t0 := c.now()
		accept(t, e, er, t0)
		if err := e.st.RecordRefusal(ctx, er.MachineID, t0.Add(time.Second), refuse); err != nil {
			t.Fatal(err)
		}
		if cur, rej := current(t, e, er, t0.Add(time.Second)); cur || rej == nil {
			t.Fatalf("current=%v rejected=%v", cur, rej)
		}
	})
	t.Run("refuse then accept", func(t *testing.T) {
		e, c, er := setup(t)
		t0 := c.now()
		if err := e.st.RecordRefusal(ctx, er.MachineID, t0, refuse); err != nil {
			t.Fatal(err)
		}
		accept(t, e, er, t0.Add(time.Second))
		if cur, rej := current(t, e, er, t0.Add(time.Second)); !cur || rej != nil {
			t.Fatalf("current=%v rejected=%v", cur, rej)
		}
	})
	t.Run("same second, refusal first", func(t *testing.T) {
		e, c, er := setup(t)
		t0 := c.now()
		if err := e.st.RecordRefusal(ctx, er.MachineID, t0, refuse); err != nil {
			t.Fatal(err)
		}
		accept(t, e, er, t0)
		if cur, rej := current(t, e, er, t0); cur || rej == nil {
			t.Fatalf("refusal must win in the same second: current=%v rejected=%v", cur, rej)
		}
		accept(t, e, er, t0.Add(time.Second))
		if cur, rej := current(t, e, er, t0.Add(time.Second)); !cur || rej != nil {
			t.Fatalf("next accepted heartbeat must clear: current=%v rejected=%v", cur, rej)
		}
	})
	t.Run("same second, accept first", func(t *testing.T) {
		e, c, er := setup(t)
		t0 := c.now()
		accept(t, e, er, t0)
		if err := e.st.RecordRefusal(ctx, er.MachineID, t0, refuse); err != nil {
			t.Fatal(err)
		}
		if cur, rej := current(t, e, er, t0); cur || rej == nil {
			t.Fatalf("refusal must win in the same second: current=%v rejected=%v", cur, rej)
		}
	})
	t.Run("refusal received earlier than the last accepted is not recorded", func(t *testing.T) {
		e, c, er := setup(t)
		t0 := c.now()
		accept(t, e, er, t0)
		if err := e.st.RecordRefusal(ctx, er.MachineID, t0.Add(-time.Second), refuse); err != nil {
			t.Fatal(err)
		}
		if cur, rej := current(t, e, er, t0); !cur || rej != nil {
			t.Fatalf("current=%v rejected=%v", cur, rej)
		}
	})
	t.Run("revoke races a refusal", func(t *testing.T) {
		e, c, er := setup(t)
		t0 := c.now()
		if err := e.st.RecordRefusal(ctx, er.MachineID, t0, refuse); err != nil {
			t.Fatal(err)
		}
		if err := e.st.RevokeMachine(ctx, er.MachineID, t0); err != nil {
			t.Fatal(err)
		}
		var reason string
		var since sql.NullInt64
		_ = e.st.DB.QueryRow(`SELECT rejected_reason, rejected_since FROM machines WHERE id = ?`, er.MachineID).Scan(&reason, &since)
		if reason != "" || since.Valid {
			t.Fatal("revoke kept the refusal")
		}
		if err := e.st.RecordRefusal(ctx, er.MachineID, t0.Add(time.Second), refuse); err != store.ErrNotFound {
			t.Fatalf("refusal after revoke: %v", err)
		}
		if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, t0.Add(time.Second), api.Heartbeat{}); err != store.ErrNotFound {
			t.Fatalf("heartbeat after revoke: %v", err)
		}
		if code, _ := e.heartbeat(er.AgentToken, hbBody(t, 3, api.Heartbeat{})); code != http.StatusUnauthorized {
			t.Fatalf("426 path after revoke: %d", code)
		}
	})
}

// allRows dumps every machine and runner row, to prove a read wrote nothing.
func allRows(t *testing.T, e *testEnv) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{`SELECT * FROM machines ORDER BY id`, `SELECT * FROM runners ORDER BY machine_id, root_hash`, `SELECT * FROM join_tokens ORDER BY hash`} {
		rows, err := e.st.DB.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			_ = rows.Scan(ptrs...)
			fmt.Fprintln(&b, vals...)
		}
		rows.Close()
	}
	return b.String()
}

func TestCredentialCheckIsReadOnly(t *testing.T) {
	e := newTestEnv(t)
	clock := pinClock(e)
	er := e.mustEnroll()
	hb := api.Heartbeat{SentAt: clock.now(), Host: testHost("build-1"), RunnersOK: true,
		Runners: []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Name: "build-1-a", Listener: true}}}
	if code, _ := e.heartbeat(er.AgentToken, hbBody(t, 2, hb)); code != http.StatusOK {
		t.Fatal(code)
	}
	if err := e.st.RecordRefusal(context.Background(), er.MachineID, clock.now(), store.Refusal{ProtocolVersion: 3, Reason: api.ReasonAgentTooNew}); err != nil {
		t.Fatal(err)
	}
	clock.set(clock.now().Add(time.Minute))
	before := allRows(t, e)

	resp, out := e.do("GET", "/api/agent/v1/credential", nil, withoutHeader("Origin"), withHeader("Authorization", "Bearer "+er.AgentToken))
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("credential: %d %s", resp.StatusCode, out)
	}
	cc := decode[api.CredentialCheck](t, out)
	if cc.MachineID != er.MachineID || cc.Server != e.srv.serverInfo() {
		t.Fatalf("credential check: %+v", cc)
	}
	for _, auth := range []string{"", "Bearer asa_TESTTOKENunknown0000", er.AgentToken, "Bearer asj_TESTTOKEN"} {
		resp, _ := e.do("GET", "/api/agent/v1/credential", nil, withoutHeader("Origin"), withHeader("Authorization", auth))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth %q: %d", auth[:min(len(auth), 10)], resp.StatusCode)
		}
	}
	if after := allRows(t, e); after != before {
		t.Fatalf("credential check wrote:\n%s\n%s", before, after)
	}
	// Revoked: 401.
	e.login()
	e.mustStatus(http.StatusNoContent, "POST", "/api/ui/machines/"+er.MachineID+"/revoke", api.MachineRevoke{Force: true})
	resp, _ = e.do("GET", "/api/agent/v1/credential", nil, withoutHeader("Origin"), withHeader("Authorization", "Bearer "+er.AgentToken))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked credential: %d", resp.StatusCode)
	}
}

func TestInfoNeedsNoAuthAndNoDist(t *testing.T) {
	e := newTestEnv(t)
	resp, out := e.do("GET", "/api/agent/v1/info", nil, withoutHeader("Origin"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("info: %d %s", resp.StatusCode, out)
	}
	if got := decode[api.ServerInfo](t, out); got != e.srv.serverInfo() || got.ProtocolMin != api.ProtocolVersion-1 {
		t.Fatalf("info: %+v", got)
	}
}

func TestRefusalMakesMachineOfflineEverywhere(t *testing.T) {
	e := newTestEnv(t)
	clock := pinClock(e)
	er := e.mustEnroll()
	e.login()
	t0 := clock.now()
	busy := api.Heartbeat{SentAt: t0, Host: testHost("build-1"), RunnersOK: true,
		Samples: []api.Sample{sampleAt(t0, intp(1), intp(1))},
		Runners: []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Name: "build-1-a", Listener: true, Busy: true}}}
	if code, _ := e.heartbeat(er.AgentToken, hbBody(t, 2, busy)); code != http.StatusOK {
		t.Fatal(code)
	}
	check := func(wantStatus string, wantOnline, wantBusy int, wantRejected bool) {
		t.Helper()
		list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
		if len(list.Items) != 1 {
			t.Fatalf("machines: %+v", list.Items)
		}
		m := list.Items[0]
		if m.Status != wantStatus || m.Runners.Online != wantOnline || m.Runners.Busy != wantBusy || (m.Agent.Rejected != nil) != wantRejected {
			t.Fatalf("machines row: status %s runners %+v rejected %+v", m.Status, m.Runners, m.Agent.Rejected)
		}
		d := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+er.MachineID, nil))
		if d.Status != wantStatus || d.Runners.Online != wantOnline || (d.Agent.Rejected != nil) != wantRejected {
			t.Fatalf("detail: status %s runners %+v", d.Status, d.Runners)
		}
		ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil))
		if ov.Machines.Online != wantOnline || ov.Machines.Busy != wantBusy || ov.Runners.Online != wantOnline || ov.Runners.Busy != wantBusy {
			t.Fatalf("overview: machines %+v runners %+v", ov.Machines, ov.Runners)
		}
		if (ov.Agents.Rejected == 1) != wantRejected {
			t.Fatalf("overview agents: %+v", ov.Agents)
		}
	}
	check(api.MachineBusy, 1, 1, false)

	// Refused one second after a busy heartbeat: offline at once.
	clock.set(t0.Add(time.Second))
	if code, _ := e.heartbeat(er.AgentToken, hbBody(t, 3, busy)); code != http.StatusUpgradeRequired {
		t.Fatal(code)
	}
	check(api.MachineOffline, 0, 0, true)

	// Recovery: the next accepted heartbeat brings it back.
	clock.set(t0.Add(2 * time.Second))
	busy.SentAt = clock.now()
	if code, _ := e.heartbeat(er.AgentToken, hbBody(t, 2, busy)); code != http.StatusOK {
		t.Fatal(code)
	}
	check(api.MachineBusy, 1, 1, false)
}

func TestDriftAndAgentCounts(t *testing.T) {
	old := api.Version
	api.Version = "v0.4.0"
	t.Cleanup(func() { api.Version = old })
	e := newTestEnv(t)
	clock := pinClock(e)
	e.login()
	ctx := context.Background()
	want := map[string]string{}
	ids := map[string]string{}
	for _, v := range []string{"v0.4.0", "v0.3.0", "v0.5.0", "abc1234", "v0.4.0-dirty", "v0.2.0"} {
		er := e.mustEnroll()
		h := testHost("build-" + v)
		h.AgentVersion = v
		if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, clock.now(), api.Heartbeat{SentAt: clock.now(), Host: h, ProtocolVersion: 2}); err != nil {
			t.Fatal(err)
		}
		ids[v] = er.MachineID
	}
	want[ids["v0.4.0"]], want[ids["v0.3.0"]], want[ids["v0.5.0"]] = api.DriftCurrent, api.DriftBehind, api.DriftAhead
	want[ids["abc1234"]], want[ids["v0.4.0-dirty"]], want[ids["v0.2.0"]] = api.DriftUnknown, api.DriftDifferent, api.DriftBehind
	// v0.3.0 is behind and refused: it counts in both.
	if err := e.st.RecordRefusal(ctx, ids["v0.3.0"], clock.now().Add(time.Second), store.Refusal{ProtocolVersion: 1, Reason: api.ReasonAgentTooOld}); err != nil {
		t.Fatal(err)
	}
	// v0.2.0 is revoked: left out of every count.
	if err := e.st.RevokeMachine(ctx, ids["v0.2.0"], clock.now()); err != nil {
		t.Fatal(err)
	}
	list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	for _, m := range list.Items {
		if m.Agent.Drift != want[m.ID] || m.Agent.Version != m.Host.AgentVersion || m.Agent.ProtocolVersion < 1 {
			t.Errorf("%s: agent %+v, want drift %s", m.Host.AgentVersion, m.Agent, want[m.ID])
		}
	}
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil))
	if ov.Agents != (api.AgentCounts{Behind: 1, Ahead: 1, Rejected: 1}) {
		t.Fatalf("agents: %+v", ov.Agents)
	}
}

func TestLegacyMachineReadsAsProtocol1(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	// A legacy agent sends no protocol_version.
	if code, _ := e.heartbeat(er.AgentToken, hbBody(t, nil, api.Heartbeat{SentAt: e.now(), Host: testHost("build-1")})); code != http.StatusOK {
		t.Fatal(code)
	}
	m, _ := e.st.GetMachine(context.Background(), er.MachineID)
	if m.ProtocolVersion != 1 {
		t.Fatalf("protocol %d", m.ProtocolVersion)
	}
}

func TestStartLogsMachinesOutsideWindow(t *testing.T) {
	e := newTestEnv(t)
	logs := e.captureLogs()
	er := e.mustEnroll()
	if _, err := e.st.DB.Exec(`UPDATE machines SET protocol_version = ? WHERE id = ?`, api.ProtocolVersion+1, er.MachineID); err != nil {
		t.Fatal(err)
	}
	rows, _ := e.st.ListMachines(context.Background())
	e.srv.logOutOfWindow(rows)
	if !strings.Contains(logs.String(), er.MachineID) || !strings.Contains(logs.String(), api.ReasonAgentTooNew) {
		t.Fatalf("logs: %s", logs.String())
	}
}
