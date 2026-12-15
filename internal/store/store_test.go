package store

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestOpenMemoryAndDefaults(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	got, err := s.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.PollIntervalS != 60 || got.BackfillHours != 72 || got.GitHubTokenSet || len(got.WatchedRepos) != 0 {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	// A price row stored by an older version is ignored, not an error.
	if err := s.PutSetting(ctx, "price_per_minute_usd", map[string]float64{"linux": 0.006}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Settings(ctx); err != nil {
		t.Fatalf("old price row: %v", err)
	}

	got.WatchedRepos = []string{"acme/web"}
	got.PollIntervalS = 120
	if err := s.SaveSettings(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSecret(ctx, SecretGitHubToken, "test-token"); err != nil {
		t.Fatal(err)
	}
	again, err := s.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again.PollIntervalS != 120 || len(again.WatchedRepos) != 1 || !again.GitHubTokenSet {
		t.Fatalf("settings did not round-trip: %+v", again)
	}
}

func TestOpenFilePermissionsAndReopen(t *testing.T) {
	t.Run("portable filename", func(t *testing.T) {
		testOpenFilePermissionsAndReopen(t, "data dir#y%z")
	})
	t.Run("question mark in filename", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows filenames cannot contain a question mark")
		}
		testOpenFilePermissionsAndReopen(t, "data dir?x=1#y%z")
	})
}

func testOpenFilePermissionsAndReopen(t *testing.T, name string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	path := filepath.Join(dir, "agentsmith.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutState(context.Background(), "k", map[string]int{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("db mode = %v, want 0600", fi.Mode().Perm())
	}
	di, _ := os.Stat(dir)
	if runtime.GOOS != "windows" && di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v, want 0700", di.Mode().Perm())
	}

	s2, err := Open(path) // migrations must be idempotent
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	var v map[string]int
	found, err := s2.GetState(context.Background(), "k", &v)
	if err != nil || !found || v["a"] != 1 {
		t.Fatalf("state did not persist: found=%v v=%v err=%v", found, v, err)
	}
}

