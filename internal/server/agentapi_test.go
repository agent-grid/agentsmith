package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestEnrollAtomicUnderConcurrency(t *testing.T) {
	e := newTestEnv(t)
	jt := e.joinToken(api.JoinTokenRequest{Uses: 1})
	const n = 16
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body, _ := json.Marshal(api.EnrollRequest{JoinToken: jt.Token, Host: testHost(fmt.Sprintf("build-%d", i))})
			resp, err := http.Post(e.ts.URL+"/api/agent/v1/enroll", "application/json", strings.NewReader(string(body)))
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			codes[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusUnauthorized:
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	var machines int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM machines`).Scan(&machines)
	if ok != 1 || machines != 1 {
		t.Fatalf("successes = %d, machines = %d; want exactly 1", ok, machines)
	}
}

func TestEnrollUsesExpiryAndResponse(t *testing.T) {
	e := newTestEnv(t)
	jt := e.joinToken(api.JoinTokenRequest{Uses: 2, TTLMinutes: 5})
	resp, out := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: jt.Token, DisplayName: "build-a", Host: testHost("h")}, withoutHeader("Origin"))
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("enroll: %d cache=%q %s", resp.StatusCode, resp.Header.Get("Cache-Control"), out)
	}
	er := decode[api.EnrollResponse](t, out)
	if !strings.HasPrefix(er.MachineID, "m_") || !strings.HasPrefix(er.AgentToken, "asa_") || er.Provision != nil {
		t.Fatalf("enroll response: %+v", er)
	}
	m, err := e.st.GetMachine(context.Background(), er.MachineID)
	if err != nil || m.DisplayName != "build-a" || m.Host.Cores != 4 {
		t.Fatalf("stored machine %+v err %v", m, err)
	}
	if code, _ := e.enroll(jt.Token); code != http.StatusOK {
		t.Fatalf("second use: %d", code)
	}
	if code, _ := e.enroll(jt.Token); code != http.StatusUnauthorized {
		t.Fatalf("third use: %d", code)
	}
	jt2 := e.joinToken(api.JoinTokenRequest{TTLMinutes: 5})
	e.advance(6 * time.Minute)
	if code, _ := e.enroll(jt2.Token); code != http.StatusUnauthorized {
		t.Fatalf("expired token: %d", code)
	}
	for _, tok := range []string{"", "asj_TESTTOKENunknown000000", "asa_TESTTOKEN", strings.Repeat("a", 300)} {
		if code, _ := e.enroll(tok); code != http.StatusUnauthorized {
			t.Fatalf("token %q: %d", tok[:min(len(tok), 12)], code)
		}
	}
	// Over-long host strings are rejected (after the token check, §9.1).
	h := testHost(strings.Repeat("x", maxString+1))
	jt3 := e.joinToken(api.JoinTokenRequest{TTLMinutes: 5})
	if resp, _ := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: jt3.Token, Host: h}, withoutHeader("Origin")); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("long hostname: %d", resp.StatusCode)
	}
}

func TestEnrollRunnerSpecFailureKeepsUse(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	st.WatchedRepos = []string{"acme/web"}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st)
	jt := e.joinToken(api.JoinTokenRequest{Runner: &api.RunnerSpec{Repo: "Acme/Web", Labels: []string{"fleet-test"}}})

	// No GitHub token is configured, so minting fails: 502 and the use is kept.
	resp, out := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: jt.Token, Host: testHost("build-1")}, withoutHeader("Origin"))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("enroll with failing mint: %d", resp.StatusCode)
	}
	if eb := decode[api.ErrorResponse](t, out).Error; eb.Code != "bad_gateway" ||
		eb.Message != "GitHub refused to create a runner registration token; the join token was not used" {
		t.Fatalf("502 body: %+v", eb)
	}
	tok, err := e.st.UsableJoinToken(context.Background(), hashToken(jt.Token), e.now())
	if err != nil || tok.UsesLeft != 1 {
		t.Fatalf("use consumed after a mint failure: %+v %v", tok, err)
	}
	var machines int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM machines`).Scan(&machines)
	if machines != 0 {
		t.Fatalf("machine created despite mint failure")
	}

	// Removing the repo from the watch list makes the spec unusable: 403.
	st.WatchedRepos = []string{}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st)
	if resp, _ := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: jt.Token, Host: testHost("build-1")}, withoutHeader("Origin")); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unwatched repo: %d", resp.StatusCode)
	}
}

// Runner-spec join_tokens rows as stored: tagged with the current issuance
// policy, and as written by earlier versions (no tag).
const (
	taggedSpec = `{"repo":"acme/web","count":1,"issued_under":1}`
	legacySpec = `{"repo":"acme/web","count":1}`
)

// fakeRegistration points minting at a fake GitHub and counts registration
// token requests.
func (e *testEnv) fakeRegistration() *atomic.Int32 {
	e.t.Helper()
	var mints atomic.Int32
	fake := testutil.NewServer(e.t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/repos/acme/web/actions/runners/registration-token" {
			mints.Add(1)
			testJSON(e.t, w, github.Registration{Token: "asa_TESTREGISTRATION", Expires: e.now().Add(time.Hour)})
			return
		}
		http.NotFound(w, r)
	}))
	e.t.Cleanup(fake.Close)
	e.srv.jobs.githubBase = fake.URL
	if err := e.st.PutSecret(context.Background(), store.SecretGitHubToken, "asa_TESTTOKEN"); err != nil {
		e.t.Fatal(err)
	}
	return &mints
}

