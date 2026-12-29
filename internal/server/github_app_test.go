package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Sentinels: obviously fake values that must never show up in a response
// body or a log line.
const (
	sentinelDevice  = "devcode_SENTINEL_DO_NOT_LEAK"
	sentinelAccess  = "ghu_SENTINELACCESS"
	sentinelRefresh = "ghr_SENTINELREFRESH"
	testClientID    = "Iv1.testclient000"
	testSlug        = "agent-smith-test"
)

// fakeGitHub serves both github.com's OAuth endpoints and api.github.com.
type fakeGitHub struct {
	t  *testing.T
	ts *httptest.Server

	mu          sync.Mutex
	pollAnswers []string // device poll answers in order: "pending", "slow_down", "ok", "denied", "missing_refresh", …
	polls       int
	refreshes   atomic.Int32
	refreshGate chan struct{} // when set, refresh blocks until closed
	// refreshParked, when set, gets one send each time a refresh request
	// reaches the fake and blocks on refreshGate.
	refreshParked chan struct{}
	refreshOK     bool
	tokenN        int
	validTokens   map[string]bool
	user          github.User
	failInstall   int64    // installation whose second page fails
	deviceFail    []string // answers to the next device-code requests before a good one: "html", "404", "unknown"
	apiCalls      atomic.Int32
	userCalls     atomic.Int32
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{t: t, refreshOK: true, validTokens: map[string]bool{sentinelAccess: true}, user: github.User{ID: 4242, Login: "octo-admin"}}
	f.ts = testutil.NewServer(t, http.HandlerFunc(f.serve))
	t.Cleanup(f.ts.Close)
	return f
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/login/device/code":
		f.form(w, r)
		f.mu.Lock()
		var fail string
		if len(f.deviceFail) > 0 {
			fail, f.deviceFail = f.deviceFail[0], f.deviceFail[1:]
		}
		f.mu.Unlock()
		switch fail {
		case "html":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html>unicorn</html>")
			return
		case "404":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"Not Found"}`)
			return
		case "unknown":
			fmt.Fprint(w, `{"error":"something_new"}`)
			return
		}
		if id := r.Form.Get("client_id"); (id != testClientID && id != testUIClientID) || r.Form.Get("scope") != "offline_access" {
			f.t.Error("device code request lacks client_id or offline_access")
		}
		fmt.Fprintf(w, `{"device_code":%q,"user_code":"WDJB-MJHT","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`, sentinelDevice)
	case r.URL.Path == "/login/oauth/access_token":
		f.form(w, r)
		if r.URL.RawQuery != "" {
			f.t.Error("credentials in the URL")
		}
		switch r.Form.Get("grant_type") {
		case "urn:ietf:params:oauth:grant-type:device_code":
			if r.Form.Get("device_code") != sentinelDevice {
				f.t.Error("wrong device code")
			}
			f.mu.Lock()
			f.polls++
			ans := "pending"
			if len(f.pollAnswers) > 0 {
				ans, f.pollAnswers = f.pollAnswers[0], f.pollAnswers[1:]
			}
			f.mu.Unlock()
			switch ans {
			case "ok":
				fmt.Fprintf(w, `{"access_token":%q,"expires_in":28800,"refresh_token":%q,"refresh_token_expires_in":15897600,"token_type":"bearer"}`, sentinelAccess, sentinelRefresh)
			case "missing_refresh":
				fmt.Fprintf(w, `{"access_token":%q,"expires_in":28800,"token_type":"bearer"}`, sentinelAccess)
			case "pending":
				fmt.Fprint(w, `{"error":"authorization_pending","error_description":"ghu_LEAKYDESCRIPTION"}`)
			default:
				fmt.Fprintf(w, `{"error":%q,"error_description":"ghu_LEAKYDESCRIPTION"}`, map[string]string{"denied": "access_denied", "slow_down": "slow_down", "expired": "expired_token"}[ans])
			}
		case "refresh_token":
			if gate := f.refreshGateChan(); gate != nil {
				f.mu.Lock()
				parked := f.refreshParked
				f.mu.Unlock()
				if parked != nil {
					select { // never blocks the handler (and so Close)
					case parked <- struct{}{}:
					default:
					}
				}
				<-gate
			}
			f.refreshes.Add(1)
			f.mu.Lock()
			defer f.mu.Unlock()
			if !f.refreshOK {
				fmt.Fprint(w, `{"error":"bad_refresh_token","error_description":"ghr_LEAKYDESCRIPTION"}`)
				return
			}
			f.tokenN++
			tok := fmt.Sprintf("ghu_ROTATED%d", f.tokenN)
			f.validTokens = map[string]bool{tok: true}
			fmt.Fprintf(w, `{"access_token":%q,"expires_in":28800,"refresh_token":"ghr_ROTATED%d","refresh_token_expires_in":15897600}`, tok, f.tokenN)
		default:
			w.WriteHeader(400)
		}
	default:
		f.api(w, r)
	}
}

func (f *fakeGitHub) refreshGateChan() chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshGate
}