func TestTelegramSettingsAndSecret(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	got, err := s.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Telegram == nil {
		t.Fatal("Telegram = nil, want defaults")
	}
	wantDefault := api.TelegramSettings{
		CIGranularity: api.TelegramCIGranularityRun,
		BackupHour:    api.TelegramDefaultBackupHour,
	}
	if *got.Telegram != wantDefault {
		t.Fatalf("default Telegram = %+v, want %+v", *got.Telegram, wantDefault)
	}

	// TokenSet is read-only: writing TokenSet: true in settings JSON must not
	// report TokenSet without SecretTelegramToken in the secrets table.
	wantSaved := api.TelegramSettings{
		Enabled:             true,
		ChatID:              "-1001234567890",
		TokenSet:            true,
		CommandsEnabled:     true,
		BackupEnabled:       true,
		BackupHour:          14,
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
	got.Telegram = &wantSaved
	if err := s.SaveSettings(ctx, got); err != nil {
		t.Fatal(err)
	}

	afterSave, err := s.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantAfterSave := wantSaved
	wantAfterSave.TokenSet = false
	if afterSave.Telegram == nil || *afterSave.Telegram != wantAfterSave {
		t.Fatalf("after SaveSettings = %+v, want %+v", afterSave.Telegram, wantAfterSave)
	}

	// Setting and deleting SecretTelegramToken controls TokenSet.
	if err := s.PutSecret(ctx, SecretTelegramToken, "000000000:TESTTELEGRAMTOKEN"); err != nil {
		t.Fatal(err)
	}
	withSecret, err := s.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if withSecret.Telegram == nil || !withSecret.Telegram.TokenSet {
		t.Fatalf("withSecret.Telegram.TokenSet = false, want true (%+v)", withSecret.Telegram)
	}

	if err := s.DeleteSecret(ctx, SecretTelegramToken); err != nil {
		t.Fatal(err)
	}
	withoutSecret, err := s.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if withoutSecret.Telegram == nil || withoutSecret.Telegram.TokenSet {
		t.Fatalf("withoutSecret.Telegram.TokenSet = true, want false (%+v)", withoutSecret.Telegram)
	}

	// ReplaceSettings never touches SettingTelegram (whether nil or non-nil);
	// Telegram settings are updated only via PATCH.
	if err := s.ReplaceSettings(ctx, api.Settings{
		WatchedRepos:  []string{"acme/web"},
		PollIntervalS: 60,
		BackfillHours: 72,
	}); err != nil {
		t.Fatal(err)
	}
	preserved, err := s.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if preserved.Telegram == nil || *preserved.Telegram != wantAfterSave {
		t.Fatalf("ReplaceSettings(nil Telegram) modified Telegram: %+v", preserved.Telegram)
	}

	updatedTG := api.TelegramSettings{
		Enabled:       false,
		ChatID:        "123456789",
		CIGranularity: api.TelegramCIGranularityJob,
	}
	if err := s.ReplaceSettings(ctx, api.Settings{
		WatchedRepos:  []string{"acme/web"},
		PollIntervalS: 90,
		BackfillHours: 48,
		Telegram:      &updatedTG,
	}); err != nil {
		t.Fatal(err)
	}
	replaced, err := s.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if replaced.PollIntervalS != 90 || replaced.BackfillHours != 48 {
		t.Fatalf("ReplaceSettings did not update PUT fields: %+v", replaced)
	}
	if replaced.Telegram == nil || *replaced.Telegram != wantAfterSave {
		t.Fatalf("ReplaceSettings(non-nil Telegram) modified Telegram: %+v, want %+v", replaced.Telegram, wantAfterSave)
	}
}

func TestReplaceStateDeletesOld(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.PutState(ctx, "old", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceState(ctx, "ptr", "new", "old"); err != nil {
		t.Fatal(err)
	}
	var v int
	if found, err := s.GetState(ctx, "old", &v); err != nil || found {
		t.Fatalf("old row: found=%v err=%v", found, err)
	}
	var ptr string
	if found, err := s.GetState(ctx, "ptr", &ptr); err != nil || !found || ptr != "new" {
		t.Fatalf("ptr = %q, found=%v err=%v", ptr, found, err)
	}
	// An empty old deletes nothing, not even a row whose key is empty.
	if err := s.PutState(ctx, "", 7); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceState(ctx, "ptr", "again", ""); err != nil {
		t.Fatal(err)
	}
	if found, err := s.GetState(ctx, "ptr", &ptr); err != nil || !found || ptr != "again" {
		t.Fatalf("ptr = %q, found=%v err=%v", ptr, found, err)
	}
	if found, err := s.GetState(ctx, "", &v); err != nil || !found || v != 7 {
		t.Fatalf("row with the empty key: %d, found=%v err=%v", v, found, err)
	}
	// The key itself as old is written, not deleted.
	if err := s.ReplaceState(ctx, "ptr", "self", "ptr"); err != nil {
		t.Fatal(err)
	}
	if found, err := s.GetState(ctx, "ptr", &ptr); err != nil || !found || ptr != "self" {
		t.Fatalf("ptr = %q, found=%v err=%v", ptr, found, err)
	}
}

// A failed delete takes the write back with it: one transaction.
func TestReplaceStateRollsBackWhenDeleteFails(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.PutState(ctx, "ptr", "old"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutState(ctx, "old", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, `CREATE TRIGGER fail_old_delete BEFORE DELETE ON state WHEN OLD.key = 'old'
		BEGIN SELECT RAISE(ABORT,'test delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceState(ctx, "ptr", "new", "old"); err == nil {
		t.Fatal("the failed delete was hidden")
	}
	var ptr string
	if found, err := s.GetState(ctx, "ptr", &ptr); err != nil || !found || ptr != "old" {
		t.Fatalf("after the failed delete ptr = %q, found=%v err=%v", ptr, found, err)
	}
	var v int
	if found, err := s.GetState(ctx, "old", &v); err != nil || !found || v != 1 {
		t.Fatalf("after the failed delete old = %d, found=%v err=%v", v, found, err)
	}
	if _, err := s.DB.ExecContext(ctx, `DROP TRIGGER fail_old_delete`); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceState(ctx, "ptr", "new", "old"); err != nil {
		t.Fatal(err)
	}
	if found, err := s.GetState(ctx, "ptr", &ptr); err != nil || !found || ptr != "new" {
		t.Fatalf("after the retry ptr = %q, found=%v err=%v", ptr, found, err)
	}
	if found, err := s.GetState(ctx, "old", &v); err != nil || found {
		t.Fatalf("after the retry old: found=%v err=%v", found, err)
	}
}
