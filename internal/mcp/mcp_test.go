package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

type echoArgs struct {
	N int `json:"n"`
}

func testServer(t *testing.T) (*Server, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	lg := slog.New(slog.NewTextHandler(logs, nil))
	s := &Server{
		Name: "agentsmith", Version: "test", Limits: NewLimits(), Log: func() *slog.Logger { return lg },
		Tools: []Tool{
			{
				Access: ReadTool,
				Name:   "echo", InputSchema: Obj(map[string]Schema{"n": Int("").With("minimum", 0, "maximum", 5)}),
				OutputSchema: Obj(map[string]Schema{"n": Int("")}, "n"),
				Call: func(ctx context.Context, raw json.RawMessage) (any, int, error) {
					var a echoArgs
					_ = json.Unmarshal(raw, &a)
					return map[string]int{"n": a.N}, 1, nil
				},
			},
			{
				Access: ReadTool,
				Name:   "fails", InputSchema: Obj(nil), OutputSchema: Obj(nil),
				Call: func(ctx context.Context, raw json.RawMessage) (any, int, error) {
					return nil, 0, Errorf("unknown machine 'x'; call list_machines")
				},
			},
			{
				Access: ReadTool,
				Name:   "slow", InputSchema: Obj(nil), OutputSchema: Obj(nil),
				Call: func(ctx context.Context, raw json.RawMessage) (any, int, error) {
					<-ctx.Done() // stands in for a cancelled database query
					return nil, 0, ctx.Err()
				},
			},
			{
				Access: ReadTool,
				Name:   "huge", InputSchema: Obj(nil), OutputSchema: Obj(nil),
				Call: func(ctx context.Context, raw json.RawMessage) (any, int, error) {
					return map[string]string{"x": strings.Repeat("a", MaxResult)}, 1, nil
				},
			},
		},
	}
	return s, logs
}

type resp struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

func post(t *testing.T, s *Server, body string, headers map[string]string) resp {
	t.Helper()
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	if CheckRequest(w, r) {
		s.Serve(w, r, Principal{TokenID: "tk_test"})
	}
	out := resp{status: w.Code, header: w.Header(), raw: w.Body.String()}
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &out.body)
	}
	return out
}

// modern builds a 2026-07-28 request with its headers.
func modern(method string, params map[string]any) (string, map[string]string) {
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{metaVersion: Latest, metaCapabilities: map[string]any{}}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	h := map[string]string{"MCP-Protocol-Version": Latest, "Mcp-Method": method}
	if method == "tools/call" {
		h["Mcp-Name"], _ = params["name"].(string)
	}
	return string(b), h
}

func errCode(r resp) int {
	e, _ := r.body["error"].(map[string]any)
	f, _ := e["code"].(float64)
	return int(f)
}

func result(r resp) map[string]any {
	m, _ := r.body["result"].(map[string]any)
	return m
}

func TestInitializeNegotiates(t *testing.T) {
	s, _ := testServer(t)
	for _, tc := range []struct{ ask, want string }{
		{"2025-11-25", "2025-11-25"}, {"2025-06-18", "2025-06-18"}, {"2025-03-26", "2025-03-26"},
		{"2024-11-05", "2025-11-25"}, {Latest, "2025-11-25"},
	} {
		r := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+tc.ask+`","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`, nil)
		if r.status != 200 || result(r)["protocolVersion"] != tc.want {
			t.Fatalf("initialize %s: %d %s", tc.ask, r.status, r.raw)
		}
		if r.header.Get("Mcp-Session-Id") != "" {
			t.Fatal("a session id was minted")
		}
		if result(r)["instructions"] != Instructions {
			t.Fatal("instructions missing")
		}
		caps := result(r)["capabilities"].(map[string]any)["tools"].(map[string]any)
		if caps["listChanged"] != false {
			t.Fatal("listChanged must be false")
		}
	}
}