func (f *fakeGitHub) form(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.Header.Get("Accept") != "application/json" {
		f.t.Error("OAuth request must be a form POST asking for JSON")
	}
	if err := r.ParseForm(); err != nil {
		f.t.Error(err)
	}
}

func (f *fakeGitHub) api(w http.ResponseWriter, r *http.Request) {
	f.apiCalls.Add(1)
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	ok := f.validTokens[tok]
	user, failInstall := f.user, f.failInstall
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"message":"Bad credentials"}`)
		return
	}
	w.Header().Set("X-RateLimit-Remaining", "4000")
	switch {
	case r.URL.Path == "/user":
		f.userCalls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"id": user.ID, "login": user.Login, "email": "secret@example.com", "site_admin": false})
	case r.URL.Path == "/user/installations":
		fmt.Fprint(w, `{"total_count":2,"installations":[{"id":1,"account":{"login":"acme"},"access_tokens_url":"x"},{"id":2,"account":{"login":"other"}}]}`)
	case r.URL.Path == "/user/installations/1/repositories":
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `{"total_count":2,"repositories":[{"id":12,"full_name":"acme/api","private":false,"owner":{"login":"acme"}}]}`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/user/installations/1/repositories?per_page=100&page=2>; rel="next"`, f.ts.URL))
		fmt.Fprint(w, `{"total_count":2,"repositories":[{"id":11,"full_name":"acme/web","private":true,"clone_url":"https://example.com/x"}]}`)
	case r.URL.Path == "/user/installations/2/repositories":
		if failInstall == 2 && r.URL.Query().Get("page") == "2" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if failInstall == 2 {
			w.Header().Set("Link", fmt.Sprintf(`<%s/user/installations/2/repositories?per_page=100&page=2>; rel="next"`, f.ts.URL))
		}
		total := 1
		if failInstall == 2 {
			total = 2
		}
		fmt.Fprintf(w, `{"total_count":%d,"repositories":[{"id":21,"full_name":"other/lib","private":false}]}`, total)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	}
}

// ghEnv is a test server wired to a fake GitHub, with the shared app set.
func newGHEnv(t *testing.T) (*testEnv, *fakeGitHub, *syncBuffer) {
	e := newTestEnv(t)
	logs := e.captureLogs()
	f := newFakeGitHub(t)
	e.srv.Cfg.GitHubAppClientID, e.srv.Cfg.GitHubAppSlug = testClientID, testSlug
	e.srv.gh.oauthBase = f.ts.URL
	e.srv.jobs.githubBase = f.ts.URL
	e.srv.gh.device.unit = time.Millisecond
	e.login()
	return e, f, logs
}

func (f *fakeGitHub) answers(a ...string) {
	f.mu.Lock()
	f.pollAnswers = append(f.pollAnswers, a...)
	f.mu.Unlock()
}

// waitState polls the local status until it reaches want.
func (e *testEnv) waitState(want string) api.GitHubDeviceStatus {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := decode[api.GitHubDeviceStatus](e.t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/device", nil))
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("device state %q (error %q), want %q", st.State, st.Error, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// connect runs the whole flow to a confirmed connection.
func (e *testEnv) connect(f *fakeGitHub) api.GitHubConnection {
	e.t.Helper()
	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	st := e.waitState(api.DeviceAwaiting)
	return decode[api.GitHubConnection](e.t, e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID}))
}

func TestDeviceFlowConfirmPublishes(t *testing.T) {
	e, f, logs := newGHEnv(t)
	var bodies []string
	f.answers("pending", "slow_down", "ok")
	out := e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	bodies = append(bodies, string(out))
	start := decode[api.GitHubDeviceStart](t, out)
	if start.UserCode != "WDJB-MJHT" || start.VerificationURI != "https://github.com/login/device" || start.AppSlug != testSlug || start.IntervalS != 5 {
		t.Fatalf("start: %+v", start)
	}
	// One pending flow at a time.
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device", struct{}{})

	st := e.waitState(api.DeviceAwaiting)
	if st.Login != "octo-admin" || st.UserID != 4242 || len(st.FlowID) < 32 {
		t.Fatalf("staged identity: %+v", st)
	}
	// slow_down added 5 s to the interval.
	e.srv.gh.mu.Lock()
	interval := e.srv.gh.device.flow.intervalS
	e.srv.gh.mu.Unlock()
	if interval != 10 {
		t.Fatalf("interval after slow_down: %d", interval)
	}
	// Nothing is published before confirm.
	if _, found, _ := e.srv.loadAppCredential(t.Context()); found {
		t.Fatal("connection published before confirm")
	}
	// A confirm without the flow id is refused and publishes nothing.
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device/confirm", struct{}{})
	if _, found, _ := e.srv.loadAppCredential(t.Context()); found {
		t.Fatal("confirm without a flow id published")
	}
	out = e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID})
	bodies = append(bodies, string(out))
	conn := decode[api.GitHubConnection](t, out)
	if conn.State != api.GitHubAppConnected || conn.Login != "octo-admin" || conn.UserID != 4242 || conn.ClientID != testClientID ||
		conn.Sources.Polling != api.SourceApp || conn.Sources.Registration != api.SourceNone {
		t.Fatalf("connection: %+v", conn)
	}
	c, found, _ := e.srv.loadAppCredential(t.Context())
	if !found || c.Version != 1 || c.AccessToken != sentinelAccess || c.RefreshToken != sentinelRefresh || c.ClientID != testClientID {
		t.Fatalf("stored record: version %d found %v", c.Version, found)
	}
	e.waitState(api.DeviceConnected)
	bodies = append(bodies, string(e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)))
	bodies = append(bodies, string(e.mustStatus(http.StatusOK, "GET", "/api/ui/github/connection", nil)))
	bodies = append(bodies, string(e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil)))
	assertNoSecrets(t, strings.Join(bodies, "\n")+logs.String(), false)
}

