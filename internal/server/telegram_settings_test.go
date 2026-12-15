package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestTelegramSettingsPatch(t *testing.T) {
	e := newTestEnv(t)
	t.Cleanup(e.srv.closeTelegram)
	e.login()

	// Seed baseline settings so we can verify PATCH preserves unrelated fields.
	base := validSettings()
	base.PollIntervalS = 120
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", base)

	// Empty patch still returns 400.
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", map[string]any{})

	bad := map[string]api.TelegramSettings{
		"bad granularity": {
			CIGranularity: "hourly",
		},
		"enabled without chat id": {
			Enabled:       true,
			CIGranularity: api.TelegramCIGranularityRun,
		},
		"commands without chat id": {
			CommandsEnabled: true,
			CIGranularity:   api.TelegramCIGranularityRun,
		},
		"backup enabled without chat id": {
			BackupEnabled: true,
			BackupHour:    3,
			CIGranularity: api.TelegramCIGranularityRun,
		},
		"backup hour below range": {
			BackupHour:    -1,
			CIGranularity: api.TelegramCIGranularityRun,
		},
		"backup hour above range": {
			BackupHour:    24,
			CIGranularity: api.TelegramCIGranularityRun,
		},
		"non-numeric chat id": {
			Enabled:       true,
			ChatID:        "not-a-number",
			CIGranularity: api.TelegramCIGranularityRun,
		},
		"chat id with suffix": {
			Enabled:       false,
			ChatID:        "-100123abc",
			CIGranularity: api.TelegramCIGranularityRun,
		},
	}
	for name, tg := range bad {
		tgCopy := tg
		resp, out := e.do("PATCH", "/api/ui/settings", api.SettingsPatch{Telegram: &tgCopy})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: got %d %s, want 400", name, resp.StatusCode, out)
		}
	}

	// Atomicity: a bad telegram patch paired with a valid merges_per_day_target
	// must leave merges_per_day_target unchanged.
	target := 42.0
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", api.SettingsPatch{
		MergesPerDayTarget: &target,
		Telegram:           &api.TelegramSettings{Enabled: true, CIGranularity: "invalid"},
	})
	afterBad := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if afterBad.MergesPerDayTarget != 0 {
		t.Fatalf("atomic failure modified MergesPerDayTarget = %v, want 0", afterBad.MergesPerDayTarget)
	}

	// Valid patch: trims chat_id, preserves unrelated settings, ignores token_set.
	wantTG := api.TelegramSettings{
		Enabled:             true,
		ChatID:              "-1001234567890",
		TokenSet:            true, // read-only: must stay false without SecretTelegramToken
		CommandsEnabled:     true,
		BackupEnabled:       true,
		BackupHour:          15,
		NotifyCIStart:       true,
		NotifyCIEnd:         true,
		CIGranularity:       api.TelegramCIGranularityBoth,
		NotifyMachineDown:   true,
		NotifyMachineUp:     true,
		NotifyMachineAdded:  true,
		NotifyRepoAdded:     true,
		NotifyPressure:      true,
		NotifyRunnerFailing: true,
		NotifyPollerPaused:  true,
	}
	sendTG := wantTG
	sendTG.ChatID = "  -1001234567890  "
	out := decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Telegram: &sendTG}))
	wantStored := wantTG
	wantStored.TokenSet = false
	if out.Telegram == nil || *out.Telegram != wantStored {
		t.Fatalf("PATCH Telegram = %+v, want %+v", out.Telegram, wantStored)
	}
	if out.PollIntervalS != 120 || len(out.WatchedRepos) != 1 || out.WatchedRepos[0] != "acme/web" {
		t.Fatalf("PATCH touched unrelated settings: %+v", out)
	}

	// Empty ci_granularity defaults to "run".
	emptyGran := api.TelegramSettings{Enabled: false, ChatID: "123456789", CIGranularity: ""}
	out = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Telegram: &emptyGran}))
	if out.Telegram == nil || out.Telegram.CIGranularity != api.TelegramCIGranularityRun {
		t.Fatalf("empty ci_granularity = %+v, want run", out.Telegram)
	}
}