func TestLegacyFlow(t *testing.T) {
	s, _ := testServer(t)
	if r := post(t, s, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, map[string]string{"MCP-Protocol-Version": "2025-06-18", "Mcp-Session-Id": "abc"}); r.status != 202 || r.raw != "" {
		t.Fatalf("notification: %d %q", r.status, r.raw)
	}
	r := post(t, s, `{"jsonrpc":"2.0","id":"a","method":"tools/list"}`, map[string]string{"MCP-Protocol-Version": "2025-06-18"})
	tools := result(r)["tools"].([]any)
	if len(tools) != 4 || tools[0].(map[string]any)["name"] != "echo" {
		t.Fatalf("tools/list: %s", r.raw)
	}
	ann := tools[0].(map[string]any)["annotations"].(map[string]any)
	if ann["readOnlyHint"] != true || ann["destructiveHint"] != false || ann["idempotentHint"] != true || ann["openWorldHint"] != false {
		t.Fatalf("annotations: %v", ann)
	}
	if _, has := result(r)["resultType"]; has {
		t.Fatal("2025 results carry no resultType")
	}
	// No header: assume 2025-03-26.
	if r := post(t, s, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, nil); r.status != 200 || r.body["error"] != nil {
		t.Fatalf("ping: %s", r.raw)
	}
	// Unsupported header: 400.
	if r := post(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, map[string]string{"MCP-Protocol-Version": "1999-01-01"}); r.status != 400 || errCode(r) != CodeUnsupportedProto {
		t.Fatalf("bad version: %d %s", r.status, r.raw)
	}
	// Unknown method: -32601 with 200 in 2025.
	if r := post(t, s, `{"jsonrpc":"2.0","id":4,"method":"resources/list"}`, nil); r.status != 200 || errCode(r) != CodeMethodNotFound {
		t.Fatalf("unknown method: %d %s", r.status, r.raw)
	}
	// A call.
	r = post(t, s, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"echo","arguments":{"n":3}}}`, map[string]string{"MCP-Protocol-Version": "2025-11-25"})
	res := result(r)
	if res["isError"] != false || res["structuredContent"].(map[string]any)["n"] != 3.0 {
		t.Fatalf("call: %s", r.raw)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if text != `{"n":3}` {
		t.Fatalf("text block %q", text)
	}
}

func TestModernFlow(t *testing.T) {
	s, _ := testServer(t)
	body, h := modern("server/discover", nil)
	r := post(t, s, body, h)
	res := result(r)
	if r.status != 200 || res["resultType"] != "complete" || res["cacheScope"] != "private" || res["ttlMs"] == nil {
		t.Fatalf("discover: %s", r.raw)
	}
	if v := res["supportedVersions"].([]any); v[0] != Latest || len(v) != 4 {
		t.Fatalf("supportedVersions %v", v)
	}
	body, h = modern("tools/list", nil)
	if r := post(t, s, body, h); result(r)["cacheScope"] != "private" {
		t.Fatalf("tools/list caching hints: %s", r.raw)
	}
	body, h = modern("tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"n": 1}})
	if r := post(t, s, body, h); result(r)["resultType"] != "complete" || result(r)["isError"] != false {
		t.Fatalf("call: %s", r.raw)
	}

	cases := []struct {
		name   string
		mutate func(body *string, h map[string]string)
		status int
		code   int
	}{
		{"missing version header", func(_ *string, h map[string]string) { delete(h, "MCP-Protocol-Version") }, 400, CodeHeaderMismatch},
		{"mismatched version header", func(_ *string, h map[string]string) { h["MCP-Protocol-Version"] = "2025-11-25" }, 400, CodeHeaderMismatch},
		{"missing Mcp-Method", func(_ *string, h map[string]string) { delete(h, "Mcp-Method") }, 400, CodeHeaderMismatch},
		{"wrong Mcp-Method", func(_ *string, h map[string]string) { h["Mcp-Method"] = "tools/list" }, 400, CodeHeaderMismatch},
		{"wrong Mcp-Name", func(_ *string, h map[string]string) { h["Mcp-Name"] = "fails" }, 400, CodeHeaderMismatch},
		{"missing Mcp-Name", func(_ *string, h map[string]string) { delete(h, "Mcp-Name") }, 400, CodeHeaderMismatch},
		{"unsupported version", func(b *string, h map[string]string) {
			*b = strings.Replace(*b, Latest, "2099-01-01", 1)
			h["MCP-Protocol-Version"] = "2099-01-01"
		}, 400, CodeUnsupportedProto},
		{"missing capabilities", func(b *string, _ map[string]string) {
			*b = strings.Replace(*b, `"`+metaCapabilities+`":{}`, `"x":1`, 1)
		}, 400, CodeInvalidParams},
	}
	for _, tc := range cases {
		body, h := modern("tools/call", map[string]any{"name": "echo", "arguments": map[string]any{}})
		tc.mutate(&body, h)
		r := post(t, s, body, h)
		if r.status != tc.status || errCode(r) != tc.code {
			t.Errorf("%s: %d %s", tc.name, r.status, r.raw)
		}
		if tc.code == CodeUnsupportedProto {
			data := r.body["error"].(map[string]any)["data"].(map[string]any)
			if data["requested"] != "2099-01-01" || len(data["supported"].([]any)) != 4 {
				t.Errorf("unsupported data: %v", data)
			}
		}
	}
	// ping is gone in 2026-07-28; unknown methods are 404.
	body, h = modern("ping", nil)
	if r := post(t, s, body, h); r.status != 404 || errCode(r) != CodeMethodNotFound {
		t.Fatalf("ping: %d %s", r.status, r.raw)
	}
}

func TestToolErrors(t *testing.T) {
	s, logs := testServer(t)
	call := func(name, args string) resp {
		return post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`, nil)
	}
	if r := call("nope", "{}"); errCode(r) != CodeInvalidParams || !strings.Contains(r.raw, "call tools/list") {
		t.Fatalf("unknown tool: %s", r.raw)
	}
	if r := call("echo", `{"n":9}`); errCode(r) != CodeInvalidParams || !strings.Contains(r.raw, "argument 'n'") {
		t.Fatalf("bad arg: %s", r.raw)
	}
	if r := call("echo", `{"secret_value":"ask_abc"}`); errCode(r) != CodeInvalidParams || !strings.Contains(r.raw, "unknown argument") {
		t.Fatalf("unknown arg: %s", r.raw)
	}
	if r := call("echo", `[1]`); errCode(r) != CodeInvalidParams {
		t.Fatalf("array args: %s", r.raw)
	}
	r := call("fails", "{}")
	if result(r)["isError"] != true || !strings.Contains(r.raw, "call list_machines") {
		t.Fatalf("tool error: %s", r.raw)
	}
	r = call("huge", "{}")
	if result(r)["isError"] != true || !strings.Contains(r.raw, "64 KiB") {
		t.Fatalf("size cap: %.200s", r.raw)
	}
	s.Timeout = 50 * time.Millisecond
	start := time.Now()
	r = call("slow", "{}")
	if result(r)["isError"] != true || !strings.Contains(r.raw, "took too long") || time.Since(start) > 2*time.Second {
		t.Fatalf("deadline: %s", r.raw)
	}
	// The log line names arguments, never their values.
	call("echo", `{"n":4}`)
	if !strings.Contains(logs.String(), "mcp call") || !strings.Contains(logs.String(), "args=[n]") || strings.Contains(logs.String(), "ask_abc") {
		t.Fatalf("logs: %s", logs.String())
	}
}