// assertNoSecrets fails when a token or the device code shows up. allowCode
// is for the start response, the one place the user code belongs.
func assertNoSecrets(t *testing.T, s string, allowCode bool) {
	t.Helper()
	for _, bad := range []string{sentinelDevice, sentinelAccess, sentinelRefresh, "ghu_", "ghr_", "LEAKYDESCRIPTION", "secret@example.com", "clone_url", "access_tokens_url"} {
		if strings.Contains(s, bad) {
			t.Errorf("found %q in responses or logs", bad)
		}
	}
	if !allowCode && strings.Count(s, "WDJB-MJHT") > 1 {
		t.Error("user code repeated outside the start response")
	}
}

func TestDeviceFlowTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		answer, state, code string
	}{
		{"denied", api.DeviceDenied, ""},
		{"expired", api.DeviceExpired, ""},
		{"missing_refresh", api.DeviceError, github.OAuthIncomplete},
	} {
		t.Run(tc.answer, func(t *testing.T) {
			e, f, logs := newGHEnv(t)
			f.answers("pending", tc.answer)
			e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
			st := e.waitState(tc.state)
			if st.Error != tc.code || st.Login != "" {
				t.Fatalf("%s: %+v", tc.answer, st)
			}
			e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device/confirm", struct{}{})
			if _, found, _ := e.srv.loadAppCredential(t.Context()); found {
				t.Fatal("a failed flow stored a connection")
			}
			assertNoSecrets(t, logs.String(), false)
		})
	}
}

func TestDeviceFlowExpiryOrLogoutBeforeConfirm(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		e, f, _ := newGHEnv(t)
		f.answers("ok")
		e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
		st := e.waitState(api.DeviceAwaiting)
		e.advance(16 * time.Minute)
		e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID})
		e.waitState(api.DeviceExpired)
		if _, found, _ := e.srv.loadAppCredential(t.Context()); found {
			t.Fatal("expired flow published")
		}
	})
	t.Run("logout", func(t *testing.T) {
		e, f, _ := newGHEnv(t)
		f.answers("ok")
		e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
		st := e.waitState(api.DeviceAwaiting)
		e.mustStatus(http.StatusNoContent, "POST", "/api/ui/logout", struct{}{})
		e.login()
		e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID})
		e.srv.gh.mu.Lock()
		staged := e.srv.gh.device.flow.staged
		e.srv.gh.mu.Unlock()
		if staged != nil {
			t.Fatal("logout kept the staged pair")
		}
	})
	t.Run("other session cannot confirm or cancel", func(t *testing.T) {
		e, f, _ := newGHEnv(t)
		f.answers("ok")
		e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
		e.waitState(api.DeviceAwaiting)
		mine := e.client.Jar
		e.client.Jar = newJar()
		e.login()
		if st := decode[api.GitHubDeviceStatus](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/device", nil)); st.State != api.DeviceOtherSession || st.Login != "" {
			t.Fatalf("other session sees %+v", st)
		}
		e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/device", nil)
		e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device/confirm", struct{}{})
		e.client.Jar = mine
		e.waitState(api.DeviceAwaiting)
		// Cancel is idempotent.
		e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/device", nil)
		e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/device", nil)
		e.waitState(api.DeviceCancelled)
	})
}

