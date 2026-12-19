package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseCommand(t *testing.T) {
	tests := []struct {
		in       string
		wantCmd  string
		wantArgs string
		wantOK   bool
	}{
		{in: "/status", wantCmd: "/status", wantOK: true},
		{in: "  /STATUS@AgentSmithBot  ", wantCmd: "/status", wantOK: true},
		{in: "/ci acme/web", wantCmd: "/ci", wantArgs: "acme/web", wantOK: true},
		{in: "/runs@My_Bot   acme/web  extra  ", wantCmd: "/runs", wantArgs: "acme/web  extra", wantOK: true},
		{in: "/load_1", wantCmd: "/load_1", wantOK: true},
		{in: "hello world", wantOK: false},
		{in: "/", wantOK: false},
		{in: "/@MyBot", wantOK: false},
		{in: "/usr/bin/env", wantOK: false},
		{in: "", wantOK: false},
	}

	for _, tc := range tests {
		cmd, args, ok := ParseCommand(tc.in)
		if ok != tc.wantOK || cmd != tc.wantCmd || args != tc.wantArgs {
			t.Errorf("ParseCommand(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.in, cmd, args, ok, tc.wantCmd, tc.wantArgs, tc.wantOK)
		}
	}
}

func TestPollerOffsetAuthAndCommandDispatch(t *testing.T) {
	const token = "123456:TESTTOKEN_poller_secret"
	const allowedChat = "-100987654321"

	var (
		mu          sync.Mutex
		pollQueries []string
		pollPaths   []string
		gotCmds     []string
		gotReplies  []string
		pollCount   atomic.Int32
	)
	doneCh := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := pollCount.Add(1)
		mu.Lock()
		pollPaths = append(pollPaths, r.URL.Path)
		pollQueries = append(pollQueries, r.URL.RawQuery)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// Batch contains:
			// 1. unauthorized chat (must be ignored, offset must advance)
			// 2. non-command chatter in authorized chat (ignored, offset advances)
			// 3. valid /ci@BotName acme/web command in authorized chat
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": [
					{"update_id": 100, "message": {"message_id": 1, "chat": {"id": 999999}, "text": "/status"}},
					{"update_id": 101, "message": {"message_id": 2, "chat": {"id": -100987654321}, "text": "just chatting"}},
					{"update_id": 102, "message": {"message_id": 3, "chat": {"id": -100987654321}, "text": "/ci@AgentSmithBot   acme/web  "}}
				]
			}`))
		case 2:
			// Second poll must pass offset=103 and receive a second command.
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": [
					{"update_id": 103, "message": {"message_id": 4, "chat": {"id": -100987654321}, "text": "/STATUS"}}
				]
			}`))
		case 3:
			// Third poll verifies offset=104, then signals completion.
			_, _ = w.Write([]byte(`{"ok": true, "result": []}`))
			select {
			case <-doneCh:
			default:
				close(doneCh)
			}
		default:
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	p := NewPoller(PollerOptions{
		Token:       token,
		ChatID:      allowedChat,
		Enabled:     true,
		BaseURL:     srv.URL,
		PollTimeout: 25 * time.Second,
		MinBackoff:  5 * time.Millisecond,
		MaxBackoff:  20 * time.Millisecond,
		Handler: func(_ context.Context, cmd, args string) string {
			mu.Lock()
			gotCmds = append(gotCmds, cmd+"|"+args)
			mu.Unlock()
			return "reply:" + cmd + ":" + args
		},
		Reply: func(_ context.Context, text string) error {
			mu.Lock()
			gotReplies = append(gotReplies, text)
			mu.Unlock()
			return nil
		},
	})
	defer p.Close()

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for poller offset progression")
	}
	p.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(pollPaths) < 3 {
		t.Fatalf("poll count = %d, want >= 3", len(pollPaths))
	}
	for i := 0; i < 3; i++ {
		if pollPaths[i] != "/bot"+token+"/getUpdates" {
			t.Fatalf("poll[%d] path = %q", i, pollPaths[i])
		}
	}
	if !strings.Contains(pollQueries[0], "offset=0") ||
		!strings.Contains(pollQueries[0], "timeout=25") ||
		!strings.Contains(pollQueries[0], "allowed_updates=%5B%22message%22%5D") {
		t.Fatalf("poll[0] query = %q", pollQueries[0])
	}
	if !strings.Contains(pollQueries[1], "offset=103") {
		t.Fatalf("poll[1] query = %q, want offset=103", pollQueries[1])
	}
	if !strings.Contains(pollQueries[2], "offset=104") {
		t.Fatalf("poll[2] query = %q, want offset=104", pollQueries[2])
	}

	if len(gotCmds) != 2 || gotCmds[0] != "/ci|acme/web" || gotCmds[1] != "/status|" {
		t.Fatalf("dispatched commands = %v, want [/ci|acme/web /status|]", gotCmds)
	}
	if len(gotReplies) != 2 || gotReplies[0] != "reply:/ci:acme/web" || gotReplies[1] != "reply:/status:" {
		t.Fatalf("replies = %v", gotReplies)
	}
}