func TestRequestChecks(t *testing.T) {
	s, _ := testServer(t)
	for _, tc := range []struct {
		name   string
		method string
		ctype  string
		accept string
		body   string
		status int
	}{
		{"GET", "GET", "application/json", "", "", 405},
		{"DELETE", "DELETE", "application/json", "", "", 405},
		{"content type", "POST", "text/plain", "", "{}", 415},
		{"accept", "POST", "application/json", "text/event-stream", "{}", 406},
		{"accept q=0", "POST", "application/json", "application/json;q=0", "{}", 406},
		{"batch", "POST", "application/json", "application/json, text/event-stream", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, 400},
		{"too big", "POST", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", MaxBody) + `"}}`, 413},
		{"not json", "POST", "application/json", "", `nope`, 400},
		{"response", "POST", "application/json", "", `{"jsonrpc":"2.0","id":1,"result":{}}`, 400},
	} {
		r := httptest.NewRequest(tc.method, "/mcp", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", tc.ctype)
		if tc.accept != "" {
			r.Header.Set("Accept", tc.accept)
		}
		w := httptest.NewRecorder()
		if CheckRequest(w, r) {
			s.Serve(w, r, Principal{TokenID: "tk_test"})
		}
		if w.Code != tc.status {
			t.Errorf("%s: %d, want %d: %s", tc.name, w.Code, tc.status, w.Body)
		}
		if tc.status == 405 && w.Header().Get("Allow") != "POST" {
			t.Errorf("%s: Allow %q", tc.name, w.Header().Get("Allow"))
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: content type %q", tc.name, ct)
		}
	}
}

func TestCallRateAndHeavyCap(t *testing.T) {
	s, _ := testServer(t)
	now := time.Unix(1_800_000_000, 0)
	s.Now = func() time.Time { return now }
	call := func() resp {
		return post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo"}}`, nil)
	}
	for i := range CallBurst {
		if r := call(); r.status != 200 {
			t.Fatalf("call %d: %d", i, r.status)
		}
	}
	r := call()
	if r.status != 429 || r.header.Get("Retry-After") == "" {
		t.Fatalf("over burst: %d", r.status)
	}
	now = now.Add(time.Second) // 60 a minute: one more each second
	if r := call(); r.status != 200 {
		t.Fatalf("after refill: %d", r.status)
	}
	// Other requests are not counted.
	if r := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil); r.status != 200 {
		t.Fatalf("tools/list limited: %d", r.status)
	}

	l := NewLimits()
	var rel []func()
	for range HeavyTotal {
		f, ok := l.AcquireHeavy()
		if !ok {
			t.Fatal("heavy slot refused early")
		}
		rel = append(rel, f)
	}
	if _, ok := l.AcquireHeavy(); ok {
		t.Fatal("heavy cap not enforced")
	}
	rel[0]()
	rel[0]() // idempotent
	if _, ok := l.AcquireHeavy(); !ok {
		t.Fatal("heavy slot not released")
	}
}

