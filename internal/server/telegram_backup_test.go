package server

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestCreateTelegramBackupStripsSensitiveTables(t *testing.T) {
	e := newTestEnv(t)
	t.Cleanup(e.srv.closeTelegram)
	e.freeze()

	ctx := t.Context()
	// Populate non-sensitive data that should be preserved in the backup.
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutState(ctx, "custom_state_probe", map[string]string{"status": "ok"}); err != nil {
		t.Fatal(err)
	}
	// Populate sensitive tables and admin password hash that must be stripped from the backup.
	if err := e.st.PutSetting(ctx, store.SettingAdminPassword, "$2a$10$TESTADMINHASH_must_be_stripped"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(ctx, store.SecretGitHubToken, "ghp_TESTSECRET_must_be_stripped"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(ctx, store.SecretTelegramToken, "123456:TESTTOKEN_must_be_stripped"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.ExecContext(ctx, `INSERT INTO sessions (hash, created_at, expires_at) VALUES ('sesshash1', 100, 9999999999)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.ExecContext(ctx, `INSERT INTO join_tokens (hash, created_at, expires_at, uses_left) VALUES ('joinhash1', 100, 9999999999, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.ExecContext(ctx, `INSERT INTO api_tokens (id, name, scope, token_hash, created_at, expires_at) VALUES ('tk_test', 'ci', 'read', 'apihash1', 100, 9999999999)`); err != nil {
		t.Fatal(err)
	}

	b, err := e.srv.createTelegramBackup(ctx)
	if err != nil {
		t.Fatalf("createTelegramBackup: %v", err)
	}
	if !strings.HasPrefix(b.filename, "agentsmith-backup-") || !strings.HasSuffix(b.filename, ".db.gz") {
		t.Fatalf("unexpected backup filename %q", b.filename)
	}
	if b.rawBytes <= 0 || b.gzBytes <= 0 || int64(len(b.gz)) != b.gzBytes {
		t.Fatalf("unexpected sizes: raw=%d gz=%d len=%d", b.rawBytes, b.gzBytes, len(b.gz))
	}

	// Decompress and open snapshot SQLite DB to verify table contents.
	gzr, err := gzip.NewReader(bytes.NewReader(b.gz))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	rawDB, err := io.ReadAll(gzr)
	if err != nil {
		t.Fatalf("read gzip: %v", err)
	}
	_ = gzr.Close()
	if int64(len(rawDB)) != b.rawBytes {
		t.Fatalf("decompressed len=%d, want rawBytes=%d", len(rawDB), b.rawBytes)
	}
	// Vacuumed DB should not even carry unallocated bytes containing the stripped secret strings or password hash.
	if bytes.Contains(rawDB, []byte("TESTSECRET_must_be_stripped")) || bytes.Contains(rawDB, []byte("TESTTOKEN_must_be_stripped")) || bytes.Contains(rawDB, []byte("TESTADMINHASH_must_be_stripped")) {
		t.Fatal("sanitized backup still contains stripped secret or password hash bytes")
	}

	snapFile := filepath.Join(t.TempDir(), "restored.db")
	if err := os.WriteFile(snapFile, rawDB, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", snapshotSQLiteURI(snapFile))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, table := range []string{"secrets", "sessions", "join_tokens", "api_tokens"} {
		var cnt int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if cnt != 0 {
			t.Fatalf("table %s count = %d, want 0", table, cnt)
		}
	}

	var adminPWCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, store.SettingAdminPassword).Scan(&adminPWCount); err != nil {
		t.Fatalf("count admin_password_bcrypt: %v", err)
	}
	if adminPWCount != 0 {
		t.Fatalf("settings[%s] count = %d, want 0", store.SettingAdminPassword, adminPWCount)
	}

	var reposJSON string
	if err := db.QueryRow(`SELECT value_json FROM settings WHERE key = ?`, store.SettingWatchedRepos).Scan(&reposJSON); err != nil {
		t.Fatalf("settings preserved check: %v", err)
	}
	if !strings.Contains(reposJSON, "acme/web") {
		t.Fatalf("settings watched_repos = %q, want acme/web", reposJSON)
	}
	var stateJSON string
	if err := db.QueryRow(`SELECT value_json FROM state WHERE key = ?`, "custom_state_probe").Scan(&stateJSON); err != nil {
		t.Fatalf("state preserved check: %v", err)
	}
}

func TestTelegramBackupEndpoint(t *testing.T) {
	e := newTestEnv(t)
	t.Cleanup(e.srv.closeTelegram)
	e.freeze()
	e.login()

	const tok = "123456789:TESTTELEGRAMTOKEN_backup"
	const chatID = "-100987654321"

	var (
		mu          sync.Mutex
		mode        = "ok"
		gotPath     string
		gotChatID   string
		gotFilename string
		gotGzBytes  []byte
	)
	fakeTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			t.Fatalf("Content-Type = %q, err=%v", r.Header.Get("Content-Type"), err)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		var cid, fname string
		var fbytes []byte
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("NextPart: %v", err)
			}
			b, err := io.ReadAll(part)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			switch part.FormName() {
			case "chat_id":
				cid = string(b)
			case "document":
				fname = part.FileName()
				fbytes = b
			}
		}

		mu.Lock()
		gotPath = r.URL.Path
		gotChatID = cid
		gotFilename = fname
		gotGzBytes = fbytes
		m := mode
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if m == "unauthorized" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"bad token ` + tok + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer fakeTG.Close()
	e.srv.tg.baseURL = fakeTG.URL

	// Missing token -> 409 conflict.
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/settings/telegram-backup", struct{}{})

	// Token set, missing chat_id -> 400 bad request.
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/telegram-token", api.SetTokenRequest{Token: tok})
	e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/settings/telegram-backup", struct{}{})

	// Configure chat_id even while Enabled and BackupEnabled are false -> manual backup works.
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{
		Telegram: &api.TelegramSettings{
			Enabled:       false,
			BackupEnabled: false,
			BackupHour:    3,
			ChatID:        chatID,
			CIGranularity: api.TelegramCIGranularityRun,
		},
	})

	res := decode[api.TelegramBackupResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/settings/telegram-backup", struct{}{}))
	if !res.OK || res.Error != "" || res.Filename == "" || res.RawBytes <= 0 || res.GzBytes <= 0 {
		t.Fatalf("telegram-backup = %+v, want OK with filename and sizes", res)
	}

	mu.Lock()
	if gotPath != "/bot"+tok+"/sendDocument" {
		t.Fatalf("path = %q, want /bot%s/sendDocument", gotPath, tok)
	}
	if gotChatID != chatID || gotFilename != res.Filename || int64(len(gotGzBytes)) != res.GzBytes {
		t.Fatalf("uploaded doc mismatch: chatID=%q filename=%q len=%d vs %+v", gotChatID, gotFilename, len(gotGzBytes), res)
	}
	mu.Unlock()

	// Immediate second request hits 60s cooldown (429 with Retry-After).
	resp, _ := e.do("POST", "/api/ui/settings/telegram-backup", struct{}{})
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("cooldown check: status=%d Retry-After=%q, want 429", resp.StatusCode, resp.Header.Get("Retry-After"))
	}

	// After cooldown, upstream API error returns OK=false with scrubbed token.
	e.advance(telegramBackupCooldown)
	mu.Lock()
	mode = "unauthorized"
	mu.Unlock()

	resFail := decode[api.TelegramBackupResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/settings/telegram-backup", struct{}{}))
	if resFail.OK || resFail.Error == "" {
		t.Fatalf("expected OK=false with error, got %+v", resFail)
	}
	if strings.Contains(resFail.Error, tok) || strings.Contains(resFail.Error, "TESTTELEGRAMTOKEN") {
		t.Fatalf("telegram-backup error leaked token: %q", resFail.Error)
	}
}

func TestTelegramBackupDailySchedule(t *testing.T) {
	e := newTestEnv(t)
	t.Cleanup(e.srv.closeTelegram)

	// Start at 2026-12-15 10:00 local time with backup_hour = 3.
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 15, 10, 0, 0, 0, time.Local).UTC()
	setNow := func(tLocal time.Time) {
		nowMu.Lock()
		curNow = tLocal.UTC()
		nowMu.Unlock()
	}
	e.srv.Now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	const tok = "123456789:TESTTELEGRAMTOKEN_sched"
	const chatID = "-100111222333"

	var (
		mu          sync.Mutex
		failUpload  bool
		uploadCount atomic.Int32
	)
	fakeTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/sendDocument") {
			uploadCount.Add(1)
			mu.Lock()
			fail := failUpload
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if fail {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":500,"description":"upstream fail"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer fakeTG.Close()
	e.srv.tg.baseURL = fakeTG.URL
	e.srv.tg.minInterval = -1

	ctx := t.Context()
	if err := e.st.PutSecret(ctx, store.SecretTelegramToken, tok); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSetting(ctx, store.SettingTelegram, api.TelegramSettings{
		Enabled:       false,
		BackupEnabled: true,
		BackupHour:    3,
		ChatID:        chatID,
		CIGranularity: api.TelegramCIGranularityRun,
	}); err != nil {
		t.Fatal(err)
	}

	// First sight at 10:00 (> 03:00): baselines to today's slot without firing retroactively.
	e.srv.checkTelegramBackupDue(ctx)
	if uploadCount.Load() != 0 {
		t.Fatalf("first sight fired unexpected upload (count=%d)", uploadCount.Load())
	}
	var lastSlot string
	if found, err := e.st.GetState(ctx, telegramBackupLastSlotKey, &lastSlot); err != nil || !found || lastSlot != "2026-12-15" {
		t.Fatalf("baselined last_slot = (%q, %v, %v), want 2026-12-15", lastSlot, found, err)
	}

	// Next day at 02:59 (< 03:00): still not due yet.
	setNow(time.Date(2026, 12, 16, 2, 59, 0, 0, time.Local))
	e.srv.checkTelegramBackupDue(ctx)
	if uploadCount.Load() != 0 {
		t.Fatalf("02:59 fired early (count=%d)", uploadCount.Load())
	}

	// At 03:00 on 2026-12-16: backup fires once and records 2026-12-16.
	setNow(time.Date(2026, 12, 16, 3, 0, 0, 0, time.Local))
	e.srv.checkTelegramBackupDue(ctx)
	if uploadCount.Load() != 1 {
		t.Fatalf("03:00 uploadCount = %d, want 1", uploadCount.Load())
	}
	if _, err := e.st.GetState(ctx, telegramBackupLastSlotKey, &lastSlot); err != nil || lastSlot != "2026-12-16" {
		t.Fatalf("last_slot after upload = %q, want 2026-12-16", lastSlot)
	}

	// Repeated check in the same slot does not re-upload.
	e.srv.checkTelegramBackupDue(ctx)
	if uploadCount.Load() != 1 {
		t.Fatalf("same-slot recheck uploaded again (count=%d)", uploadCount.Load())
	}

	// Failure retry cap: on 2026-12-17, failing twice (initial + 1 retry) marks last_slot so it stops spamming.
	mu.Lock()
	failUpload = true
	mu.Unlock()
	setNow(time.Date(2026, 12, 17, 3, 0, 0, 0, time.Local))

	e.srv.checkTelegramBackupDue(ctx) // attempt 1 -> records failed_slot
	if uploadCount.Load() != 2 {
		t.Fatalf("attempt 1 uploadCount = %d, want 2", uploadCount.Load())
	}
	if _, err := e.st.GetState(ctx, telegramBackupLastSlotKey, &lastSlot); err != nil || lastSlot != "2026-12-16" {
		t.Fatalf("last_slot after 1st failure = %q, want 2026-12-16 (allow 1 retry)", lastSlot)
	}

	e.srv.checkTelegramBackupDue(ctx) // attempt 2 (1 retry) -> marks last_slot = 2026-12-17
	if uploadCount.Load() != 3 {
		t.Fatalf("attempt 2 uploadCount = %d, want 3", uploadCount.Load())
	}
	if _, err := e.st.GetState(ctx, telegramBackupLastSlotKey, &lastSlot); err != nil || lastSlot != "2026-12-17" {
		t.Fatalf("last_slot after retry = %q, want 2026-12-17", lastSlot)
	}

	e.srv.checkTelegramBackupDue(ctx) // third check must not retry again
	if uploadCount.Load() != 3 {
		t.Fatalf("post-retry check spammed upload (count=%d)", uploadCount.Load())
	}
}