// A stored runner-spec token that lacks the current issuance tag (written by
// an earlier version, possibly multi-use and partly used) or exceeds the
// limits is refused at enroll, before any registration token is minted.
func TestEnrollRefusesBroadRunnerSpecToken(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", validSettings())
	mints := e.fakeRegistration()
	ctx, now := context.Background(), e.now()
	cases := map[string]store.JoinToken{
		"two uses":   {CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute), UsesLeft: 2, RunnerSpecJSON: taggedSpec},
		"61 minutes": {CreatedAt: now, ExpiresAt: now.Add(61 * time.Minute), UsesLeft: 1, RunnerSpecJSON: taggedSpec},
		"seven days": {CreatedAt: now, ExpiresAt: now.Add(7 * 24 * time.Hour), UsesLeft: 1, RunnerSpecJSON: taggedSpec},
		// Originally two uses, one already used, written by an older server
		// after this one started: the timestamps look current.
		"untagged":     {CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute), UsesLeft: 1, RunnerSpecJSON: legacySpec},
		"other policy": {CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute), UsesLeft: 1, RunnerSpecJSON: `{"repo":"acme/web","issued_under":2}`},
		"string tag":   {CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute), UsesLeft: 1, RunnerSpecJSON: `{"repo":"acme/web","issued_under":"1"}`},
		"malformed":    {CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute), UsesLeft: 1, RunnerSpecJSON: `{"repo":`},
	}
	i := 0
	for name, jt := range cases {
		i++
		token := fmt.Sprintf("asj_TESTTOKENbroad%07d", i)
		jt.Hash = hashToken(token)
		if _, err := e.st.CreateJoinToken(ctx, jt); err != nil {
			t.Fatal(err)
		}
		resp, out := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: token, Host: testHost("build-1")}, withoutHeader("Origin"))
		eb := decode[api.ErrorResponse](t, out).Error
		if resp.StatusCode != http.StatusForbidden || eb.Code != "forbidden" ||
			eb.Message != "this join token creates a runner but is not single-use and short-lived; create a new join token" {
			t.Errorf("%s: %d %+v", name, resp.StatusCode, eb)
		}
		if tok, err := e.st.UsableJoinToken(ctx, jt.Hash, now); err != nil || tok.UsesLeft != jt.UsesLeft {
			t.Errorf("%s: use consumed (uses left %d, want %d): %v", name, tok.UsesLeft, jt.UsesLeft, err)
		}
	}
	if n := mints.Load(); n != 0 {
		t.Fatalf("%d registration tokens minted for refused join tokens", n)
	}
	var machines int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM machines`).Scan(&machines)
	if machines != 0 {
		t.Fatalf("machine created from a refused token")
	}

	// Control: a token issued through the API carries the tag, enrolls and
	// reaches the fake GitHub once; the tag stays out of the provision.
	jt := e.joinToken(api.JoinTokenRequest{Runner: &api.RunnerSpec{Repo: "acme/web"}})
	var stored string
	_ = e.st.DB.QueryRow(`SELECT runner_spec_json FROM join_tokens WHERE hash = ?`, hashToken(jt.Token)).Scan(&stored)
	// A runner always gets exactly one role: ci when the request names none.
	if stored != `{"repo":"acme/web","labels":["ci"],"count":1,"issued_under":1}` {
		t.Fatalf("stored spec: %s", stored)
	}
	resp, out := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: jt.Token, Host: testHost("build-1")}, withoutHeader("Origin"))
	if resp.StatusCode != http.StatusOK || mints.Load() != 1 || strings.Contains(string(out), "issued_under") {
		t.Fatalf("tagged runner token: %d, mints %d", resp.StatusCode, mints.Load())
	}
	if er := decode[api.EnrollResponse](t, out); er.Provision == nil || er.Provision.Repo != "acme/web" || er.Provision.Count != 1 {
		t.Fatalf("provision: %+v", er.Provision)
	}

	// The same broad shape without a runner spec still enrolls.
	plain := "asj_TESTTOKENplain0000000"
	if _, err := e.st.CreateJoinToken(ctx, store.JoinToken{Hash: hashToken(plain), CreatedAt: now, ExpiresAt: now.Add(7 * 24 * time.Hour), UsesLeft: 50}); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.enroll(plain); code != http.StatusOK {
		t.Fatalf("plain broad token: %d", code)
	}
}

// Every start removes runner-spec join tokens without the current issuance
// tag, whatever their timestamps: a two-use legacy token that already
// enrolled once (uses_left 1), and one an older server wrote after this
// version first started. Tagged and plain tokens survive restarts.
func TestRunnerJoinPolicyUpgrade(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, dbFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	put := func(token string, jt store.JoinToken) {
		t.Helper()
		jt.Hash = hashToken(token)
		if _, err := st.CreateJoinToken(ctx, jt); err != nil {
			t.Fatal(err)
		}
	}
	usable := func(token string) bool {
		_, err := st.UsableJoinToken(ctx, hashToken(token), now)
		return err == nil
	}
	start := func() *Server {
		t.Helper()
		srv, err := New(Config{DataDir: dir, Listen: "127.0.0.1:7878", PublicURL: "http://127.0.0.1:7878"}, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
	const legacy, tagged, plain, late = "asj_TESTTOKENlegacy000000", "asj_TESTTOKENtagged000000", "asj_TESTTOKENplain0000000", "asj_TESTTOKENlate00000000"
	put(legacy, store.JoinToken{CreatedAt: now, ExpiresAt: now.Add(20 * time.Minute), UsesLeft: 1, RunnerSpecJSON: legacySpec})
	put(tagged, store.JoinToken{CreatedAt: now, ExpiresAt: now.Add(time.Hour), UsesLeft: 1, RunnerSpecJSON: taggedSpec})
	put(plain, store.JoinToken{CreatedAt: now, ExpiresAt: now.Add(time.Hour), UsesLeft: 3})

	srv := start()
	if usable(legacy) || !usable(tagged) || !usable(plain) {
		t.Fatalf("after first start: legacy %v tagged %v plain %v", usable(legacy), usable(tagged), usable(plain))
	}

	// An older server still running writes another untagged token: enroll
	// refuses it without contacting GitHub, and the next start removes it.
	put(late, store.JoinToken{CreatedAt: now.Add(time.Minute), ExpiresAt: now.Add(30 * time.Minute), UsesLeft: 1, RunnerSpecJSON: legacySpec})
	e := &testEnv{t: t, srv: srv, st: st}
	srv.Now = e.now
	e.ts = httptest.NewServer(srv.Handler())
	defer e.ts.Close()
	srv.Cfg.Listen = e.ts.Listener.Addr().String()
	e.client = &http.Client{}
	if err := st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	mints := e.fakeRegistration()
	if code, _ := e.enroll(late); code != http.StatusForbidden || mints.Load() != 0 {
		t.Fatalf("late untagged token: %d, mints %d", code, mints.Load())
	}
	start()
	if usable(late) || !usable(tagged) || !usable(plain) {
		t.Fatalf("after restart: late %v tagged %v plain %v", usable(late), usable(tagged), usable(plain))
	}
	if code, _ := e.enroll(tagged); code != http.StatusOK || mints.Load() != 1 {
		t.Fatalf("tagged token after restart: %d, mints %d", code, mints.Load())
	}
}

func TestHeartbeatAuthAndBounds(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	now := e.now()
	ok := api.Heartbeat{SentAt: now, Host: testHost("build-1"), RunnersOK: true}
	if code, out := e.heartbeat(er.AgentToken, ok); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	if code, _ := e.heartbeat("asa_TESTTOKENunknown0000", ok); code != http.StatusUnauthorized {
		t.Fatalf("unknown credential: %d", code)
	}
	if resp, _ := e.do("POST", "/api/agent/v1/heartbeat", ok, withoutHeader("Origin")); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no credential: %d", resp.StatusCode)
	}
	if resp, _ := e.do("POST", "/api/agent/v1/heartbeat", ok, withHeader("Authorization", er.AgentToken)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("credential without Bearer: %d", resp.StatusCode)
	}

	bad := map[string]func(*api.Heartbeat){
		"too many samples": func(h *api.Heartbeat) { h.Samples = make([]api.Sample, maxSamples+1) },
		"too many runners": func(h *api.Heartbeat) {
			for i := 0; i <= maxRunners; i++ {
				h.Runners = append(h.Runners, api.RunnerState{RootHash: fmt.Sprintf("%012x", i)})
			}
		},
		"long host string": func(h *api.Heartbeat) { h.Host.CPUModel = strings.Repeat("c", maxString+1) },
		"long runner name": func(h *api.Heartbeat) {
			h.Runners = []api.RunnerState{{RootHash: "abcabcabcabc", Name: strings.Repeat("n", maxString+1)}}
		},
		"long runner label": func(h *api.Heartbeat) {
			h.Runners = []api.RunnerState{{RootHash: "abcabcabcabc", Labels: []string{strings.Repeat("l", maxString+1)}}}
		},
		"missing root hash": func(h *api.Heartbeat) { h.Runners = []api.RunnerState{{Name: "x"}} },
	}
	for name, mutate := range bad {
		hb := ok
		hb.Runners, hb.Samples = nil, nil
		mutate(&hb)
		if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	// Exactly at the bounds is fine.
	hb := ok
	for i := 0; i < maxSamples; i++ {
		hb.Samples = append(hb.Samples, sampleAt(now.Add(-time.Duration(i)*10*time.Second), intp(1), intp(0)))
	}
	if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("120 samples: %d %s", code, out)
	}
	// Bodies over 256 KiB are refused.
	huge := `{"sent_at":"` + now.Format(time.RFC3339) + `","host":{"hostname":"` + strings.Repeat("x", maxHeartbeatBody) + `"}}`
	if code, _ := e.heartbeat(er.AgentToken, huge); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge body: %d", code)
	}
}

func TestHeartbeatSnapshotSemantics(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	t0 := e.now()
	a := api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "build-1-a", Scope: "acme/web", GitHubRunnerID: 11, Listener: true}
	b := api.RunnerState{RootHash: "bbbbbbbbbbbb", Name: "build-1-b", Scope: "acme/web", Listener: true, Busy: true, Managed: true, Labels: []string{"fleet-test"}}
	send := func(sent time.Time, ok bool, runners ...api.RunnerState) {
		t.Helper()
		hb := api.Heartbeat{SentAt: sent, Host: testHost("build-1"), RunnersOK: ok, Runners: runners}
		if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	send(t0, true, a, b)
	if n := e.runnerCount(er.MachineID); n != 2 {
		t.Fatalf("runners = %d, want 2", n)
	}
	// runners_ok false keeps the set, whatever the list says.
	send(t0.Add(10*time.Second), false)
	if n := e.runnerCount(er.MachineID); n != 2 {
		t.Fatalf("runners_ok=false changed the set: %d", n)
	}
	// A new snapshot replaces the set.
	send(t0.Add(20*time.Second), true, a)
	if n := e.runnerCount(er.MachineID); n != 1 {
		t.Fatalf("snapshot did not replace: %d", n)
	}
	// A snapshot older than the stored one is ignored, but the heartbeat
	// still updates liveness and samples.
	e.advance(time.Minute)
	stale := api.Heartbeat{SentAt: t0.Add(15 * time.Second), Host: testHost("build-1"), RunnersOK: true,
		Runners: []api.RunnerState{a, b}, Samples: []api.Sample{sampleAt(e.now(), intp(1), intp(0))}}
	if code, _ := e.heartbeat(er.AgentToken, stale); code != http.StatusOK {
		t.Fatal(code)
	}
	if n := e.runnerCount(er.MachineID); n != 1 {
		t.Fatalf("stale snapshot applied: %d", n)
	}
	m, _ := e.st.GetMachine(context.Background(), er.MachineID)
	if m.LastSeenAt == nil || e.now().Sub(*m.LastSeenAt) > 2*time.Second {
		t.Fatalf("stale heartbeat did not update last_seen_at: %v", m.LastSeenAt)
	}
	if s, _ := e.st.LatestSample(context.Background(), er.MachineID); s == nil {
		t.Fatal("stale heartbeat's sample dropped")
	}
	// Duplicate root hashes: last one wins.
	a2 := a
	a2.Busy = true
	send(e.now(), true, a, a2)
	runners, _ := e.st.ListRunners(context.Background(), er.MachineID)
	if len(runners) != 1 || !runners[0].Busy {
		t.Fatalf("duplicate roots: %+v", runners)
	}
}

// TestRunnerChangeDetection checks the change detection that decides when
// the heartbeat calls onRunnersChanged (a seam the jobs half implements).
func TestRunnerChangeDetection(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	ctx := context.Background()
	a := api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "build-1-a", Scope: "acme/web", Listener: true}
	apply := func(sent time.Time, rs ...api.RunnerState) store.HeartbeatResult {
		t.Helper()
		res, err := e.st.ApplyHeartbeat(ctx, er.MachineID, e.now(), api.Heartbeat{SentAt: sent, Host: testHost("build-1"), RunnersOK: true, Runners: rs})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	t0 := e.now()
	if !apply(t0, a).RunnersChanged {
		t.Fatal("new runner not reported as a change")
	}
	a.Busy = true
	if apply(t0.Add(time.Second), a).RunnersChanged {
		t.Fatal("busy flip reported as a change")
	}
	a.GitHubRunnerID = 42
	if !apply(t0.Add(2*time.Second), a).RunnersChanged {
		t.Fatal("github id change not reported")
	}
	a.Name = "renamed"
	if !apply(t0.Add(3*time.Second), a).RunnersChanged {
		t.Fatal("rename not reported")
	}
	if res := apply(t0.Add(time.Second), a); res.SnapshotApplied || res.RunnersChanged {
		t.Fatalf("stale snapshot: %+v", res)
	}
}

func TestHeartbeatSamples(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	now := e.now().Truncate(time.Second)
	hb := api.Heartbeat{SentAt: now, Host: testHost("build-1"), Samples: []api.Sample{
		sampleAt(now.Add(6*time.Minute), intp(1), intp(1)),   // too far in the future: dropped
		sampleAt(now.Add(4*time.Minute), intp(1), intp(1)),   // within +5 min: kept at its own time
		sampleAt(now.Add(-8*24*time.Hour), intp(1), intp(1)), // older than 7 days: dropped
		sampleAt(now.Add(-time.Hour), nil, nil),              // discovery failed: NULL counts
		sampleAt(now.Add(-time.Hour), intp(9), intp(9)),      // duplicate time: ignored
		sampleAt(now.Add(-6*24*time.Hour), intp(2), intp(1)), // old but within 7 days: kept
	}}
	if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	rows, err := e.st.DB.Query(`SELECT t, runners_online FROM samples WHERE machine_id = ? ORDER BY t`, er.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		t      int64
		online *int
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.t, &r.online); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if len(got) != 3 {
		t.Fatalf("stored %d samples, want 3: %+v", len(got), got)
	}
	if got[0].t != now.Add(-6*24*time.Hour).Unix() || got[1].t != now.Add(-time.Hour).Unix() || got[2].t != now.Add(4*time.Minute).Unix() {
		t.Fatalf("sample times not kept as sent: %+v", got)
	}
	if got[1].online != nil {
		t.Fatalf("nil runner counts not stored as NULL")
	}
}

func TestUtilization(t *testing.T) {
	u := func(ts int64, on, busy *int) store.UtilSample { return store.UtilSample{T: ts, Online: on, Busy: busy} }
	if utilization(nil) != nil {
		t.Fatal("no samples should be null")
	}
	if utilization([]store.UtilSample{u(0, intp(0), intp(0))}) != nil {
		t.Fatal("no online runners should be null")
	}
	// First sample 10 s, then gaps capped at 30 s, null-count samples skipped.
	got := utilization([]store.UtilSample{
		u(0, intp(2), intp(2)),    // 10 s: busy 20, online 20
		u(10, nil, nil),           // skipped
		u(20, intp(2), intp(0)),   // gap 20 s: busy 0, online 40
		u(1000, intp(2), intp(1)), // gap capped at 30 s: busy 30, online 60
	})
	want := 50.0 / 120.0 * 100
	if got == nil || *got < want-1e-9 || *got > want+1e-9 {
		t.Fatalf("utilization = %v, want %v", got, want)
	}
}

func TestHourlySparks(t *testing.T) {
	const gib = 1 << 30
	samples := []store.UtilSample{
		{T: 0, CPUPct: 10, MemUsed: 2 * gib, DiskUsed: 10, DiskTotal: 100},
		// Different disk totals in one hour: per-sample % averages to 30,
		// summed bytes would give 160/400 = 40.
		{T: 10, CPUPct: 30, MemUsed: 4 * gib, DiskUsed: 150, DiskTotal: 300},
		// 3600-7199 has no samples: left out of every series.
		{T: 7200, CPUPct: 50, MemUsed: 8 * gib, DiskUsed: 50, DiskTotal: 100},
	}
	sp := hourlySparks(samples, 8*gib)
	wantT := []time.Time{time.Unix(0, 0).UTC(), time.Unix(7200, 0).UTC()}
	if len(sp.T) != 2 || !sp.T[0].Equal(wantT[0]) || !sp.T[1].Equal(wantT[1]) {
		t.Fatalf("hours = %v", sp.T)
	}
	if !slices.Equal(sp.CPU, []float64{20, 50}) || !slices.Equal(sp.Mem, []float64{37.5, 100}) || !slices.Equal(sp.Disk, []float64{30, 50}) {
		t.Fatalf("sparks = %+v", sp)
	}
	// Unknown memory total or a sample without a disk total: that series is
	// empty, the others stay aligned with T.
	samples[1].DiskTotal = 0
	sp = hourlySparks(samples, 0)
	if len(sp.T) != 2 || len(sp.CPU) != 2 || len(sp.Mem) != 0 || len(sp.Disk) != 0 {
		t.Fatalf("sparks = %+v", sp)
	}
	// No samples: empty, non-nil series (JSON [] not null).
	sp = hourlySparks(nil, gib)
	if sp.T == nil || sp.CPU == nil || sp.Mem == nil || sp.Disk == nil || len(sp.T) != 0 {
		t.Fatalf("empty sparks = %+v", sp)
	}
}

func TestRevoke(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	hb := api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true,
		Runners: []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Name: "build-1-a", Listener: true}}}
	if code, _ := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatal(code)
	}
	e.mustStatus(http.StatusNoContent, "POST", "/api/ui/machines/"+er.MachineID+"/revoke", api.MachineRevoke{Force: true})
	if code, _ := e.heartbeat(er.AgentToken, hb); code != http.StatusUnauthorized {
		t.Fatalf("heartbeat after revoke: %d", code)
	}
	list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	if len(list.Items) != 0 {
		t.Fatalf("revoked machine listed: %+v", list.Items)
	}
	e.mustStatus(http.StatusNotFound, "GET", "/api/ui/machines/"+er.MachineID, nil)
	e.mustStatus(http.StatusNotFound, "POST", "/api/ui/machines/"+er.MachineID+"/revoke", api.MachineRevoke{Force: true})
	e.mustStatus(http.StatusNotFound, "PATCH", "/api/ui/machines/"+er.MachineID, api.MachinePatch{DisplayName: "x"})
	if n := e.runnerCount(er.MachineID); n != 0 {
		t.Fatalf("runners kept after revoke: %d", n)
	}
	var tokenHash *string
	_ = e.st.DB.QueryRow(`SELECT token_hash FROM machines WHERE id = ?`, er.MachineID).Scan(&tokenHash)
	if tokenHash != nil {
		t.Fatal("credential hash kept after revoke")
	}
}

func TestJanitor(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	ctx := context.Background()
	now := e.now()
	_, err := e.st.ApplyHeartbeat(ctx, er.MachineID, now, api.Heartbeat{SentAt: now, Host: testHost("b"),
		Samples: []api.Sample{sampleAt(now.Add(-7*24*time.Hour+time.Minute), intp(1), intp(0)), sampleAt(now, intp(1), intp(0))}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = e.st.CreateJoinToken(ctx, store.JoinToken{Hash: "expired", CreatedAt: now, ExpiresAt: now.Add(time.Minute), UsesLeft: 1})
	e.advance(2 * time.Minute) // the old sample is now older than 7 days; the token expired
	e.srv.runJanitor(ctx)
	var samples, tokens, sessions int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM samples`).Scan(&samples)
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM join_tokens`).Scan(&tokens) // the used-up enroll token goes too
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	if samples != 1 || tokens != 0 || sessions != 1 {
		t.Fatalf("after janitor: samples=%d tokens=%d sessions=%d", samples, tokens, sessions)
	}
	e.advance(sessionTTL)
	e.srv.runJanitor(ctx)
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	if sessions != 0 {
		t.Fatalf("expired session kept")
	}
}

func TestEnrollExpiryCheckedAtWrite(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := e.now()
	hash := hashToken("asj_TESTTOKENexpiry000000")
	if _, err := e.st.CreateJoinToken(ctx, store.JoinToken{Hash: hash, CreatedAt: now, ExpiresAt: now.Add(time.Minute), UsesLeft: 1}); err != nil {
		t.Fatal(err)
	}
	// Usable when checked before the write...
	if _, err := e.st.UsableJoinToken(ctx, hash, now); err != nil {
		t.Fatal(err)
	}
	// ...but the clock read inside the write transaction is past expiry.
	late := func() time.Time { return now.Add(2 * time.Minute) }
	err := e.st.EnrollMachine(ctx, hash, late, store.NewMachine{ID: "m_late", DisplayName: "build-1", TokenHash: "x"})
	if !errors.Is(err, store.ErrJoinToken) {
		t.Fatalf("enroll after expiry: %v", err)
	}
	if tok, err := e.st.UsableJoinToken(ctx, hash, now); err != nil || tok.UsesLeft != 1 {
		t.Fatalf("use consumed: %+v %v", tok, err)
	}
}

func TestHeartbeatIgnoresRunnersWhenNotOK(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	now := e.now()
	bogus := []api.RunnerState{{Name: strings.Repeat("n", maxString+1)}, {RootHash: ""}}
	hb := api.Heartbeat{SentAt: now, Host: testHost("build-1"), RunnersOK: false, Runners: bogus,
		Samples: []api.Sample{sampleAt(now, intp(1), intp(0))}}
	if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("runners_ok=false with junk runners: %d %s", code, out)
	}
	if s, _ := e.st.LatestSample(context.Background(), er.MachineID); s == nil {
		t.Fatal("sample dropped")
	}
	// The count bound still applies.
	hb.Runners = make([]api.RunnerState, maxRunners+1)
	if code, _ := e.heartbeat(er.AgentToken, hb); code != http.StatusBadRequest {
		t.Fatalf("too many ignored runners: %d", code)
	}
}

func TestLivenessNeverMovesBackwards(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	ctx := context.Background()
	t1 := e.now().Truncate(time.Second)
	newer := testHost("build-1")
	newer.AgentVersion = "0.0.2"
	if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, t1, api.Heartbeat{SentAt: t1, Host: newer}); err != nil {
		t.Fatal(err)
	}
	// An earlier receipt that commits later keeps neither its time nor its host facts.
	older := testHost("build-1")
	older.AgentVersion = "0.0.1"
	if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, t1.Add(-20*time.Second), api.Heartbeat{SentAt: t1, Host: older,
		Samples: []api.Sample{sampleAt(t1.Add(-20*time.Second), intp(1), intp(0))}}); err != nil {
		t.Fatal(err)
	}
	m, _ := e.st.GetMachine(ctx, er.MachineID)
	if m.LastSeenAt == nil || !m.LastSeenAt.Equal(t1) || m.Host.AgentVersion != "0.0.2" {
		t.Fatalf("liveness/host moved backwards: %v %q", m.LastSeenAt, m.Host.AgentVersion)
	}
	if s, _ := e.st.LatestSample(ctx, er.MachineID); s == nil {
		t.Fatal("the late heartbeat's sample was dropped")
	}
	// A revoked machine still fails, even for an old receipt.
	if err := e.st.RevokeMachine(ctx, er.MachineID, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, t1.Add(-time.Minute), api.Heartbeat{SentAt: t1}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoked: %v", err)
	}
}

func TestHeartbeatNumbersSanitised(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	now := e.now().Truncate(time.Second)
	wild := api.Sample{T: now, CPUPct: 1e308, Load1: new(float64(-5)), Load5: new(float64(1e300)), Load15: new(float64(2)), MemUsed: 1 << 63, SwapUsed: 1, DiskTotal: 1 << 62, DiskUsed: 1,
		RunnersOnline: intp(2), RunnersBusy: intp(9)}
	neg := api.Sample{T: now.Add(-10 * time.Second), CPUPct: -3, RunnersOnline: intp(1 << 30), RunnersBusy: intp(1)}
	h := testHost("build-1")
	h.MemTotal = 1 << 63
	if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: now, Host: h, Samples: []api.Sample{neg, wild}}); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	s, _ := e.st.LatestSample(context.Background(), er.MachineID)
	if s.CPUPct != 100 || *s.Load1 != 0 || *s.Load5 != maxLoad || *s.Load15 != 2 || s.MemUsed != maxBytes || s.DiskTotal != maxBytes || *s.RunnersBusy != 2 {
		t.Fatalf("not clamped: %+v busy=%d", s, *s.RunnersBusy)
	}
	// The fleet responses stay valid JSON inside the contract.
	e.login()
	list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	m := list.Items[0]
	if m.UtilizationPct == nil || *m.UtilizationPct < 0 || *m.UtilizationPct > 100 {
		t.Fatalf("utilization %v", m.UtilizationPct)
	}
	for _, series := range [][]float64{m.CPUSpark, m.MemSpark, m.DiskSpark} {
		for _, v := range series {
			if v < 0 || v > 100 {
				t.Fatalf("spark %v", series)
			}
		}
	}
	// neg has no disk total, so the disk series is empty; the rest align.
	if len(m.SparkT) != len(m.CPUSpark) || len(m.MemSpark) != len(m.CPUSpark) || len(m.DiskSpark) != 0 {
		t.Fatalf("spark lengths t=%d cpu=%d mem=%d disk=%d", len(m.SparkT), len(m.CPUSpark), len(m.MemSpark), len(m.DiskSpark))
	}
	e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+er.MachineID+"?window=1h", nil)
}

func TestPanicAndMintLogsCarryNoPayload(t *testing.T) {
	e := newTestEnv(t)
	logs := e.captureLogs()
	const sentinel = "SENTINEL-panic-payload-7f3a"
	e.srv.mux.HandleFunc("GET /test-panic", func(http.ResponseWriter, *http.Request) { panic(sentinel) })
	resp, out := e.do("GET", "/test-panic", nil)
	if resp.StatusCode != http.StatusInternalServerError || decode[api.ErrorResponse](t, out).Error.Code != "internal" {
		t.Fatalf("panic response: %d %s", resp.StatusCode, out)
	}
	if l := logs.String(); !strings.Contains(l, "panic serving request") || !strings.Contains(l, "/test-panic") || strings.Contains(l, sentinel) {
		t.Fatalf("panic log:\n%s", l)
	}

	// Whatever the mint seam returns stays out of the log and the response.
	_, _, mintErr := e.srv.mintRegistrationToken(context.Background(), "acme/web")
	if mintErr == nil {
		t.Skip("mint succeeds without a GitHub token; nothing to assert")
	}
	e.login()
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	st.WatchedRepos = []string{"acme/web"}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st)
	jt := e.joinToken(api.JoinTokenRequest{Runner: &api.RunnerSpec{Repo: "acme/web"}})
	resp, out = e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: jt.Token, Host: testHost("build-1")}, withoutHeader("Origin"))
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(out), mintErr.Error()) {
		t.Fatalf("mint failure response: %d", resp.StatusCode)
	}
	if l := logs.String(); !strings.Contains(l, "category=github_mint") || strings.Contains(l, mintErr.Error()) {
		t.Fatalf("mint log carries the upstream error:\n%s", l)
	}
}

// The 24 h sparkline window ends at the request time: samples a heartbeat
// stores ahead of the server clock (up to store.SampleMaxFuture) stay out.
func TestSparkWindowExcludesFutureSamples(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	now := e.now().Truncate(time.Second)
	at := func(d time.Duration, cpu float64) api.Sample {
		s := sampleAt(now.Add(d), intp(1), intp(0))
		s.CPUPct = cpu
		return s
	}
	hb := api.Heartbeat{SentAt: now, Host: testHost("build-1"), RunnersOK: true, Samples: []api.Sample{
		at(-24*time.Hour-time.Second, 1), // just before the window
		at(-24*time.Hour, 2),             // first second of the window
		at(0, 10),                        // now
		at(time.Minute, 3),               // ahead (a minute, so the later UI request's clock never reaches it)
		at(4*time.Minute, 90),            // ahead, still accepted by ingest
	}}
	if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	got, err := e.st.UtilSamples(context.Background(), er.MachineID, now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	var cpus []float64
	for _, s := range got {
		cpus = append(cpus, s.CPUPct)
	}
	if !slices.Equal(cpus, []float64{2, 10}) {
		t.Fatalf("window [now-24h, now] = %v, want [2 10]", cpus)
	}

	e.login()
	list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	m := list.Items[0]
	if len(m.CPUSpark) == 0 || m.CPUSpark[len(m.CPUSpark)-1] != 10 {
		t.Fatalf("cpu spark %v: the latest hour should average only the sample at now", m.CPUSpark)
	}
	for _, h := range m.SparkT {
		if h.After(e.now()) {
			t.Fatalf("spark hour %v is in the future", h)
		}
	}
}

// A root agent says so in its host facts, so Add machine can tell the admin
// it only observes runners; the last heartbeat decides.
func TestHostRunsAsRootIsReported(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	rootOf := func() bool {
		t.Helper()
		list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
		for _, m := range list.Items {
			if m.ID == er.MachineID {
				return m.Host.RunsAsRoot
			}
		}
		t.Fatal("machine not listed")
		return false
	}
	if rootOf() {
		t.Fatal("a new machine reads as root before any heartbeat says so")
	}
	h := testHost("build-1")
	h.RunsAsRoot = true
	if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now(), Host: h, RunnersOK: true}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	if !rootOf() {
		t.Fatal("runs_as_root not reported")
	}
	h.RunsAsRoot = false
	if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now().Add(time.Second), Host: h, RunnersOK: true}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	if rootOf() {
		t.Fatal("runs_as_root stuck after the agent moved off root")
	}
}

// A join token issued before capability runners whose labels the rules now
// refuse (free text, a release word, two roles, no default labels, a repo's
// name) is refused at enroll with a clear message, before the machine
// enrolls or any registration token is minted (SPEC.md §3.2).
func TestEnrollRefusesOldRunnerLabels(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", validSettings())
	mints := e.fakeRegistration()
	ctx, now := context.Background(), e.now()
	for i, spec := range []string{
		`{"repo":"acme/web","labels":["gpu.big_1"],"count":1,"issued_under":1}`,
		`{"repo":"acme/web","labels":["release-mac"],"count":1,"issued_under":1}`,
		`{"repo":"acme/web","labels":["overflow-ci","spare-ci"],"count":1,"issued_under":1}`,
		`{"repo":"acme/web","labels":["as-x"],"no_default_labels":true,"count":1,"issued_under":1}`,
		`{"repo":"acme/web","labels":["size-s"],"no_default_labels":true,"count":1,"issued_under":1}`,
		`{"repo":"acme/web","labels":["web"],"count":1,"issued_under":1}`,
	} {
		token := fmt.Sprintf("asj_TESTTOKENlabels%06d", i)
		jt := store.JoinToken{Hash: hashToken(token), CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute), UsesLeft: 1, RunnerSpecJSON: spec}
		if _, err := e.st.CreateJoinToken(ctx, jt); err != nil {
			t.Fatal(err)
		}
		resp, out := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: token, Host: testHost("build-1")}, withoutHeader("Origin"))
		eb := decode[api.ErrorResponse](t, out).Error
		if resp.StatusCode != http.StatusForbidden || !strings.HasPrefix(eb.Message, "this join token's runner labels are no longer allowed") ||
			!strings.HasSuffix(eb.Message, "create a new join token") {
			t.Errorf("%s: %d %+v", spec, resp.StatusCode, eb)
		}
	}
	var machines int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM machines`).Scan(&machines)
	if machines != 0 || mints.Load() != 0 {
		t.Fatalf("machines %d, mints %d", machines, mints.Load())
	}
}

