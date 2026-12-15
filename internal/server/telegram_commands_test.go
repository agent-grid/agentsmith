package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/telegram"
)

type fakeTelegramUpdate struct {
	updateID int64
	chatID   int64
	text     string
}

func TestTelegramInboundCommandsEndToEnd(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	logs := e.captureLogs()
	e.login()

	const botToken = "123456789:TESTTELEGRAMTOKEN_commands"
	const authChatID int64 = -100987654321
	const authChatStr = "-100987654321"
	const unauthChatID int64 = 999999

	// Seed GitHub watched repos and token so GitHub sync status is populated.
	baseSettings := validSettings()
	baseSettings.WatchedRepos = []string{"acme/web", "acme/api"}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", baseSettings)
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, "ghp_TESTTOKEN_github"); err != nil {
		t.Fatal(err)
	}
	if cred, err := e.srv.pollingCredential(t.Context()); err == nil {
		_ = e.st.PutState(t.Context(), "github_poll_budget_key", cred.BudgetKey)
	}

	now := e.now()

	// 1. Online Linux machine (build-1): load 1/5/15, CPU 42%, mem 50%, disk 40%, 1 managed busy + 1 observed idle runner.
	jt1 := e.joinToken(api.JoinTokenRequest{})
	code, er1Out := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{
		JoinToken:   jt1.Token,
		DisplayName: "build-1",
		Host:        testHost("build-1"),
	}, withoutHeader("Origin"))
	if code.StatusCode != http.StatusOK {
		t.Fatalf("enroll build-1 = %d: %s", code.StatusCode, er1Out)
	}
	er1 := decode[api.EnrollResponse](t, er1Out)
	load1, load5, load15 := 1.25, 0.90, 0.75
	hbCode, body := e.heartbeat(er1.AgentToken, api.Heartbeat{
		ProtocolVersion: api.ProtocolVersion,
		SentAt:          now,
		Host: api.Host{
			Hostname:     "build-1",
			OS:           "linux",
			Arch:         "amd64",
			Cores:        4,
			MemTotal:     8 << 30,
			AgentVersion: api.Version,
		},
		Samples: []api.Sample{{
			T:             now,
			CPUPct:        42,
			Load1:         &load1,
			Load5:         &load5,
			Load15:        &load15,
			MemUsed:       4 << 30,
			DiskTotal:     100 << 30,
			DiskUsed:      40 << 30,
			RunnersOnline: intp(2),
			RunnersBusy:   intp(1),
		}},
		RunnersOK: true,
		Runners: []api.RunnerState{
			{
				RootHash: "aaaa1111bbbb",
				Name:     "linux-runner-1",
				Scope:    "acme/web",
				Listener: true,
				Busy:     true,
				Managed:  true,
				Labels:   []string{"self-hosted", "linux", "size-m"},
			},
			{
				RootHash: "cccc2222dddd",
				Name:     "obs-runner-1",
				Scope:    "acme/api",
				Listener: true,
				Busy:     false,
				Managed:  false,
				Labels:   []string{"self-hosted", "custom-obs"},
			},
		},
	})
	if hbCode != http.StatusOK {
		t.Fatalf("build-1 heartbeat = %d: %s", hbCode, body)
	}

	// 2. Online Windows machine (win-1): no load averages, disk 96% full (critical disk_full alert).
	jt2 := e.joinToken(api.JoinTokenRequest{})
	code2, er2Out := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{
		JoinToken:   jt2.Token,
		DisplayName: "win-1",
		Host:        testHost("win-1"),
	}, withoutHeader("Origin"))
	if code2.StatusCode != http.StatusOK {
		t.Fatalf("enroll win-1 = %d: %s", code2.StatusCode, er2Out)
	}
	er2 := decode[api.EnrollResponse](t, er2Out)
	hbCode, body = e.heartbeat(er2.AgentToken, api.Heartbeat{
		ProtocolVersion: api.ProtocolVersion,
		SentAt:          now,
		Host: api.Host{
			Hostname:     "win-1",
			OS:           "windows",
			Arch:         "amd64",
			Cores:        8,
			MemTotal:     16 << 30,
			AgentVersion: api.Version,
		},
		Samples: []api.Sample{{
			T:             now,
			CPUPct:        15,
			MemUsed:       4 << 30,
			DiskTotal:     100 << 30,
			DiskUsed:      96 << 30,
			RunnersOnline: intp(1),
			RunnersBusy:   intp(0),
		}},
		RunnersOK: true,
		Runners: []api.RunnerState{
			{
				RootHash: "eeee3333ffff",
				Name:     "win-runner-1",
				Scope:    "acme/web",
				Listener: true,
				Busy:     false,
				Managed:  false,
			},
		},
	})
	if hbCode != http.StatusOK {
		t.Fatalf("win-1 heartbeat = %d: %s", hbCode, body)
	}

	// 3. Offline Linux machine (build-2) with a failing managed runner (5m silent -> machine_offline + runner_failing alerts).
	oldTime := now.Add(-5 * time.Minute)
	jt3 := e.joinToken(api.JoinTokenRequest{})
	code3, er3Out := e.do("POST", "/api/agent/v1/enroll", api.EnrollRequest{
		JoinToken:   jt3.Token,
		DisplayName: "build-2",
		Host:        testHost("build-2"),
	}, withoutHeader("Origin"))
	if code3.StatusCode != http.StatusOK {
		t.Fatalf("enroll build-2 = %d: %s", code3.StatusCode, er3Out)
	}
	er3 := decode[api.EnrollResponse](t, er3Out)
	hbCode, body = e.heartbeat(er3.AgentToken, api.Heartbeat{
		ProtocolVersion: api.ProtocolVersion,
		SentAt:          oldTime,
		Host: api.Host{
			Hostname:     "build-2",
			OS:           "linux",
			Arch:         "arm64",
			Cores:        4,
			MemTotal:     8 << 30,
			AgentVersion: api.Version,
		},
		Samples: []api.Sample{{
			T:             oldTime,
			CPUPct:        5,
			MemUsed:       2 << 30,
			DiskTotal:     100 << 30,
			DiskUsed:      20 << 30,
			RunnersOnline: intp(0),
			RunnersBusy:   intp(0),
		}},
		RunnersOK: true,
		Runners: []api.RunnerState{
			{
				RootHash: "999988887777",
				Name:     "failing-runner-1",
				Scope:    "acme/web",
				Listener: false,
				Busy:     false,
				Managed:  true,
				Failing:  true,
			},
		},
	})
	if hbCode != http.StatusOK {
		t.Fatalf("build-2 heartbeat = %d: %s", hbCode, body)
	}
	if _, err := e.st.DB.Exec(`UPDATE machines SET last_seen_at = ? WHERE id = ?`, oldTime.Unix(), er3.MachineID); err != nil {
		t.Fatal(err)
	}

	// 4. Seed active and recent CI jobs (including special HTML characters in branch name).
	startRun := now.Add(-3 * time.Minute)
	doneStart := now.Add(-15 * time.Minute)
	doneEnd := now.Add(-12 * time.Minute)
	seedRun(t, e.srv, "acme/web", github.Run{
		ID:      1001,
		Name:    "Build & Test",
		Event:   "pull_request",
		Branch:  "feat/<xss>&escape",
		Created: startRun,
		Updated: now,
		Status:  "in_progress",
		Attempt: 1,
	}, github.Job{
		ID:         2001,
		Name:       "unit-tests",
		Branch:     "feat/<xss>&escape",
		Created:    startRun,
		Started:    &startRun,
		Status:     "in_progress",
		RunnerID:   new(int64(1)),
		RunnerName: "linux-runner-1",
		Labels:     []string{"self-hosted", "linux"},
	})
	seedRun(t, e.srv, "acme/api", github.Run{
		ID:      1002,
		Name:    "Deploy Check",
		Event:   "push",
		Branch:  "main",
		Created: now.Add(-2 * time.Minute),
		Updated: now,
		Status:  "queued",
		Attempt: 1,
	}, github.Job{
		ID:      2002,
		Name:    "lint",
		Branch:  "main",
		Created: now.Add(-2 * time.Minute),
		Status:  "queued",
		Labels:  []string{"self-hosted", "linux"},
	})
	seedRun(t, e.srv, "acme/api", github.Run{
		ID:         1003,
		Name:       "Release",
		Event:      "push",
		Branch:     "main",
		Created:    doneStart,
		Updated:    doneEnd,
		Status:     "completed",
		Conclusion: "failure",
		Attempt:    1,
	}, github.Job{
		ID:         2003,
		Name:       "publish",
		Branch:     "main",
		Created:    doneStart,
		Started:    &doneStart,
		Completed:  &doneEnd,
		Status:     "completed",
		Conclusion: "failure",
		RunnerID:   new(int64(1)),
		RunnerName: "linux-runner-1",
		Labels:     []string{"self-hosted", "linux"},
	})

	// Configure fake Telegram Bot API server.
	var (
		mu       sync.Mutex
		inbox    []fakeTelegramUpdate
		sentMsgs []string
		notifyCh = make(chan struct{}, 32)
	)
	enqueue := func(chatID int64, text string) {
		mu.Lock()
		id := int64(len(inbox) + 1)
		inbox = append(inbox, fakeTelegramUpdate{updateID: id, chatID: chatID, text: text})
		mu.Unlock()
	}

	// Queue an unauthorized command first, followed by every supported command.
	enqueue(unauthChatID, "/status")
	enqueue(authChatID, "/help")
	enqueue(authChatID, "/status")
	enqueue(authChatID, "/fleet")
	enqueue(authChatID, "/machines")
	enqueue(authChatID, "/load")
	enqueue(authChatID, "/runners")
	enqueue(authChatID, "/ci acme/web")
	enqueue(authChatID, "/runs acme/api")
	enqueue(authChatID, "/alerts")
	enqueue(authChatID, "/unknown_cmd")

	var deliveredOffset atomic.Int64
	fakeTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			offset := int64(0)
			if raw := r.URL.Query().Get("offset"); raw != "" {
				var err error
				_ = err
				for _, ch := range raw {
					if ch < '0' || ch > '9' {
						offset = 0
						break
					}
					offset = offset*10 + int64(ch-'0')
				}
			}
			mu.Lock()
			var res []map[string]any
			for _, u := range inbox {
				if u.updateID >= offset {
					res = append(res, map[string]any{
						"update_id": u.updateID,
						"message": map[string]any{
							"message_id": u.updateID,
							"date":       now.Unix(),
							"chat":       map[string]any{"id": u.chatID},
							"text":       u.text,
						},
					})
				}
			}
			mu.Unlock()
			if len(res) == 0 {
				deliveredOffset.Store(offset)
				<-r.Context().Done()
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": res})

		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				ChatID    string `json:"chat_id"`
				Text      string `json:"text"`
				ParseMode string `json:"parse_mode"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("unmarshal sendMessage: %v", err)
			}
			if body.ChatID != authChatStr {
				t.Errorf("sendMessage chat_id = %q, want %q (unauthorized chat must never receive replies)", body.ChatID, authChatStr)
			}
			mu.Lock()
			sentMsgs = append(sentMsgs, body.Text)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
			notifyCh <- struct{}{}
		}
	}))
	defer fakeTG.Close()

	e.srv.tg.baseURL = fakeTG.URL
	e.srv.tg.minInterval = -1

	// Configure Telegram settings + token, then start server background loops.
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{
		Telegram: &api.TelegramSettings{
			Enabled:         true,
			ChatID:          authChatStr,
			CommandsEnabled: true,
			CIGranularity:   api.TelegramCIGranularityRun,
		},
	})
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: botToken})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.srv.startTelegram(ctx)
	t.Cleanup(func() {
		cancel()
		e.srv.Wait()
	})

	// Expect 10 replies (the 11th update was from unauthChatID and must be ignored).
	const wantReplies = 10
	for i := 0; i < wantReplies; i++ {
		select {
		case <-notifyCh:
		case <-time.After(5 * time.Second):
			mu.Lock()
			gotN := len(sentMsgs)
			mu.Unlock()
			t.Fatalf("timed out waiting for reply %d/%d (got %d)", i+1, wantReplies, gotN)
		}
	}

	cancel()
	e.srv.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(sentMsgs) != wantReplies {
		t.Fatalf("sent %d messages, want %d", len(sentMsgs), wantReplies)
	}

	assertContains := func(idx int, label string, wants ...string) {
		t.Helper()
		msg := sentMsgs[idx]
		for _, w := range wants {
			if !strings.Contains(msg, w) {
				t.Errorf("%s reply missing %q\ngot:\n%s", label, w, msg)
			}
		}
	}

	// 0: /help
	assertContains(0, "/help", "/status", "/machines", "/load", "/runners", "/ci", "/runs", "/alerts", "/help")

	// 1: /status
	assertContains(1, "/status", "Fleet status", "2</b> online", "1</b> busy", "1</b> offline", "1</b> running, <b>1</b> waiting", "GitHub: syncing (2 watched repos")

	// 2: /fleet
	assertContains(2, "/fleet", "Fleet status", "Machines:", "Runners:", "Jobs:")

	// 3: /machines
	assertContains(3, "/machines",
		"Machines",
		"build-1", "linux/amd64", "CPU 42%", "load 1.25/0.90/0.75", "mem 50%", "disk 40%", "runners: 2/2 online, 1 busy",
		"win-1", "windows/amd64", "no load", "disk 96%",
		"build-2", "offline",
	)

	// 4: /load
	assertContains(4, "/load", "Machine load", "build-1", "load 1.25/0.90/0.75", "win-1", "no load")

	// 5: /runners
	assertContains(5, "/runners",
		"Runners", "2 managed, 2 observed",
		"linux-runner-1", "managed", "busy", "acme/web", "size-m",
		"obs-runner-1", "observed", "online", "acme/api", "custom-obs",
		"failing-runner-1", "failing",
	)

	// 6: /ci acme/web (must include acme/web job, escape <xss>&, and exclude acme/api)
	assertContains(6, "/ci acme/web", "acme/web", "unit-tests", "feat/&lt;xss&gt;&amp;escape", "in_progress", "build-1")
	if strings.Contains(sentMsgs[6], "acme/api") {
		t.Errorf("/ci acme/web should filter out acme/api, got:\n%s", sentMsgs[6])
	}

	// 7: /runs acme/api (must include acme/api active & completed jobs, exclude acme/web)
	assertContains(7, "/runs acme/api", "acme/api", "lint", "queued", "publish", "failure", "3m")
	if strings.Contains(sentMsgs[7], "acme/web") {
		t.Errorf("/runs acme/api should filter out acme/web, got:\n%s", sentMsgs[7])
	}

	// 8: /alerts
	assertContains(8, "/alerts", "Alerts", "CRITICAL", "disk_full", "win-1", "runner_failing", "machine_offline", "build-2")

	// 9: /unknown_cmd
	assertContains(9, "/unknown_cmd", "Unknown command", "/unknown_cmd", "/help")

	// Secrets must never appear in any reply or server logs.
	for i, msg := range sentMsgs {
		if strings.Contains(msg, botToken) || strings.Contains(msg, "TESTTELEGRAMTOKEN") || strings.Contains(msg, "TESTTOKEN_github") {
			t.Fatalf("reply %d leaked secret: %s", i, msg)
		}
	}
	if got := logs.String(); strings.Contains(got, botToken) || strings.Contains(got, "TESTTELEGRAMTOKEN") || strings.Contains(got, "TESTTOKEN_github") {
		t.Fatalf("logs leaked secret: %s", got)
	}
}

func TestTelegramPollerDynamicLifecycle(t *testing.T) {
	e := newTestEnv(t)
	e.login()

	const botToken = "987654321:TESTTELEGRAMTOKEN_lifecycle"
	const chatID = "123456789"

	var (
		pollHits atomic.Int32
		sentCh   = make(chan string, 4)
	)
	polledOnce := make(chan struct{})

	fakeTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			if pollHits.Add(1) == 1 {
				close(polledOnce)
				_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":1,"message":{"message_id":1,"chat":{"id":123456789},"text":"/help"}}]}`))
				return
			}
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var body struct {
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sentCh <- body.Text
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer fakeTG.Close()

	e.srv.tg.baseURL = fakeTG.URL
	e.srv.tg.minInterval = -1

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.srv.startTelegram(ctx)
	t.Cleanup(func() {
		cancel()
		e.srv.Wait()
	})

	// Initially disabled: must not poll.
	time.Sleep(40 * time.Millisecond)
	if pollHits.Load() != 0 {
		t.Fatalf("pollHits = %d when unconfigured, want 0", pollHits.Load())
	}

	// Enable commands without token yet: still must not poll.
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{
		Telegram: &api.TelegramSettings{
			Enabled:         true,
			ChatID:          chatID,
			CommandsEnabled: true,
			CIGranularity:   api.TelegramCIGranularityRun,
		},
	})
	time.Sleep(40 * time.Millisecond)
	if pollHits.Load() != 0 {
		t.Fatalf("pollHits = %d without token, want 0", pollHits.Load())
	}

	// Setting token dynamically starts polling and processes /help.
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: botToken})
	select {
	case <-polledOnce:
	case <-time.After(2 * time.Second):
		t.Fatal("poller did not start after token set")
	}
	select {
	case msg := <-sentCh:
		if !strings.Contains(msg, "AgentSmith bot commands") {
			t.Fatalf("unexpected /help reply: %s", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for /help reply")
	}

	// Turning commands_enabled off stops polling; deleting token keeps it off.
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{
		Telegram: &api.TelegramSettings{
			Enabled:         true,
			ChatID:          chatID,
			CommandsEnabled: false,
			CIGranularity:   api.TelegramCIGranularityRun,
		},
	})
	before := pollHits.Load()
	time.Sleep(40 * time.Millisecond)
	if after := pollHits.Load(); after != before {
		t.Fatalf("poller continued polling after commands_enabled=false: before=%d after=%d", before, after)
	}

	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/settings/telegram-token", api.ClearTokenRequest{Password: testPassword})
	cancel()
	e.srv.Wait()
}

