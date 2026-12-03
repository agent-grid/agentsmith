package mcpbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

const testToken = "ask_testtokenaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// fakeDashboard records each request and answers like /mcp.
type fakeDashboard struct {
	mu   sync.Mutex
	reqs []*http.Request
	body []string
	srv  *httptest.Server
}

func newDashboard(t *testing.T) *fakeDashboard {
	d := &fakeDashboard{}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.reqs = append(d.reqs, r.Clone(r.Context()))
		d.body = append(d.body, string(b))
		d.mu.Unlock()
		if r.URL.Path == "/elsewhere/mcp" {
			http.Redirect(w, r, "/mcp", http.StatusFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(b, &m)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case m.ID == nil:
			w.WriteHeader(http.StatusAccepted)
		case m.Method == "initialize":
			io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(m.ID)+`,"result":{"protocolVersion":"2025-06-18"}}`)
		case m.Method == "tools/list":
			io.WriteString(w, "{\n  \"jsonrpc\": \"2.0\", \"id\": "+string(m.ID)+",\n  \"result\": {\"tools\": [{\"name\": \"fleet_summary\"}]}\n}")
		case m.Method == "boom":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(m.ID)+`,"error":{"code":-32020,"message":"Header mismatch"}}`)
		}
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func testEnv(t *testing.T, stdin string) (Env, *bytes.Buffer, *bytes.Buffer) {
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	return Env{
		Stdin: strings.NewReader(stdin), Stdout: out, Stderr: errOut, Home: t.TempDir(),
		Getenv: func(string) string { return "" }, StdinTTY: func() bool { return false },
	}, out, errOut
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func TestBridgeRelays(t *testing.T) {
	d := newDashboard(t)
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		``,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"fleet_summary","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"boom"}`,
		`{"jsonrpc":"2.0","id":9,"result":{}}`,
		`not json`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`, // last line, no newline: still relayed
	}, "\n")
	env, out, errOut := testEnv(t, in)
	env.Getenv = func(k string) string {
		if k == envToken {
			return testToken
		}
		return ""
	}
	if err := Main([]string{d.srv.URL}, env); err != nil {
		t.Fatal(err)
	}
	got := lines(out.String())
	if len(got) != 5 {
		t.Fatalf("stdout lines: %d\n%s", len(got), out)
	}
	for _, l := range got {
		var v map[string]any
		if err := json.Unmarshal([]byte(l), &v); err != nil || v["jsonrpc"] != "2.0" {
			t.Fatalf("stdout holds a non-protocol line: %q", l)
		}
	}
	if !strings.Contains(got[1], `"tools":[{"name":"fleet_summary"}]`) {
		t.Fatalf("pretty JSON not made one line: %s", got[1])
	}
	if !strings.Contains(got[3], `"id":4`) || !strings.Contains(got[3], "HTTP 500") {
		t.Fatalf("HTTP error not turned into a JSON-RPC error: %s", got[3])
	}
	// Headers per message.
	h := func(i int, k string) string { return d.reqs[i].Header.Get(k) }
	if len(d.reqs) != 6 {
		t.Fatalf("%d requests", len(d.reqs))
	}
	if h(0, "MCP-Protocol-Version") != "" || h(0, "Mcp-Method") != "initialize" {
		t.Fatal("initialize headers")
	}
	if h(1, "MCP-Protocol-Version") != "2025-06-18" || h(2, "MCP-Protocol-Version") != "2025-06-18" {
		t.Fatal("negotiated version not sent")
	}
	if h(3, "MCP-Protocol-Version") != "2026-07-28" || h(3, "Mcp-Method") != "tools/call" || h(3, "Mcp-Name") != "fleet_summary" {
		t.Fatalf("modern headers: %v", d.reqs[3].Header)
	}
	if h(3, "Content-Type") != "application/json" || !strings.Contains(h(3, "Accept"), "application/json") || h(3, "Origin") != "" {
		t.Fatal("content headers")
	}
	if d.reqs[0].URL.Path != "/mcp" || d.reqs[0].URL.RawQuery != "" {
		t.Fatalf("path %s", d.reqs[0].URL)
	}
	if strings.Contains(errOut.String(), testToken[4:]) {
		t.Fatal("token in the log")
	}
}

func TestBridgeTokenSources(t *testing.T) {
	d := newDashboard(t)
	one := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

	// None: a usage error naming mcp login.
	env, _, _ := testEnv(t, one)
	err := Main([]string{d.srv.URL}, env)
	if exitCode(err) != cliutil.Usage || !strings.Contains(err.Error(), "mcp login") {
		t.Fatalf("no token: %v", err)
	}
	// Never an argument, never echoed.
	err = Main([]string{d.srv.URL, testToken}, env)
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("token argument: %v", err)
	}
	// --token-file: private-file rules.
	f := filepath.Join(t.TempDir(), "tok")
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(f, []byte(testToken+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(f, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := Main([]string{d.srv.URL, "--token-file", f}, env); err == nil {
			t.Fatal("0644 token file accepted")
		}
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := cliutil.WriteSecretFile(f, testToken); err != nil {
		t.Fatal(err)
	}
	env, out, _ := testEnv(t, one)
	if err := Main([]string{d.srv.URL, "--token-file", f}, env); err != nil || len(lines(out.String())) != 1 {
		t.Fatalf("token file: %v %s", err, out)
	}
	// --token-file wins over the environment.
	env, out, _ = testEnv(t, one)
	env.Getenv = func(string) string { return "ask_wrongwrongwrongwrongwrongwrongwrong" }
	if err := Main([]string{d.srv.URL, "--token-file=" + f}, env); err != nil || strings.Contains(out.String(), "refused") {
		t.Fatalf("order: %v %s", err, out)
	}
	// A refused token becomes a JSON-RPC error naming mcp login.
	env, out, _ = testEnv(t, one)
	env.Getenv = func(string) string { return "ask_wrongwrongwrongwrongwrongwrongwrong" }
	if err := Main([]string{d.srv.URL}, env); err != nil || !strings.Contains(out.String(), "mcp login") {
		t.Fatalf("401: %v %s", err, out)
	}
}

func TestBridgeTransportRules(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://dash.example.com":           true,
		"https://dash.example.com/mcp":       true,
		"http://127.0.0.1:7878":              true,
		"http://localhost:7878/":             true,
		"http://dash.example.com:7878":       false,
		"https://user:pw@dash.example.com":   false,
		"https://dash.example.com/?token=x":  false,
		"ftp://dash.example.com":             false,
		"https://dash.example.com/#fragment": false,
	} {
		_, err := ParseDashboardURL(raw, false)
		if (err == nil) != ok {
			t.Errorf("%s: %v", raw, err)
		}
	}
	if u, err := ParseDashboardURL("http://dash.example.com:7878/mcp", true); err != nil || u.String() != "http://dash.example.com:7878" {
		t.Fatalf("--allow-http: %v %v", u, err)
	}
	// No redirect is followed: the token never goes to another path or host.
	d := newDashboard(t)
	env, out, _ := testEnv(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	env.Getenv = func(string) string { return testToken }
	if err := Main([]string{d.srv.URL + "/elsewhere"}, env); err != nil {
		t.Fatal(err)
	}
	if len(d.reqs) != 1 || !strings.Contains(out.String(), "HTTP 302") {
		t.Fatalf("redirect followed: %d requests, %s", len(d.reqs), out)
	}
}

func TestLogin(t *testing.T) {
	d := newDashboard(t)
	env, out, _ := testEnv(t, testToken+"\n")
	if err := Main([]string{"login", d.srv.URL}, env); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Token saved; this dashboard answers read-only MCP calls.") {
		t.Fatalf("output: %s", out)
	}
	if strings.Contains(out.String(), testToken) {
		t.Fatal("token echoed")
	}
	p := tokenPath(env.Home)
	fi, err := os.Lstat(p)
	if err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("file mode: %v %v", fi, err)
	}
	if di, _ := os.Lstat(filepath.Dir(p)); runtime.GOOS != "windows" && di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", di.Mode().Perm())
	}
	if len(d.body) != 1 || !strings.Contains(d.body[0], `"tools/list"`) {
		t.Fatalf("check call: %v", d.body)
	}
	// The saved token is used for that dashboard, and refused for another.
	env.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	out.Reset()
	if err := Main([]string{d.srv.URL}, env); err != nil || len(lines(out.String())) != 1 {
		t.Fatalf("saved token: %v %s", err, out)
	}
	other := newDashboard(t)
	if err := Main([]string{other.srv.URL}, env); err == nil || !strings.Contains(err.Error(), "another dashboard") {
		t.Fatalf("token sent to another dashboard: %v", err)
	}
	if len(other.reqs) != 0 {
		t.Fatal("request made to the other dashboard")
	}
	// Login again replaces the file by rename.
	env.Stdin = strings.NewReader(testToken + "\n")
	if err := Main([]string{"login", d.srv.URL}, env); err != nil {
		t.Fatal(err)
	}
	// A refused token saves nothing.
	env2, _, _ := testEnv(t, "ask_wrongwrongwrongwrongwrongwrongwrong\n")
	err = Main([]string{"login", d.srv.URL}, env2)
	if exitCode(err) != cliutil.AuthRefused {
		t.Fatalf("refused token: %v", err)
	}
	if _, err := os.Lstat(tokenPath(env2.Home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused token saved")
	}
	// Not a token at all.
	env3, _, _ := testEnv(t, "hunter2\n")
	if err := Main([]string{"login", d.srv.URL}, env3); exitCode(err) != cliutil.Usage {
		t.Fatalf("garbage: %v", err)
	}
}

func TestLoginTerminalAndSymlink(t *testing.T) {
	d := newDashboard(t)
	env, _, _ := testEnv(t, "")
	prompted := ""
	env.StdinTTY = func() bool { return true }
	env.ReadHidden = func(p string) (string, error) { prompted = p; return testToken + "\n", nil }
	if err := Main([]string{"login", d.srv.URL}, env); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompted, "API token") {
		t.Fatalf("prompt %q", prompted)
	}
	// A symlink at the target is refused, never followed.
	p := tokenPath(env.Home)
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("keep\n"), 0o600)
	os.Remove(p)
	if err := os.Symlink(victim, p); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skip("creating a symlink requires a Windows privilege or Developer Mode")
		}
		t.Fatal(err)
	}
	if err := Main([]string{"login", d.srv.URL}, env); err == nil {
		t.Fatal("symlinked target accepted")
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep\n" {
		t.Fatal("wrote through the symlink")
	}
	// And the bridge will not read through it either.
	env.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if err := Main([]string{d.srv.URL}, env); err == nil {
		t.Fatal("symlinked token file read")
	}
	// A config dir open to others is refused.
	if runtime.GOOS != "windows" {
		os.Remove(p)
		os.Chmod(filepath.Dir(p), 0o755)
		if err := Main([]string{"login", d.srv.URL}, env); err == nil || !strings.Contains(err.Error(), "chmod 700") {
			t.Fatalf("open dir: %v", err)
		}
	}
}

func exitCode(err error) int {
	var e *cliutil.Error
	if errors.As(err, &e) {
		return e.Code
	}
	if err != nil {
		return 1
	}
	return 0
}

func httpHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}
}
