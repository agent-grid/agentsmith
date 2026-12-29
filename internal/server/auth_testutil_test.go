package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func init() { bcryptCost = bcrypt.MinCost }

const testPassword = "correct-horse-battery"

// testEnv is a server on a file-backed store behind httptest, with a
// controllable clock and a cookie-carrying client.
type testEnv struct {
	t      *testing.T
	srv    *Server
	st     *store.Store
	ts     *httptest.Server
	client *http.Client

	mu     sync.Mutex
	offset time.Duration
	frozen time.Time // set by freeze: now() stops following the wall clock
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWith(t, nil)
}

// newTestEnvWith is newTestEnv with the config adjusted before New.
func newTestEnvWith(t *testing.T, adjust func(*Config)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := openMigratedStore(filepath.Join(dir, dbFileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := Config{DataDir: dir, Listen: "127.0.0.1:7878", PublicURL: "http://127.0.0.1:7878"}
	if adjust != nil {
		adjust(&cfg)
	}
	srv, err := New(cfg, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e := &testEnv{t: t, srv: srv, st: st}
	srv.Now = e.now
	if err := setAdminPassword(context.Background(), st, testPassword); err != nil {
		t.Fatal(err)
	}
	e.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(e.ts.Close)
	// The Host check accepts the loopback names with the listen port: the
	// test server's random port stands in for the configured one.
	srv.Cfg.Listen = e.ts.Listener.Addr().String()
	jar, _ := cookiejar.New(nil)
	e.client = &http.Client{Jar: jar}
	return e
}

func (e *testEnv) now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.frozen.IsZero() {
		return e.frozen.Add(e.offset)
	}
	return time.Now().Add(e.offset)
}

// freeze stops the clock at the current instant: from then on only advance
// moves it, so a test can sit exactly on a threshold however slow the
// machine is (#143).
func (e *testEnv) freeze() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.frozen = time.Now().Truncate(time.Second)
}

// freezeAtNoon stops the clock at the next 12:00 UTC, so that a test that runs
// on for minutes, or counts what today cost, never crosses midnight or the hour
// just because of when it was started (#742).
func (e *testEnv) freezeAtNoon() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.frozen = time.Now().UTC().Add(12 * time.Hour).Truncate(24 * time.Hour).Add(12 * time.Hour)
}

func (e *testEnv) advance(d time.Duration) {
	e.mu.Lock()
	e.offset += d
	e.mu.Unlock()
}

type reqOpt func(*http.Request)

func withHeader(k, v string) reqOpt { return func(r *http.Request) { r.Header.Set(k, v) } }
func withoutHeader(k string) reqOpt { return func(r *http.Request) { r.Header.Del(k) } }

// do sends a request as the browser UI would: JSON body, JSON content type
// and the server's own Origin. Options adjust it.
func (e *testEnv) do(method, path string, body any, opts ...reqOpt) (*http.Response, []byte) {
	e.t.Helper()
	resp, out, err := e.try(method, path, body, opts...)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp, out
}

// try is do for a goroutine, which must not stop the test: it returns the error.
func (e *testEnv) try(method, path string, body any, opts ...reqOpt) (*http.Response, []byte, error) {
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return nil, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rd)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", e.ts.URL)
	for _, o := range opts {
		o(req)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out, nil
}

func (e *testEnv) mustStatus(want int, method, path string, body any, opts ...reqOpt) []byte {
	e.t.Helper()
	resp, out := e.do(method, path, body, opts...)
	if resp.StatusCode != want {
		e.t.Fatalf("%s %s: status %d, want %d: %s", method, path, resp.StatusCode, want, out)
	}
	return out
}

func (e *testEnv) login() {
	e.t.Helper()
	e.mustStatus(http.StatusOK, "POST", "/api/ui/login", api.LoginRequest{Password: testPassword})
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("decode %T: %v: %s", v, err, b)
	}
	return v
}

// joinToken creates a join token through the API (logs in first).
func (e *testEnv) joinToken(req api.JoinTokenRequest) api.JoinTokenResponse {
	e.t.Helper()
	e.login()
	return decode[api.JoinTokenResponse](e.t, e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", req))
}

func testHost(name string) api.Host {
	return api.Host{Hostname: name, OS: "linux", Arch: "amd64", Cores: 4, MemTotal: 8 << 30, AgentVersion: "0.0.1-test"}
}

// enroll posts an enroll request without browser headers.
func (e *testEnv) enroll(token string) (int, api.EnrollResponse) {
	e.t.Helper()
	resp, out := e.do("POST", "/api/agent/v1/enroll",
		api.EnrollRequest{JoinToken: token, Host: testHost("build-1")}, withoutHeader("Origin"))
	var er api.EnrollResponse
	if resp.StatusCode == http.StatusOK {
		er = decode[api.EnrollResponse](e.t, out)
	}
	return resp.StatusCode, er
}

func (e *testEnv) mustEnroll() api.EnrollResponse {
	e.t.Helper()
	jt := e.joinToken(api.JoinTokenRequest{})
	code, er := e.enroll(jt.Token)
	if code != http.StatusOK {
		e.t.Fatalf("enroll: %d", code)
	}
	return er
}

// heartbeat posts hb with the agent credential.
func (e *testEnv) heartbeat(agentToken string, hb any) (int, []byte) {
	e.t.Helper()
	resp, out := e.do("POST", "/api/agent/v1/heartbeat", hb,
		withoutHeader("Origin"), withHeader("Authorization", "Bearer "+agentToken))
	return resp.StatusCode, out
}

func intp(v int) *int { return &v }

func sampleAt(t time.Time, online, busy *int) api.Sample {
	return api.Sample{T: t, CPUPct: 50, Load1: new(float64(1)), MemUsed: 4 << 30, DiskTotal: 100 << 30, DiskUsed: 10 << 30,
		RunnersOnline: online, RunnersBusy: busy}
}

func (e *testEnv) runnerCount(machineID string) int {
	e.t.Helper()
	var n int
	if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM runners WHERE machine_id = ?`, machineID).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs routes the server log (redacted, as in production) to a buffer.
// Call it before the first request.
func (e *testEnv) captureLogs() *syncBuffer {
	b := &syncBuffer{}
	e.srv.Log = newLogger(b, true)
	return b
}