func TestDeviceStartLimit(t *testing.T) {
	e, _, _ := newGHEnv(t)
	for i := 0; i < deviceStartLimit; i++ {
		e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
		e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/device", nil)
	}
	resp, _ := e.do("POST", "/api/ui/github/device", struct{}{})
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("sixth start: %d retry %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	e.advance(11 * time.Minute)
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
}

func TestDisconnectDuringAuthorization(t *testing.T) {
	e, f, _ := newGHEnv(t)
	f.answers("ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	e.waitState(api.DeviceAwaiting)
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", nil)
	e.waitState(api.DeviceCancelled)
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device/confirm", struct{}{})
	if _, found, _ := e.srv.loadAppCredential(t.Context()); found {
		t.Fatal("disconnect during authorization left a connection")
	}
}

// expireAccess makes the stored access token due for refresh.
func (e *testEnv) expireAccess() {
	e.t.Helper()
	c, _, _ := e.srv.loadAppCredential(e.t.Context())
	if _, err := e.srv.updateAppIf(e.t.Context(), c.version(), func(c *appCredential) { c.AccessExpiresAt = e.now() }); err != nil {
		e.t.Fatal(err)
	}
}

func TestConcurrent401sRefreshOnce(t *testing.T) {
	e, f, logs := newGHEnv(t)
	e.connect(f)
	// GitHub revokes the access token: every request gets a 401.
	f.mu.Lock()
	f.validTokens = map[string]bool{}
	f.mu.Unlock()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cred, _ := e.srv.pollingCredential(context.Background())
			client, err := e.srv.newGitHubClient(cred, nil)
			if err == nil {
				_, err = client.User(context.Background())
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("request after refresh: %v", err)
		}
	}
	if n := f.refreshes.Load(); n != 1 {
		t.Fatalf("refreshes: %d, want 1", n)
	}
	c, _, _ := e.srv.loadAppCredential(t.Context())
	if c.Version != 2 || c.AccessToken != "ghu_ROTATED1" {
		t.Fatalf("after refresh: version %d", c.Version)
	}
	assertNoSecrets(t, logs.String(), false)
}

func TestRefreshFencedByDisconnectAndReconnect(t *testing.T) {
	for _, tc := range []string{"disconnect", "reconnect"} {
		t.Run(tc, func(t *testing.T) {
			e, f, _ := newGHEnv(t)
			e.connect(f)
			first, _, _ := e.srv.loadAppCredential(t.Context())
			e.expireAccess()
			gate, parked := make(chan struct{}), make(chan struct{}, 1)
			openGate := sync.OnceFunc(func() { close(gate) })
			// Registered after newGHEnv, so it runs before f.ts.Close: a
			// refresh held on the gate after a failure can't hang Close.
			t.Cleanup(openGate)
			f.mu.Lock()
			f.refreshGate, f.refreshParked = gate, parked
			f.mu.Unlock()
			done := make(chan error, 1)
			go func() { defer close(done); _, err := e.srv.appToken(context.Background()); done <- err }()
			defer func() { openGate(); <-done }() // also when a check stops the test
			// Wait until the refresh request is at GitHub, blocked on the
			// gate: holding the refresh lock is not enough, because a
			// request that arrives later would pass and rotate the tokens
			// the new connection below verifies with.
			select {
			case <-parked:
			case <-time.After(5 * time.Second):
				t.Fatal("the refresh never reached GitHub")
			}
			if tc == "disconnect" {
				e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", nil)
			} else {
				// A new connection while the old refresh is in flight. The
				// gate stays shut meanwhile, which is safe only while
				// connecting never refreshes a token (the device flow makes
				// no refresh_token grant); otherwise this would deadlock.
				e.connect(f)
			}
			openGate()
			if err := <-done; err != errAppConnChanged {
				t.Fatalf("late refresh: %v, want fenced", err)
			}
			c, found, _ := e.srv.loadAppCredential(t.Context())
			switch tc {
			case "disconnect":
				if found {
					t.Fatal("late refresh recreated a deleted connection")
				}
			case "reconnect":
				if !found || c.ConnectionID == first.ConnectionID || c.Version != 1 || c.AccessToken != sentinelAccess {
					t.Fatalf("late refresh overwrote the new connection: version %d same id %v", c.Version, c.ConnectionID == first.ConnectionID)
				}
			}
		})
	}
}

func TestRefreshRejectedNeedsReconnectWithoutFallback(t *testing.T) {
	e, f, _ := newGHEnv(t)
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, "github_pat_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	e.connect(f)
	e.expireAccess()
	f.mu.Lock()
	f.refreshOK = false
	f.mu.Unlock()
	if _, err := e.srv.appToken(t.Context()); err != errAppReconnect {
		t.Fatalf("rejected refresh: %v", err)
	}
	conn := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/connection", nil))
	if conn.State != api.GitHubAppReconnectNeeded || conn.Reason != "refresh_rejected" || conn.Sources.Polling != api.SourceApp {
		t.Fatalf("connection: %+v", conn)
	}
	// Polling stops: no request goes out with the poll PAT instead.
	if err := e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	before := f.apiCalls.Load()
	if _, err := e.srv.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.apiCalls.Load() != before {
		t.Fatal("polling called GitHub with a broken app connection")
	}
	status, _ := e.st.JobGitHubStatus(t.Context())
	if status.Connection != api.GitHubAppReconnectNeeded || status.Configured || status.Source != "" || status.LastError == "" {
		t.Fatalf("status: %+v", status)
	}
	// One refresh attempt only.
	if _, err := e.srv.appToken(t.Context()); err != errAppReconnect || f.refreshes.Load() != 1 {
		t.Fatalf("second attempt: %v refreshes %d", err, f.refreshes.Load())
	}
}

func TestBudgetContinuityAcrossRotation(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	cred, _ := e.srv.pollingCredential(t.Context())
	if cred.BudgetKey != appBudgetKey(4242) {
		t.Fatalf("budget key %q", cred.BudgetKey)
	}
	client, _ := e.srv.newGitHubClient(cred, nil)
	if _, err := client.User(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.expireAccess()
	cred2, _ := e.srv.pollingCredential(t.Context())
	client2, _ := e.srv.newGitHubClient(cred2, nil)
	if _, err := client2.User(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _, _ := e.srv.loadAppCredential(t.Context())
	if c.Version != 2 || cred2.BudgetKey != cred.BudgetKey {
		t.Fatalf("rotation changed the budget key or did not happen: v%d", c.Version)
	}
	b, err := e.srv.readGitHubBudget(t.Context(), cred.BudgetKey)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, v := range b.Minutes {
		n += v
	}
	if n != 2 {
		t.Fatalf("budget counted %d requests across rotation, want 2", n)
	}
}

func TestRepoDiscoveryPaginatedWithFailedPage(t *testing.T) {
	e, f, logs := newGHEnv(t)
	e.connect(f)
	list := decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
	if list.Incomplete || list.Error != "" || len(list.Items) != 3 || list.InstallURL != "https://github.com/apps/"+testSlug+"/installations/new" {
		t.Fatalf("complete listing: %+v", list)
	}
	if list.Items[0] != (api.GitHubRepo{ID: 11, FullName: "acme/web", Private: true, InstallationID: 1}) {
		t.Fatalf("first repo: %+v", list.Items[0])
	}
	f.mu.Lock()
	f.failInstall = 2
	f.mu.Unlock()
	raw := e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil)
	list = decode[api.GitHubRepoList](t, raw)
	if !list.Incomplete || list.Error != "incomplete" || len(list.Items) != 2 {
		t.Fatalf("failed page: %+v", list)
	}
	assertNoSecrets(t, string(raw)+logs.String(), false)

	// Additions must come from discovery; existing entries may stay.
	if err := e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"legacy/repo"}); err != nil {
		t.Fatal(err)
	}
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	st.GitHubApp = nil
	st.WatchedRepos = []string{"legacy/repo", "acme/web", "other/lib"}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st)
	st.WatchedRepos = append(st.WatchedRepos, "evil/unseen")
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings", st)
}