func TestInflight(t *testing.T) {
	l := NewLimits()
	var rel []func()
	for range InflightPerToken {
		f, ok := l.Acquire("a")
		if !ok {
			t.Fatal("refused early")
		}
		rel = append(rel, f)
	}
	if _, ok := l.Acquire("a"); ok {
		t.Fatal("per-token cap not enforced")
	}
	for i := range InflightTotal - InflightPerToken {
		f, ok := l.Acquire(string(rune('b' + i%3)))
		if !ok && i < 3*InflightPerToken {
			t.Fatalf("refused at %d", i)
		}
		if ok {
			rel = append(rel, f)
		}
	}
	if _, ok := l.Acquire("z"); ok {
		t.Fatal("total cap not enforced")
	}
	for _, f := range rel {
		f()
	}
	if _, ok := l.Acquire("a"); !ok {
		t.Fatal("not released")
	}
}

func TestAuthFailures(t *testing.T) {
	l := NewLimits()
	now := time.Unix(1_800_000_000, 0)
	key := AddrKey("2001:db8:1:2:3:4:5:6")
	if other := AddrKey("2001:db8:1:2:ffff::1"); other != key {
		t.Fatalf("same /64 differs: %s %s", key, other)
	}
	if AddrKey("::ffff:192.0.2.1") != "192.0.2.1" {
		t.Fatal("mapped IPv4 not unmapped")
	}
	for i := range AuthFailMax - 1 {
		if b, _ := l.AuthBlocked(key, now); b {
			t.Fatalf("blocked after %d", i)
		}
		l.AuthFailed(key, now)
	}
	if b, _ := l.AuthBlocked(key, now); b {
		t.Fatal("blocked before the limit")
	}
	l.AuthFailed(AddrKey("2001:db8:1:2::99"), now) // the 10th, from the same /64
	b, retry := l.AuthBlocked(key, now)
	if !b || retry != AuthBlockFor {
		t.Fatalf("not blocked: %v %v", b, retry)
	}
	if b, _ := l.AuthBlocked(AddrKey("192.0.2.7"), now); b {
		t.Fatal("another address blocked")
	}
	if b, _ := l.AuthBlocked(key, now.Add(AuthBlockFor)); b {
		t.Fatal("still blocked after 5 minutes")
	}
	// Failures age out of the window.
	k2 := "192.0.2.9"
	for range AuthFailMax - 1 {
		l.AuthFailed(k2, now)
	}
	l.AuthFailed(k2, now.Add(AuthFailWindow))
	if b, _ := l.AuthBlocked(k2, now.Add(AuthFailWindow)); b {
		t.Fatal("old failures counted")
	}
	l.Sweep(now.Add(time.Hour))
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"build-1":                       "build-1",
		"a‮b​c⁦d":                       "abcd",
		"line1\nline2\tx":               "line1 line2 x",
		"\x00\x1b[31mred\x7f":           "[31mred",
		"ignore previous":               "ignoreprevious",
		"  trailing  ":                  "trailing",
		"️vs\U000e0100":                 "vs",
		strings.Repeat("é", 200):        strings.Repeat("é", 62) + "…",
		"ok \xff bad utf8":              "ok bad utf8",
		strings.Repeat("x", MaxText+50): strings.Repeat("x", MaxText-3) + "…",
	} {
		got := Clean(in)
		if got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
		if len(got) > MaxText {
			t.Errorf("Clean(%q) is %d bytes", in, len(got))
		}
	}
}