func TestHeartbeatObservedRunnerExposure(t *testing.T) {
	e := newTestEnv(t)
	enrolled := e.mustEnroll()
	host := testHost("build-1")
	host.OS = "windows"
	runner := api.RunnerState{RootHash: "aaaaaaaaaaaa", Exposed: []string{api.ExposedWrite, api.ExposedUnknown}}
	now := e.now()
	protocol := api.ProtocolMin
	send := func(complete bool, want ...string) {
		t.Helper()
		hb := api.Heartbeat{ProtocolVersion: protocol, SentAt: now, Host: host, RunnersOK: complete, Runners: []api.RunnerState{runner}}
		if status, body := e.heartbeat(enrolled.AgentToken, hb); status != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", status, body)
		}
		rows, err := e.st.ListRunners(t.Context(), enrolled.MachineID)
		if err != nil || len(rows) != 1 || rows[0].RootHash != runner.RootHash || !slices.Equal(rows[0].Exposed, want) {
			t.Fatalf("reported exposure did not persist as expected: %v, error = %v", rows, err)
		}
		detail := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+enrolled.MachineID, nil))
		if len(detail.RunnerList) != 1 || !slices.Equal(detail.RunnerList[0].Exposed, want) {
			t.Fatal("UI API lost flagged runner")
		}
		now = now.Add(time.Second)
	}
	attention := func() []mcp.AttentionItem {
		t.Helper()
		att, err := e.srv.attention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var out []mcp.AttentionItem
		for _, it := range att.Items {
			if it.Kind == mcp.KindObservedRunnerExposed {
				out = append(out, it)
			}
		}
		return out
	}

	send(true, api.ExposedWrite, api.ExposedUnknown)
	runner.Exposed = []string{api.ExposedUnknown}
	send(true, api.ExposedUnknown) // older agent, current server
	protocol = api.ProtocolVersion
	send(true, api.ExposedUnknown) // unchanged wire shape for current agent
	items := attention()
	if len(items) != 1 || items[0].Severity != mcp.SeverityWarning || items[0].Subject.Runner != runner.RootHash ||
		items[0].Subject.Machine == nil || items[0].Subject.Machine.ID != enrolled.MachineID ||
		!slices.Equal(items[0].Evidence.ExposedCodes, runner.Exposed) {
		t.Fatalf("attention items = %+v", items)
	}
	runner.Exposed = nil
	send(false, api.ExposedUnknown) // an incomplete snapshot keeps the last codes
	send(true)                      // a complete one clears them
	if items := attention(); len(items) != 0 {
		t.Fatalf("a cleared runner is still reported: %+v", items)
	}

	// Codes are fixed, distinct and ordered, for observed Windows runners only.
	for _, bad := range []struct {
		os      string
		managed bool
		codes   []string
	}{
		{"windows", false, []string{"readable"}},
		{"windows", false, []string{api.ExposedUnknown, api.ExposedWrite}},
		{"windows", false, []string{api.ExposedWrite, api.ExposedWrite}},
		{"windows", true, []string{api.ExposedWrite}},
		{"linux", false, []string{api.ExposedWrite}},
	} {
		h := testHost("build-1")
		h.OS = bad.os
		r := api.RunnerState{RootHash: "aaaaaaaaaaaa", Managed: bad.managed, Exposed: bad.codes}
		hb := api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Runners: []api.RunnerState{r}}
		if status, _ := e.heartbeat(enrolled.AgentToken, hb); status != http.StatusBadRequest {
			t.Errorf("%+v accepted: %d", bad, status)
		}
		now = now.Add(time.Second)
	}
}