func TestTelegramCommandsWorkWithOutboundDisabled(t *testing.T) {
	e := newTestEnv(t)
	e.login()

	const botToken = "555666777:TESTTELEGRAMTOKEN_cmd_only"
	const chatID = "-100555666"

	sentCh := make(chan string, 2)
	var pollHits atomic.Int32
	fakeTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			if pollHits.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":1,"message":{"message_id":1,"chat":{"id":-100555666},"text":"/status"}}]}`))
				return
			}
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var body struct {
				ChatID string `json:"chat_id"`
				Text   string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.ChatID != chatID {
				t.Errorf("sendMessage chat_id = %q, want %q", body.ChatID, chatID)
			}
			sentCh <- body.Text
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer fakeTG.Close()

	e.srv.tg.baseURL = fakeTG.URL
	e.srv.tg.minInterval = -1

	// Configure commands_enabled=true with enabled=false (outbound alerts off).
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{
		Telegram: &api.TelegramSettings{
			Enabled:         false,
			ChatID:          chatID,
			CommandsEnabled: true,
			CIGranularity:   api.TelegramCIGranularityRun,
		},
	})
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: botToken})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.srv.startTelegram(ctx)
	t.Cleanup(func() {
		cancel()
		e.srv.Wait()
	})

	select {
	case msg := <-sentCh:
		if !strings.Contains(msg, "Fleet status") {
			t.Fatalf("unexpected /status reply: %s", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for /status reply when outbound enabled=false")
	}

	// Outbound notifications and test endpoint must remain disabled.
	if err := e.srv.tg.notifierFor(e.srv.Log).SendSync(t.Context(), "outbound"); !errors.Is(err, telegram.ErrDisabled) {
		t.Fatalf("SendSync with enabled=false got %v, want ErrDisabled", err)
	}
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/settings/telegram-test", struct{}{})
}