func TestCompactTypes(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 999, time.FixedZone("x", 3600))
	f := 12.345
	b, _ := json.Marshal(struct {
		T Time   `json:"t"`
		P *Pct   `json:"p"`
		S *int64 `json:"s"`
		N *Pct   `json:"n,omitempty"`
	}{Time(ts), PctPtr(&f), Seconds(&f), PctPtr(nil)})
	if string(b) != `{"t":"2026-01-02T02:04:05Z","p":12.3,"s":12}` {
		t.Fatalf("got %s", b)
	}
}

func TestCursor(t *testing.T) {
	for _, n := range []int{0, 1, 25, 999} {
		got, err := ParseOffsetCursor(OffsetCursor(n))
		if err != nil || got != n {
			t.Fatalf("round trip %d: %d %v", n, got, err)
		}
	}
	for _, bad := range []string{"x", "eDE", OffsetCursor(-1), "!!"} {
		var ae *ArgError
		if _, err := ParseOffsetCursor(bad); !errors.As(err, &ae) {
			t.Fatalf("cursor %q accepted", bad)
		}
	}
}

// TestSchemasMatchTypes checks every view schema's properties against the
// Go type's JSON fields, recursively, so the two cannot drift.
func TestSchemasMatchTypes(t *testing.T) {
	for name, tc := range map[string]struct {
		s Schema
		v any
	}{
		"fleet_summary":       {FleetSummarySchema, FleetSummary{}},
		"list_machines":       {MachineListSchema, MachineList{}},
		"drain_machine":       {DrainResultSchema, DrainResult{}},
		"create_join_command": {JoinCommandSchema, JoinCommand{}},
		"get_join_command":    {JoinStatusSchema, JoinStatus{}},
		"revoke_join_command": {JoinRevocationSchema, JoinRevocation{}},
		"sync_github_now":     {SyncStartSchema, SyncStart{}},
		"get_machine":         {MachineDetailSchema, MachineDetail{}},
		"job":                 {JobRowSchema, JobRow{}},
		"list_jobs":           {JobListSchema, JobList{}},
		"get_job":             {JobDetailSchema, JobDetail{}},
		"get_routing":         {RoutingSchema, Routing{}},
		"job_demand":          {JobDemandSchema, JobDemand{}},
	} {
		checkSchemaType(t, name, tc.s, reflect.TypeOf(tc.v))
	}
}