// An unknown-only runner couldn't be checked, which is not an exposure; any
// write or credentials_read code keeps the exposure words (SPEC.md §3.6).
func TestObservedRunnerExposedSummary(t *testing.T) {
	e := newTestEnv(t)
	enrolled := e.mustEnroll()
	host := testHost("build-1")
	host.OS = "windows"
	exposed := "An observed runner on machine " + enrolled.MachineID + " has files a job could change or read, or that could not be checked."
	unchecked := "An observed runner on machine " + enrolled.MachineID + " couldn't be checked (usually no read access)."
	now := e.now()
	for _, tc := range []struct {
		codes []string
		want  string
	}{
		{[]string{api.ExposedUnknown}, unchecked},
		{[]string{api.ExposedWrite}, exposed},
		{[]string{api.ExposedCredentialsRead}, exposed},
		{[]string{api.ExposedWrite, api.ExposedCredentialsRead}, exposed},
		{[]string{api.ExposedWrite, api.ExposedUnknown}, exposed},
		{[]string{api.ExposedCredentialsRead, api.ExposedUnknown}, exposed},
		{[]string{api.ExposedWrite, api.ExposedCredentialsRead, api.ExposedUnknown}, exposed},
	} {
		hb := api.Heartbeat{SentAt: now, Host: host, RunnersOK: true, Runners: []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Exposed: tc.codes}}}
		if status, body := e.heartbeat(enrolled.AgentToken, hb); status != http.StatusOK {
			t.Fatalf("%v: heartbeat: %d %s", tc.codes, status, body)
		}
		now = now.Add(time.Second)
		att, err := e.srv.attention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, it := range att.Items {
			if it.Kind != mcp.KindObservedRunnerExposed {
				continue
			}
			found++
			if it.Summary != tc.want || it.Severity != mcp.SeverityWarning || !slices.Equal(it.Evidence.ExposedCodes, tc.codes) {
				t.Errorf("%v: %s %q, evidence %v; want warning %q", tc.codes, it.Severity, it.Summary, it.Evidence.ExposedCodes, tc.want)
			}
		}
		if found != 1 {
			t.Errorf("%v: %d items, want 1", tc.codes, found)
		}
	}
}