func TestTelegramTokenPutAndDelete(t *testing.T) {
	e := newTestEnv(t)
	t.Cleanup(e.srv.closeTelegram)

	const tok = "123456789:TESTTELEGRAMTOKEN_secret"

	// Unauthenticated requests are rejected.
	e.mustStatus(http.StatusUnauthorized, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: tok})
	e.mustStatus(http.StatusUnauthorized, "DELETE", "/api/ui/settings/telegram-token", api.ClearTokenRequest{Password: testPassword})

	e.login()

	// Invalid token payloads.
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: "   "})
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: strings.Repeat("t", maxTelegramTokenLen+1)})
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: "123:abc def"})
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: "123:abc\x00def"})

	// Valid PUT trims and stores write-only secret.
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: "  " + tok + "\n"})
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if st.Telegram == nil || !st.Telegram.TokenSet {
		t.Fatalf("Telegram.TokenSet = false after PUT (%+v)", st.Telegram)
	}
	if stored, found, err := e.st.GetSecret(t.Context(), store.SecretTelegramToken); err != nil || !found || stored != tok {
		t.Fatalf("stored token = (%q, %v, %v), want %q", stored, found, err, tok)
	}

	// Token must never be returned by any GET endpoint.
	for _, path := range []string{"/api/ui/settings", "/api/ui/me", "/api/ui/machines", "/", "/healthz"} {
		_, body := e.do("GET", path, nil)
		if strings.Contains(string(body), "TESTTELEGRAMTOKEN") {
			t.Fatalf("%s leaked Telegram bot token", path)
		}
	}

	// DELETE requires valid admin password.
	e.mustStatus(http.StatusBadRequest, "DELETE", "/api/ui/settings/telegram-token", nil)
	e.mustStatus(http.StatusUnauthorized, "DELETE", "/api/ui/settings/telegram-token", api.ClearTokenRequest{Password: "wrong-password"})
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if st.Telegram == nil || !st.Telegram.TokenSet {
		t.Fatal("failed DELETE removed Telegram token")
	}

	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/settings/telegram-token", api.ClearTokenRequest{Password: testPassword})
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if st.Telegram == nil || st.Telegram.TokenSet {
		t.Fatalf("Telegram.TokenSet = true after DELETE (%+v)", st.Telegram)
	}
}

func TestTelegramDemoModeDisabled(t *testing.T) {
	e := newTestEnvWith(t, func(cfg *Config) { cfg.Demo = true })
	t.Cleanup(e.srv.closeTelegram)
	e.login()

	e.mustStatus(http.StatusForbidden, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: "123456:TESTTOKEN_demo"})
	e.mustStatus(http.StatusForbidden, "DELETE", "/api/ui/settings/telegram-token", api.ClearTokenRequest{Password: testPassword})
	e.mustStatus(http.StatusForbidden, "POST", "/api/ui/settings/telegram-test", struct{}{})
	e.mustStatus(http.StatusForbidden, "POST", "/api/ui/settings/telegram-backup", struct{}{})
}

func TestTelegramTestEndpoint(t *testing.T) {
	e := newTestEnv(t)
	t.Cleanup(e.srv.closeTelegram)
	e.freeze()
	e.login()

	const tok = "123456789:TESTTELEGRAMTOKEN_fake"
	const chatID = "-100987654321"

	var (
		mu      sync.Mutex
		mode    = "ok"
		gotPath string
		gotBody map[string]any
	)
	fakeTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		gotPath = r.URL.Path
		gotBody = body
		m := mode
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if m == "unauthorized" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized: bad token ` + tok + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer fakeTG.Close()
	e.srv.tg.baseURL = fakeTG.URL

	// Disabled -> 409 conflict.
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/settings/telegram-test", struct{}{})

	// Enabled + chat_id without token -> 409 conflict.
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{
		Telegram: &api.TelegramSettings{
			Enabled:       true,
			ChatID:        chatID,
			CIGranularity: api.TelegramCIGranularityRun,
		},
	})
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/settings/telegram-test", struct{}{})

	// Set token and test happy path.
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: tok})
	res := decode[api.TelegramTestResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/settings/telegram-test", struct{}{}))
	if !res.OK || res.Error != "" {
		t.Fatalf("telegram-test = %+v, want OK=true", res)
	}

	mu.Lock()
	if gotPath != "/bot"+tok+"/sendMessage" {
		t.Fatalf("telegram request path = %q, want /bot%s/sendMessage", gotPath, tok)
	}
	if gotBody["chat_id"] != chatID || gotBody["parse_mode"] != "HTML" {
		t.Fatalf("telegram request body = %+v", gotBody)
	}
	if txt, _ := gotBody["text"].(string); !strings.Contains(txt, "Test notification") {
		t.Fatalf("telegram test text = %q", txt)
	}
	mu.Unlock()

	// Immediate second call is rate-limited (429 with Retry-After).
	resp, _ := e.do("POST", "/api/ui/settings/telegram-test", struct{}{})
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("cooldown check: status=%d Retry-After=%q, want 429", resp.StatusCode, resp.Header.Get("Retry-After"))
	}

	// After cooldown, an upstream error returns {ok: false, error} with token scrubbed.
	e.advance(telegramTestCooldown)
	mu.Lock()
	mode = "unauthorized"
	mu.Unlock()

	resFail := decode[api.TelegramTestResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/settings/telegram-test", struct{}{}))
	if resFail.OK || resFail.Error == "" {
		t.Fatalf("expected OK=false with error, got %+v", resFail)
	}
	if strings.Contains(resFail.Error, tok) || strings.Contains(resFail.Error, "TESTTELEGRAMTOKEN") {
		t.Fatalf("telegram-test error leaked token: %q", resFail.Error)
	}

	// Transport error after server closes is also scrubbed.
	e.advance(telegramTestCooldown)
	fakeTG.Close()
	resConn := decode[api.TelegramTestResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/settings/telegram-test", struct{}{}))
	if resConn.OK || resConn.Error == "" {
		t.Fatalf("expected transport error in TelegramTestResponse, got %+v", resConn)
	}
	if strings.Contains(resConn.Error, tok) || strings.Contains(resConn.Error, "TESTTELEGRAMTOKEN") {
		t.Fatalf("telegram-test transport error leaked token: %q", resConn.Error)
	}
}