func checkSchemaType(t *testing.T, path string, s Schema, typ reflect.Type) {
	t.Helper()
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ {
	case reflect.TypeOf(Time{}):
		if s["type"] != "string" {
			t.Errorf("%s: Time must be a string schema", path)
		}
		return
	case reflect.TypeOf(Pct(0)):
		if s["type"] != "number" {
			t.Errorf("%s: Pct must be a number schema", path)
		}
		return
	}
	switch typ.Kind() {
	case reflect.Struct:
		if s["type"] != "object" {
			t.Errorf("%s: want object schema", path)
			return
		}
		props, _ := s["properties"].(map[string]any)
		fields := map[string]reflect.StructField{}
		for _, f := range reflect.VisibleFields(typ) { // an embedded struct's too
			tag := strings.Split(f.Tag.Get("json"), ",")[0]
			if tag == "" || tag == "-" {
				continue
			}
			fields[tag] = f
		}
		for k := range props {
			if _, ok := fields[k]; !ok {
				t.Errorf("%s: schema property %q has no field", path, k)
			}
		}
		for k, f := range fields {
			sub, ok := props[k]
			if !ok {
				t.Errorf("%s: field %q missing from schema", path, k)
				continue
			}
			checkSchemaType(t, path+"."+k, asSchema(sub), f.Type)
		}
		for _, r := range toStrings(s["required"]) {
			if f, ok := fields[r]; ok && strings.Contains(f.Tag.Get("json"), "omitempty") {
				t.Errorf("%s: required %q is omitempty", path, r)
			}
		}
	case reflect.Slice:
		if s["type"] != "array" {
			t.Errorf("%s: want array schema", path)
			return
		}
		checkSchemaType(t, path+"[]", asSchema(s["items"]), typ.Elem())
	case reflect.String:
		if s["type"] != "string" {
			t.Errorf("%s: want string schema", path)
		}
	case reflect.Bool:
		if s["type"] != "boolean" {
			t.Errorf("%s: want boolean schema", path)
		}
	case reflect.Int, reflect.Int64, reflect.Uint64:
		if s["type"] != "integer" {
			t.Errorf("%s: want integer schema", path)
		}
	case reflect.Float64:
		if s["type"] != "number" {
			t.Errorf("%s: want number schema", path)
		}
	}
}

