package mcpbridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/server"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// realDashboard runs the actual dashboard handler on loopback with one
// read token, so the bridge sees the server's real error bodies.
func realDashboard(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	st, err := store.Open(store.Memory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ts := httptest.NewUnstartedServer(nil)
	addr := ts.Listener.Addr().String()
	srv, err := server.New(server.Config{Listen: addr, PublicURL: "http://" + addr}, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = srv.Handler()
	ts.Start()
	t.Cleanup(ts.Close)
	sum := sha256.Sum256([]byte(testToken))
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.CreateAPIToken(t.Context(), store.APITokenRow{ID: "tk_bridgetest00000", Name: "bridge", Scope: store.APIScopeRead,
		CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)}, hex.EncodeToString(sum[:]), store.ActorCLI); err != nil {
		t.Fatal(err)
	}
	return ts, "http://" + addr
}

type rpcOut struct {
	ID    json.RawMessage `json:"id"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Result json.RawMessage `json:"result"`
}

func runBridge(t *testing.T, url, token, in string) []rpcOut {
	t.Helper()
	env, out, _ := testEnv(t, in)
	env.Getenv = func(k string) string {
		if k == envToken {
			return token
		}
		return ""
	}
	if err := Main([]string{url}, env); err != nil {
		t.Fatal(err)
	}
	var res []rpcOut
	for _, l := range lines(out.String()) {
		var r rpcOut
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("stdout line not JSON-RPC: %q", l)
		}
		res = append(res, r)
	}
	return res
}

// A 401 or 429 from the real dashboard (a JSON-RPC error with id null)
// reaches the client as an error with the request's own id and a plain
// message (slot 2 review of #141).
func TestBridgeRealServerErrorsKeepTheID(t *testing.T) {
	_, url := realDashboard(t)
	bad := "ask_" + strings.Repeat("b", 52)

	// 401: wrong token.
	res := runBridge(t, url, bad, `{"jsonrpc":"2.0","id":"req-7","method":"tools/list"}`)
	if len(res) != 1 || string(res[0].ID) != `"req-7"` || res[0].Error == nil || !strings.Contains(res[0].Error.Message, "Token expired or revoked; run `agentsmith mcp login") {
		t.Fatalf("401: %+v", res)
	}
	// 429: the address is now past 10 failures.
	var in []string
	for i := range 12 {
		in = append(in, `{"jsonrpc":"2.0","id":`+string(rune('0'+i%10))+`,"method":"tools/list"}`)
	}
	res = runBridge(t, url, bad, strings.Join(in, "\n"))
	last := res[len(res)-1]
	if string(last.ID) != string(rune('0'+11%10)) || last.Error == nil || !strings.Contains(last.Error.Message, "Rate limited; retry after ") || !strings.Contains(last.Error.Message, " s") {
		t.Fatalf("429: %+v", last)
	}
	// A valid token from that blocked address is still answered, with its id.
	res = runBridge(t, url, testToken, `{"jsonrpc":"2.0","id":42,"method":"tools/list"}`)
	if len(res) != 1 || string(res[0].ID) != "42" || res[0].Result == nil {
		t.Fatalf("valid token: %+v", res)
	}
}

// Only a response whose id matches the request reaches stdout: a
// server-initiated request or another id is dropped and answered as an
// error for the client's own id.
func TestBridgeDropsUnmatchedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"server request": `{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage","params":{}}`,
		"other id":       `{"jsonrpc":"2.0","id":2,"result":{}}`,
		"no result":      `{"jsonrpc":"2.0","id":1}`,
	} {
		srv := testutil.NewServer(t, httpHandler(body))
		res := runBridge(t, srv.URL, testToken, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		srv.Close()
		if len(res) != 1 || string(res[0].ID) != "1" || res[0].Error == nil || res[0].Result != nil {
			t.Fatalf("%s: %+v", name, res)
		}
	}
}