func TestRepoDiscoveryNoInstallations(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	testutil.SetHandler(f.ts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/installations" {
			fmt.Fprint(w, `{"total_count":0,"installations":[]}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		w.Header().Set("X-GitHub-SSO", "required")
	}))
	list := decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
	if list.Error != "no_installations" || len(list.Items) != 0 || list.Incomplete {
		t.Fatalf("no installations: %+v", list)
	}
}

func TestMintNeverUsesAppOrPollTokenWhenConnected(t *testing.T) {
	e, f, _ := newGHEnv(t)
	ctx := t.Context()
	if err := e.st.PutSecret(ctx, store.SecretGitHubToken, "github_pat_TESTPOLL"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	e.connect(f)
	before := f.apiCalls.Load()
	if _, _, err := e.srv.mintRegistrationToken(ctx, "acme/web"); err == nil || !strings.Contains(err.Error(), "provision token") {
		t.Fatalf("mint without provision PAT: %v", err)
	}
	if f.apiCalls.Load() != before {
		t.Fatal("mint contacted GitHub with another credential")
	}
	conn := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/connection", nil))
	if conn.Sources != (api.GitHubSources{Polling: api.SourceApp, Runners: api.SourceApp, Registration: api.SourceNone}) {
		t.Fatalf("sources: %+v", conn.Sources)
	}
	// After a disconnect the PATs take effect again.
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", nil)
	conn = decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/connection", nil))
	if conn.State != api.GitHubAppDisconnected || conn.Sources != (api.GitHubSources{Polling: api.SourcePollToken, Runners: api.SourcePollToken, Registration: api.SourcePollToken}) {
		t.Fatalf("after disconnect: %+v", conn)
	}
}

func TestPollerUsesAppConnection(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	var sawApp atomic.Bool
	inner := testutil.Handler(f.ts)
	testutil.SetHandler(f.ts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/") && r.Header.Get("Authorization") == "Bearer "+sentinelAccess {
			sawApp.Store(true)
		}
		inner.ServeHTTP(w, r)
	}))
	if err := e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !sawApp.Load() {
		t.Fatal("poller did not use the app token")
	}
	status, _ := e.st.JobGitHubStatus(t.Context())
	if !status.Configured || status.Source != api.SourceApp || status.Connection != api.GitHubAppConnected {
		t.Fatalf("status: %+v", status)
	}
}

func TestGitHubEndpointsNeedSessionAndBrowserWrite(t *testing.T) {
	e, _, _ := newGHEnv(t)
	e.client.Jar = newJar()
	for _, ep := range [][2]string{{"POST", "/api/ui/github/device"}, {"GET", "/api/ui/github/device"}, {"DELETE", "/api/ui/github/device"},
		{"POST", "/api/ui/github/device/confirm"}, {"GET", "/api/ui/github/repos"}, {"GET", "/api/ui/github/connection"}, {"DELETE", "/api/ui/github/connection"}} {
		e.mustStatus(http.StatusUnauthorized, ep[0], ep[1], struct{}{})
	}
	e.login()
	e.mustStatus(http.StatusForbidden, "POST", "/api/ui/github/device", struct{}{}, withHeader("Origin", "https://evil.example.com"))
	e.mustStatus(http.StatusForbidden, "DELETE", "/api/ui/github/connection", nil, withHeader("Content-Type", "text/plain"))
}

func TestDemoModeDisablesGitHub(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.srv.Cfg.Demo = true
	for _, ep := range [][2]string{{"POST", "/api/ui/github/device"}, {"GET", "/api/ui/github/device"}, {"DELETE", "/api/ui/github/device"},
		{"POST", "/api/ui/github/device/confirm"}, {"GET", "/api/ui/github/repos"}, {"GET", "/api/ui/github/connection"}, {"DELETE", "/api/ui/github/connection"}} {
		e.mustStatus(http.StatusForbidden, ep[0], ep[1], struct{}{})
	}
	e.mustStatus(http.StatusForbidden, "PUT", "/api/ui/settings/github-token?kind=poll", api.SetTokenRequest{Token: "github_pat_TESTTOKEN"})
	e.mustStatus(http.StatusForbidden, "DELETE", "/api/ui/settings/github-token?kind=poll", struct{}{})
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if st.GitHubApp == nil || st.GitHubApp.State != api.GitHubAppDemoDisabled {
		t.Fatalf("demo settings: %+v", st.GitHubApp)
	}
	if f.apiCalls.Load() != 0 {
		t.Fatal("demo mode contacted GitHub")
	}
}

func TestNotConfiguredApp(t *testing.T) {
	e, _, _ := newGHEnv(t)
	e.srv.Cfg.GitHubAppClientID, e.srv.Cfg.GitHubAppSlug = "", ""
	e.srv.gh.builtIn = githubApp{}
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if st.GitHubApp.State != api.GitHubAppNotConfigured {
		t.Fatalf("state %q", st.GitHubApp.State)
	}
	e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/github/device", struct{}{})
}

func TestClientIDChangeStopsConnection(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	e.srv.Cfg.GitHubAppClientID = "Iv1.otherclient"
	conn := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/connection", nil))
	if conn.State != api.GitHubAppReconnectNeeded || conn.Reason != "client_id_changed" {
		t.Fatalf("connection: %+v", conn)
	}
	if _, err := e.srv.appToken(t.Context()); err != errAppClientIDChanged {
		t.Fatalf("token under another client id: %v", err)
	}
}

func TestValidateGitHubApp(t *testing.T) {
	for _, tc := range []struct {
		id, slug string
		ok       bool
	}{
		{"", "", true},
		{"Iv1.abc123", "agent-smith", true},
		{"Iv1.abc123", "", false},
		{"", "agent-smith", false},
		{"Iv1.abc123", "a/b", false},
		{"Iv1.abc123", "../x", false},
		{"Iv1.abc123", "Agent", false},
		{"bad id", "agent-smith", false},
	} {
		if err := validateGitHubApp(tc.id, tc.slug); (err == nil) != tc.ok {
			t.Errorf("validateGitHubApp(%q, %q) = %v", tc.id, tc.slug, err)
		}
	}
}

func TestHostCheck(t *testing.T) {
	e := newTestEnv(t)
	_, port, _ := splitHostPort(e.ts.Listener.Addr().String())
	e.srv.Cfg.PublicURL = "http://ci.example.com:" + port
	cases := []struct {
		host string
		ok   bool
	}{
		{"127.0.0.1:" + port, true},
		{"localhost:" + port, true},
		{"LOCALHOST:" + port, true},
		{"[::1]:" + port, true},
		{"ci.example.com:" + port, true},
		{"ci.example.com:1", false},
		{"evil.example.com:" + port, false},
		{"127.0.0.1.nip.io:" + port, false},
		{"localhost.evil.example.com:" + port, false},
		{"localhost:1", false},
	}
	for _, tc := range cases {
		req, _ := http.NewRequest("GET", e.ts.URL+"/healthz", nil)
		req.Host = tc.host
		req.Header.Set("X-Forwarded-Host", "127.0.0.1:"+port)
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if (resp.StatusCode == http.StatusOK) != tc.ok {
			t.Errorf("Host %q: %d", tc.host, resp.StatusCode)
		}
	}
	// An https public URL without a port matches the bare host name.
	e.srv.Cfg.PublicURL = "https://ci.example.com"
	req, _ := http.NewRequest("GET", e.ts.URL+"/healthz", nil)
	req.Host = "ci.example.com"
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bare public host: %d", resp.StatusCode)
	}
}

// Agents talk to public_url: enrollment and heartbeats pass the Host check
// when the dashboard's public name is not loopback.
func TestHostCheckAgentsStillEnroll(t *testing.T) {
	e := newTestEnv(t)
	_, port, _ := splitHostPort(e.ts.Listener.Addr().String())
	e.srv.Cfg.PublicURL = "http://ci.example.com:" + port
	e.srv.Cfg.PlainHTTPOK = true
	jt := e.joinToken(api.JoinTokenRequest{})
	if !strings.Contains(jt.Command, "http://ci.example.com:"+port) {
		t.Fatalf("command: %s", jt.Command)
	}
	asPublic := func(r *http.Request) { r.Host = "ci.example.com:" + port }
	resp, out := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: jt.Token, Host: testHost("build-1")}, withoutHeader("Origin"), asPublic)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enroll via public_url: %d %s", resp.StatusCode, out)
	}
	er := decode[api.EnrollResponse](t, out)
	resp, out = e.do("POST", "/api/agent/v1/heartbeat", api.Heartbeat{Host: testHost("build-1"), SentAt: e.now(), RunnersOK: true},
		withoutHeader("Origin"), withHeader("Authorization", "Bearer "+er.AgentToken), asPublic)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat via public_url: %d %s", resp.StatusCode, out)
	}
	resp, _ = e.do("POST", "/api/agent/v1/heartbeat", api.Heartbeat{Host: testHost("build-1"), SentAt: e.now(), RunnersOK: true},
		withoutHeader("Origin"), withHeader("Authorization", "Bearer "+er.AgentToken), func(r *http.Request) { r.Host = "rebind.example.net:" + port })
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("heartbeat via unknown host: %d", resp.StatusCode)
	}
}

func splitHostPort(addr string) (string, string, error) {
	u, err := url.Parse("http://" + addr)
	if err != nil {
		return "", "", err
	}
	return u.Hostname(), u.Port(), nil
}

func newJar() http.CookieJar {
	jar, _ := cookiejar.New(nil)
	return jar
}

// A stale tab that showed account A cannot confirm after a second flow staged
// account B: the flow id it sends is A's, so the server answers 409 and
// persists nothing.
func TestConfirmIsBoundToTheFlowTheAdminSaw(t *testing.T) {
	e, f, _ := newGHEnv(t)
	f.answers("ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	staleA := e.waitState(api.DeviceAwaiting)
	// Another tab cancels A and connects as B.
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/device", nil)
	f.mu.Lock()
	f.user = github.User{ID: 777, Login: "someone-else"}
	f.mu.Unlock()
	f.answers("ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	b := e.waitState(api.DeviceAwaiting)
	if b.Login != "someone-else" || b.FlowID == staleA.FlowID {
		t.Fatalf("second flow: %+v", b)
	}
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: staleA.FlowID})
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: "not-a-flow"})
	if _, found, _ := e.srv.loadAppCredential(t.Context()); found {
		t.Fatal("a stale confirmation persisted B")
	}
	// B is still awaiting its own confirmation.
	if st := e.waitState(api.DeviceAwaiting); st.Login != "someone-else" {
		t.Fatalf("after stale confirm: %+v", st)
	}
	conn := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: b.FlowID}))
	if conn.UserID != 777 {
		t.Fatalf("confirmed %+v", conn)
	}
}

// Discovery and watch-list validation run concurrently (run with -race).
func TestDiscoveryCacheConcurrentWithSettingsSaves(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				e.srv.discoverRepos(ctx)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = e.srv.checkAppAdditions(ctx, nil, []string{"acme/web", "other/lib"})
			}
		}()
	}
	wg.Wait()
	if err := e.srv.checkAppAdditions(ctx, nil, []string{"acme/web", "other/lib"}); err != nil {
		t.Fatalf("after concurrent discovery: %v", err)
	}
}

// A complete listing replaces the cached set; a failed one keeps it.
func TestDiscoveryCacheReplacedOnCompleteListing(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	ctx := t.Context()
	e.srv.discoverRepos(ctx)
	if err := e.srv.checkAppAdditions(ctx, nil, []string{"other/lib"}); err != nil {
		t.Fatalf("listed repo refused: %v", err)
	}
	// Installation 2's second page fails: incomplete, the old set stays.
	f.mu.Lock()
	f.failInstall = 2
	f.mu.Unlock()
	if out := e.srv.discoverRepos(ctx); !out.Incomplete {
		t.Fatalf("expected an incomplete listing: %+v", out)
	}
	if err := e.srv.checkAppAdditions(ctx, nil, []string{"other/lib"}); err != nil {
		t.Fatalf("failed listing dropped the cached set: %v", err)
	}
	// GitHub no longer lists installation 2: a complete listing drops other/lib.
	inner := testutil.Handler(f.ts)
	testutil.SetHandler(f.ts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/installations" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"total_count":1,"installations":[{"id":1}]}`)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	if out := e.srv.discoverRepos(ctx); out.Incomplete || out.Error != "" || len(out.Items) != 2 {
		t.Fatalf("complete listing: %+v", out)
	}
	if err := e.srv.checkAppAdditions(ctx, nil, []string{"other/lib"}); err == nil {
		t.Fatal("a repo GitHub stopped listing can still be added")
	}
	if err := e.srv.checkAppAdditions(ctx, nil, []string{"acme/web"}); err != nil {
		t.Fatalf("listed repo refused: %v", err)
	}
}

// Ports compare as numbers: a public_url or listen port written with a
// leading zero matches the canonical port browsers send, and the stored
// public_url is canonical.
func TestHostCheckCanonicalPorts(t *testing.T) {
	if got, err := normalizePublicURL("http://ci.example.com:08960"); err != nil || got != "http://ci.example.com:8960" {
		t.Fatalf("normalizePublicURL: %q %v", got, err)
	}
	if got, err := normalizePublicURL("https://[::1]:0443/"); err != nil || got != "https://[::1]:443" {
		t.Fatalf("normalizePublicURL v6: %q %v", got, err)
	}
	e := newTestEnv(t)
	_, port, _ := splitHostPort(e.ts.Listener.Addr().String())
	e.srv.Cfg.PublicURL = "http://ci.example.com:0" + port // as written by hand, not normalized
	e.srv.Cfg.Listen = "127.0.0.1:0" + port
	for _, tc := range []struct {
		host string
		ok   bool
	}{
		{"ci.example.com:" + port, true},
		{"ci.example.com:0" + port, true},
		{"127.0.0.1:" + port, true},
		{"localhost:00" + port, true},
		{"ci.example.com:+" + port, false},
		{"ci.example.com:0", false},
		{"ci.example.com:99999", false},
		{"evil.example.com:" + port, false},
	} {
		req, _ := http.NewRequest("GET", e.ts.URL+"/healthz", nil)
		req.Host = tc.host
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if (resp.StatusCode == http.StatusOK) != tc.ok {
			t.Errorf("Host %q: %d", tc.host, resp.StatusCode)
		}
	}
}

// IP literals compare canonically (net/netip), never as text and never via
// DNS: an expanded IPv6 public_url or listen address matches the compressed
// Host a browser sends. An IPv4-mapped IPv6 Host is the IPv4 address it maps
// (so [::ffff:127.0.0.1] matches 127.0.0.1); a zone never matches.
func TestHostCheckCanonicalIPs(t *testing.T) {
	if got, err := normalizePublicURL("http://[0:0:0:0:0:0:0:1]:08961"); err != nil || got != "http://[::1]:8961" {
		t.Fatalf("normalizePublicURL: %q %v", got, err)
	}
	if got, err := normalizePublicURL("https://[2001:DB8:0:0:0:0:0:10]"); err != nil || got != "https://[2001:db8::10]" {
		t.Fatalf("normalizePublicURL: %q %v", got, err)
	}
	if got, err := normalizePublicURL("http://ci.example.com:8961"); err != nil || got != "http://ci.example.com:8961" {
		t.Fatalf("hostname changed: %q %v", got, err)
	}
	e := newTestEnv(t)
	_, port, _ := splitHostPort(e.ts.Listener.Addr().String())
	cases := []struct {
		publicURL, listen string
		host              string
		ok                bool
	}{
		// Expanded IPv6 public_url (as written by hand) vs the compressed Host.
		{"http://[2001:db8:0:0:0:0:0:10]:" + port, "127.0.0.1:" + port, "[2001:db8::10]:" + port, true},
		{"http://[2001:db8:0:0:0:0:0:10]:" + port, "127.0.0.1:" + port, "[2001:DB8:0:0:0:0:0:10]:" + port, true},
		{"http://[2001:db8:0:0:0:0:0:10]:" + port, "127.0.0.1:" + port, "[2001:db8::11]:" + port, false},
		// Expanded loopback listen address.
		{"http://ci.example.com:" + port, "[0:0:0:0:0:0:0:1]:" + port, "[::1]:" + port, true},
		// IPv4-mapped IPv6 is the IPv4 address.
		{"http://ci.example.com:" + port, "127.0.0.1:" + port, "[::ffff:127.0.0.1]:" + port, true},
		{"http://ci.example.com:" + port, "[::ffff:192.0.2.10]:" + port, "192.0.2.10:" + port, true},
		// Zones never match; hostnames stay exact.
		{"http://ci.example.com:" + port, "127.0.0.1:" + port, "[fe80::1%25eth0]:" + port, false},
		{"http://ci.example.com:" + port, "127.0.0.1:" + port, "CI.example.com:" + port, true},
		{"http://ci.example.com:" + port, "127.0.0.1:" + port, "ci.example.com.:" + port, false},
		{"http://ci.example.com:" + port, "127.0.0.1:" + port, "evil.example.com:" + port, false},
	}
	for _, tc := range cases {
		e.srv.Cfg.PublicURL, e.srv.Cfg.Listen = tc.publicURL, tc.listen
		req, _ := http.NewRequest("GET", e.ts.URL+"/healthz", nil)
		req.Host = tc.host
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if (resp.StatusCode == http.StatusOK) != tc.ok {
			t.Errorf("public %s listen %s Host %q: %d", tc.publicURL, tc.listen, tc.host, resp.StatusCode)
		}
	}
}