func TestPollerDrainsStaleUpdatesOnStart(t *testing.T) {
	const token = "123456:TESTTOKEN_poller_stale"
	const chatID = "123456789"
	now := time.Unix(1700001000, 0)

	var (
		mu       sync.Mutex
		gotCmds  []string
		queries  []string
		pollHits atomic.Int32
	)
	secondPoll := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := pollHits.Add(1)
		mu.Lock()
		queries = append(queries, r.URL.RawQuery)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			staleDate := now.Add(-10 * time.Minute).Unix()
			freshDate := now.Add(-10 * time.Second).Unix()
			_, _ = w.Write([]byte(`{"ok":true,"result":[` +
				`{"update_id":10,"message":{"message_id":1,"date":` + strconv.FormatInt(staleDate, 10) + `,"chat":{"id":123456789},"text":"/status"}},` +
				`{"update_id":11,"message":{"message_id":2,"date":` + strconv.FormatInt(freshDate, 10) + `,"chat":{"id":123456789},"text":"/alerts"}}` +
				`]}`))
			return
		}
		if n == 2 {
			close(secondPoll)
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	p := NewPoller(PollerOptions{
		Token:         token,
		ChatID:        chatID,
		Enabled:       true,
		BaseURL:       srv.URL,
		MaxMessageAge: 5 * time.Minute,
		Now:           func() time.Time { return now },
		Handler: func(_ context.Context, cmd, _ string) string {
			mu.Lock()
			gotCmds = append(gotCmds, cmd)
			mu.Unlock()
			return ""
		},
	})
	defer p.Close()

	select {
	case <-secondPoll:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second poll")
	}
	p.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(gotCmds) != 1 || gotCmds[0] != "/alerts" {
		t.Fatalf("commands = %v, want [/alerts] (stale /status drained)", gotCmds)
	}
	if len(queries) < 2 || !strings.Contains(queries[1], "offset=12") {
		t.Fatalf("queries = %v, want offset=12 on second poll", queries)
	}
}

