package store

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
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