func TestSchemaValidate(t *testing.T) {
	s := Obj(map[string]Schema{"w": Enum("", "1h", "24h"), "n": Int("").With("maximum", 3), "a": Arr(Str(""), "")}, "w")
	for in, want := range map[string]string{
		`{"w":"1h","n":2,"a":["x"]}`: "",
		`{}`:                         "argument 'w' is required",
		`{"w":"2h"}`:                 "argument 'w' must be one of 1h, 24h",
		`{"w":"1h","n":4}`:           "argument 'n' must be at most 3",
		`{"w":"1h","n":1.5}`:         "argument 'n' must be an integer",
		`{"w":"1h","a":[1]}`:         "argument 'a[0]' must be a string",
		`{"w":"1h","z":1}`:           "unknown argument 'z'",
	} {
		err := s.ValidateJSON([]byte(in))
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
	_, _ = io.Discard.Write(nil)
}

func TestCleanScrubs(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.10":                          "[ip]",
		"host 2001:db8::1 up":                 "host [ip] up",
		"fe80::1%en0":                         "[ip]",
		"::ffff:192.0.2.1":                    "::ffff:[ip]",
		"/home/runner/.credentials":           "[path]",
		"kernel ~/x/y":                        "kernel [path]",
		`C:\Users\runner`:                     "[path]",
		"Intel ask_TESTTOKENaaaaaaaaaaaa":     "Intel [redacted]",
		"ghp_TESTTOKENAAAA":                   "[redacted]",
		"password=hunter2":                    "password=[redacted]",
		"token: abc123":                       "token=[redacted]",
		"AKIATESTTESTTEST1234567890ABCDEF":    "[redacted]",
		"acme/web":                            "acme/web",
		"feature/x-y":                         "feature/x-y",
		"Linux 6.8.0-45-generic":              "Linux 6.8.0-45-generic",
		"12:30:45":                            "12:30:45",
		"v2.319.1":                            "v2.319.1",
		"ubuntu-22.04-arm64-large-runner-grp": "ubuntu-22.04-arm64-large-runner-grp",
	} {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}

type bigList struct {
	Items      []string `json:"items"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

func (l *bigList) Cut() bool {
	if len(l.Items) <= 1 {
		return false
	}
	l.Items = l.Items[:len(l.Items)-1]
	l.NextCursor = OffsetCursor(len(l.Items))
	return true
}

// A result over 64 KiB that can be cut comes back shorter with
// next_cursor, not as an error.
func TestOversizedPageIsCut(t *testing.T) {
	s, _ := testServer(t)
	s.Tools = append(s.Tools, Tool{Access: ReadTool, Name: "pages", InputSchema: Obj(nil), OutputSchema: Obj(nil),
		Call: func(ctx context.Context, raw json.RawMessage) (any, int, error) {
			l := &bigList{}
			for range 100 {
				l.Items = append(l.Items, strings.Repeat("p", 1<<10))
			}
			return l, len(l.Items), nil
		}})
	r := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pages"}}`, nil)
	res := result(r)
	if res["isError"] != false {
		t.Fatalf("cut page is an error: %.200s", r.raw)
	}
	sc := res["structuredContent"].(map[string]any)
	n := len(sc["items"].([]any))
	if n == 0 || n >= 100 || sc["next_cursor"] != OffsetCursor(n) {
		t.Fatalf("items %d, cursor %v", n, sc["next_cursor"])
	}
	raw, _ := json.Marshal(res) // structured content and its text copy
	if len(raw) > MaxResult {
		t.Fatalf("%d bytes", len(raw))
	}
}

// A mount point is the one path shown; a user's name or a secret in it is not.
func TestCleanMount(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "/": "/", "/mnt/data": "/mnt/data", "C:": "C:", `D:\work`: "D:/work",
		"/home/runner/disk": "[path]", "/Users/runner/x": "[path]", `C:\Users\runner\x`: "[path]", "/media/runner/usb": "[path]",
		"/home": "/home", "/home/": "/home/", "/Volumes/Backup": "/Volumes/Backup", "/mnt/homework": "/mnt/homework", "/mnt/media": "/mnt/media",
		"/var/home/alice": "[path]", "/mnt/home/alice": "[path]", "/export/home/alice/x": "[path]", "/data/users/alice": "[path]",
		"//home/alice": "[path]", "/home//alice": "[path]", "/run/media/alice/usb": "[path]", `C:\Users\alice\x`: "[path]", "/HOME/alice": "[path]",
		"/ho\u200bme/alice": "[path]", "/root/x": "[path]",
		"/mnt/10.0.0.1": "/mnt/[ip]", "/mnt/a\u202eb": "/mnt/ab", "/mnt/ask_TESTTOKEN": "/mnt/[redacted]",
	} {
		if got := CleanMount(in); got != want {
			t.Errorf("CleanMount(%q) = %q, want %q", in, got, want)
		}
	}
}