func TestPollerBackoffAndTokenScrubbingOnErrors(t *testing.T) {
	const token = "123456:TESTTOKEN_secret_poller"
	const chatID = "-100111222"

	var (
		logBuf   bytes.Buffer
		mu       sync.Mutex
		slept    []time.Duration
		attempts atomic.Int32
		gotCmd   = make(chan string, 1)
	)
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":409,"description":"Conflict: terminated by other getUpdates request for ` + token + `"}`))
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":500,"description":"upstream error asa_TESTTOKEN0123456789"}`))
		case 3:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":7}}`))
		case 4:
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":55,"message":{"message_id":1,"chat":{"id":-100111222},"text":"/help"}}]}`))
		default:
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	p := NewPoller(PollerOptions{
		Token:      token,
		ChatID:     chatID,
		Enabled:    false,
		BaseURL:    srv.URL,
		MinBackoff: time.Second,
		MaxBackoff: 10 * time.Second,
		Logger:     logger,
		Handler: func(_ context.Context, cmd, _ string) string {
			select {
			case gotCmd <- cmd:
			default:
			}
			return "ok"
		},
		Reply: func(_ context.Context, _ string) error {
			return errors.New("reply failed: https://api.telegram.org/bot" + token + "/sendMessage")
		},
	})
	p.sleepFn = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		slept = append(slept, d)
		mu.Unlock()
		return nil
	}
	p.UpdateConfig(token, chatID, true)
	defer p.Close()

	select {
	case cmd := <-gotCmd:
		if cmd != "/help" {
			t.Fatalf("cmd = %q, want /help", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for recovery after errors")
	}
	p.Close()

	mu.Lock()
	if len(slept) != 3 {
		t.Fatalf("backoff sleeps = %v, want 3 entries", slept)
	}
	if slept[0] != time.Second || slept[1] != 2*time.Second || slept[2] != 7*time.Second {
		t.Fatalf("backoff sequence = %v, want [1s 2s 7s]", slept)
	}
	mu.Unlock()

	logged := logBuf.String()
	if strings.Contains(logged, token) || strings.Contains(logged, "TESTTOKEN0123456789") {
		t.Fatalf("logs leaked secret token: %s", logged)
	}
	if !strings.Contains(logged, "[redacted]") {
		t.Fatalf("expected scrubbed [redacted] marker in logs: %s", logged)
	}
}

func TestPollerUpdateConfigAndCleanShutdown(t *testing.T) {
	const token1 = "111111:TESTTOKEN_first"
	const token2 = "222222:TESTTOKEN_second"
	const chatID = "55555"

	inFlightStarted := make(chan struct{})
	token2Polled := make(chan string, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, token1) {
			if r.URL.Query().Get("offset") == "0" {
				_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":42,"message":{"message_id":1,"chat":{"id":55555},"text":"/status"}}]}`))
				return
			}
			// Second poll for token1 hangs until cancelled by UpdateConfig or Close.
			select {
			case <-inFlightStarted:
			default:
				close(inFlightStarted)
			}
			<-r.Context().Done()
			return
		}
		if strings.Contains(r.URL.Path, token2) {
			select {
			case token2Polled <- r.URL.RawQuery:
			default:
			}
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	var cmds []string
	var mu sync.Mutex
	p := NewPoller(PollerOptions{
		Token:   token1,
		ChatID:  chatID,
		Enabled: true,
		BaseURL: srv.URL,
		Handler: func(_ context.Context, cmd, _ string) string {
			mu.Lock()
			cmds = append(cmds, cmd)
			mu.Unlock()
			return ""
		},
	})

	select {
	case <-inFlightStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("token1 second long-poll did not start")
	}

	// Changing token must abort token1's long-poll immediately and reset offset to 0.
	p.UpdateConfig(token2, chatID, true)
	select {
	case q := <-token2Polled:
		if !strings.Contains(q, "offset=0") {
			t.Fatalf("token2 poll query = %q, want offset=0 after token change", q)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("token2 did not start polling after UpdateConfig")
	}

	// Close must cancel the in-flight long-poll promptly and be idempotent.
	start := time.Now()
	p.Close()
	p.Close()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Close took %v, expected prompt cancellation", elapsed)
	}

	// UpdateConfig after Close is a safe no-op.
	p.UpdateConfig(token1, chatID, true)

	// Transport error with closed server should not panic and should scrub token.
	var buf bytes.Buffer
	p2 := NewPoller(PollerOptions{
		Token:      token1,
		ChatID:     chatID,
		Enabled:    true,
		BaseURL:    "http://127.0.0.1:1",
		HTTPClient: &http.Client{Timeout: 100 * time.Millisecond},
		MinBackoff: 5 * time.Millisecond,
		Logger:     slog.New(slog.NewTextHandler(&buf, nil)),
	})
	time.Sleep(50 * time.Millisecond)
	p2.Close()
	if strings.Contains(buf.String(), token1) {
		t.Fatalf("transport error leaked token: %s", buf.String())
	}
	_ = io.Discard
}

func TestPollerSyncsBotCommands(t *testing.T) {
	const token = "123456:TESTTOKEN_CMD"
	var mu sync.Mutex
	var gotCommands []BotCommand
	setCalls := 0
	polled := make(chan struct{}, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/bot" + token + "/setMyCommands":
			var body struct {
				Commands []BotCommand `json:"commands"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode setMyCommands: %v", err)
			}
			mu.Lock()
			setCalls++
			gotCommands = body.Commands
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "/bot" + token + "/getUpdates":
			select {
			case polled <- struct{}{}:
			default:
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := NewPoller(PollerOptions{
		Token:       token,
		ChatID:      "987654321",
		Enabled:     true,
		BaseURL:     srv.URL,
		PollTimeout: time.Second,
		MinBackoff:  5 * time.Millisecond,
		Commands:    DefaultBotCommands(),
	})
	defer p.Close()

	select {
	case <-polled:
	case <-time.After(2 * time.Second):
		t.Fatal("poller did not start")
	}

	mu.Lock()
	calls := setCalls
	cmds := append([]BotCommand(nil), gotCommands...)
	mu.Unlock()

	if calls != 1 {
		t.Fatalf("setMyCommands calls = %d, want 1", calls)
	}
	want := map[string]bool{"status": true, "machines": true, "ci": true, "alerts": true}
	for _, c := range cmds {
		delete(want, c.Command)
	}
	if len(want) != 0 {
		t.Fatalf("missing expected bot commands: %v (got %+v)", want, cmds)
	}
}
