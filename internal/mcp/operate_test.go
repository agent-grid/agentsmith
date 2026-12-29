package mcp

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// A registration mistake must never make a granted tool public or let a
// write bypass the write limiter.
func TestOperateToolClassification(t *testing.T) {
	for _, name := range []string{"create_join_command", "get_join_command", "revoke_join_command", "sync_github_now"} {
		p := Principal{TokenID: "tk_test", OperateTools: []string{name}}
		for _, access := range []ToolAccess{ReadTool, OperateReadTool, OperateWriteTool} {
			want := access == OperateWriteTool
			if name == "get_join_command" {
				want = access == OperateReadTool
			}
			if p.allows(Tool{Name: name, Access: access}) != want {
				t.Fatalf("incorrect access for %s (%d)", name, access)
			}
		}
	}
}

func TestOperateWriteAdmission(t *testing.T) {
	s, _ := testServer(t)
	s.Log = func() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
	now := time.Unix(1_800_000_000, 0)
	s.Now = func() time.Time { return now }
	firstStarted, finishFirst := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(finishFirst) })
	s.Tools = append(s.Tools, Tool{
		Name: "drain_machine", Access: OperateWriteTool, InputSchema: Obj(nil),
		Call: func(ctx context.Context, _ json.RawMessage) (any, int, error) {
			if _, id := OperateActor(ctx); id == "tk_first" {
				close(firstStarted)
				<-finishFirst
			}
			return struct{}{}, 0, nil
		},
	}, Tool{
		Name: "undrain_machine", Access: OperateWriteTool, InputSchema: Obj(nil),
		Call: func(context.Context, json.RawMessage) (any, int, error) { return struct{}{}, 0, nil },
	})
	request := func(id, name string, tools ...string) resp {
		body, headers := modern("tools/call", map[string]any{"name": name})
		r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.Serve(w, r, Principal{TokenID: id, OperateTools: tools})
		out := resp{status: w.Code, raw: w.Body.String()}
		_ = json.Unmarshal(w.Body.Bytes(), &out.body)
		return out
	}
	const drain, undrain = "drain_machine", "undrain_machine"
	if hidden, typo := request("tk_first", drain), request("tk_first", "typo"); hidden.status != 400 ||
		errCode(hidden) != CodeInvalidParams || hidden.raw != typo.raw {
		t.Fatal("modern protocol distinguishes a hidden tool from an unknown tool")
	}

	firstResult := make(chan resp, 1)
	go func() { defer close(firstResult); firstResult <- request("tk_first", drain, drain) }()
	defer func() { finish(); <-firstResult }() // also when a check stops the test
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first handler did not start")
	}
	if r := request("tk_first", undrain, undrain); result(r)["isError"] != true ||
		!strings.Contains(r.raw, "write limit reached; try again in 1 min") {
		t.Fatalf("same token's concurrent write: %s", r.raw)
	}
	if r := request("tk_second", undrain, undrain); result(r)["isError"] != false {
		t.Fatalf("another token's write was refused: %s", r.raw)
	}
	if r := request("tk_first", "echo"); result(r)["isError"] != false {
		t.Fatalf("read was refused while write in flight: %s", r.raw)
	}
	s.Limits.Sweep(now.Add(2 * time.Hour))
	if r := request("tk_first", undrain, undrain); result(r)["isError"] != true {
		t.Fatal("sweep discarded an active write slot")
	}
	finish()
	if r := <-firstResult; result(r)["isError"] != false {
		t.Fatalf("first write failed: %s", r.raw)
	}
	for i := 1; i < WritesPerHour; i++ {
		if r := request("tk_first", undrain, undrain); result(r)["isError"] != false {
			t.Fatalf("write %d: %s", i+1, r.raw)
		}
	}
	if r := request("tk_first", undrain, undrain); result(r)["isError"] != true ||
		!strings.Contains(r.raw, "write limit reached; try again in 60 min") {
		t.Fatalf("hourly cap: %s", r.raw)
	}
	now = now.Add(time.Hour - time.Second)
	if r := request("tk_first", undrain, undrain); result(r)["isError"] != true ||
		!strings.Contains(r.raw, "write limit reached; try again in 1 min") {
		t.Fatalf("just before rate window ends: %s", r.raw)
	}
	now = now.Add(time.Second)
	if r := request("tk_first", undrain, undrain); result(r)["isError"] != false {
		t.Fatalf("at rate window boundary: %s", r.raw)
	}
}