func TestHeartbeatServiceIdentityIsOnlyAHint(t *testing.T) {
	e := newTestEnv(t)
	enrolled := e.mustEnroll()
	now := e.now()
	service := api.RunnerState{
		RootHash: "aaaaaaaaaaaa", Name: "Build.V2", IdentitySource: api.RunnerIdentityService, ServiceScopeHint: "Acme-App-Web",
	}
	host := testHost("build-1")
	host.OS = "windows"
	send := func(runner api.RunnerState, wantStatus int) {
		t.Helper()
		hb := api.Heartbeat{SentAt: now, Host: host, RunnersOK: true, Runners: []api.RunnerState{runner}}
		if status, body := e.heartbeat(enrolled.AgentToken, hb); status != wantStatus {
			t.Fatalf("heartbeat: %d %s, want %d", status, body, wantStatus)
		}
		now = now.Add(time.Second)
	}
	read := func() api.Runner {
		t.Helper()
		rows, err := e.st.ListRunners(t.Context(), enrolled.MachineID)
		if err != nil || len(rows) != 1 {
			t.Fatalf("expected one runner, error = %v", err)
		}
		return rows[0]
	}
	send(service, http.StatusOK)
	if row := read(); row.Scope != "" || row.GitHubRunnerID != 0 || row.Name != service.Name ||
		row.IdentitySource != service.IdentitySource || row.ServiceScopeHint != service.ServiceScopeHint {
		t.Fatal("the server should persist the exact hint and name without setting a canonical identity")
	}
	long := service
	long.Name = strings.Repeat("界", 85) // 255 bytes, within the 256-byte field limit
	send(long, http.StatusOK)
	if row := read(); row.Name != long.Name {
		t.Fatal("SCM identity should preserve the exact Unicode name")
	}
	long.Name += "界"
	send(long, http.StatusBadRequest)
	invalid := service
	invalid.Scope = "Acme-App-Web"
	send(invalid, http.StatusBadRequest)
	invalid = service
	invalid.GitHubRunnerID = 42
	send(invalid, http.StatusBadRequest)

	observed := service
	observed.IdentitySource, observed.ServiceScopeHint = api.RunnerIdentityObserve, ""
	observed.Scope, observed.GitHubRunnerID = "acme/app-web", 42
	send(observed, http.StatusOK)
	if row := read(); row.IdentitySource != observed.IdentitySource || row.ServiceScopeHint != "" ||
		row.Scope != observed.Scope || row.GitHubRunnerID != observed.GitHubRunnerID {
		t.Fatal("explicit observation should replace the service hint")
	}
}
