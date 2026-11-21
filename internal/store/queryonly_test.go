package store

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
)

func fileDigest(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

// A database copied while its writer was open has committed frames only in
// the WAL. Inspecting it must read them without checkpointing: the database
// file, the WAL and the shared-memory file are left exactly as they were.
func TestOpenQueryOnlyLeavesPendingWAL(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "agentsmith.db")
	w, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.PutSecret(ctx, SecretGitHubToken, "ghp_TESTTOKENwal"); err != nil {
		t.Fatal(err)
	}
	// Snapshot db + wal + shm while the writer still holds them open.
	dir := t.TempDir()
	db := filepath.Join(dir, "agentsmith.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(src + suffix)
		if err != nil {
			t.Fatalf("fixture %s: %v", suffix, err)
		}
		if err := os.WriteFile(db+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if fi, _ := os.Stat(db + "-wal"); fi.Size() == 0 {
		t.Fatal("fixture has no pending WAL")
	}
	before := map[string][32]byte{}
	for _, suffix := range []string{"", "-wal"} {
		before[suffix] = fileDigest(t, db+suffix)
	}

	st, err := OpenQueryOnly(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := st.GetSecret(ctx, SecretGitHubToken); err != nil || !found {
		t.Fatalf("committed WAL frame not visible: found=%v err=%v", found, err)
	}
	if err := st.PutSecret(ctx, "probe", "x"); err == nil {
		t.Fatal("a query-only store accepted a write")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for suffix, want := range before {
		if _, err := os.Stat(db + suffix); err != nil {
			t.Fatalf("agentsmith.db%s removed: %v", suffix, err)
		}
		if fileDigest(t, db+suffix) != want {
			t.Fatalf("agentsmith.db%s changed", suffix)
		}
	}
	if _, err := os.Stat(db + "-shm"); err != nil {
		t.Fatal("-shm removed")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 3 {
		t.Fatalf("directory now holds %d entries, want the same 3", len(entries))
	}
}

func TestOpenQueryOnlyRefusesMissingAndCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	if _, err := OpenQueryOnly(filepath.Join(dir, "agentsmith.db")); err == nil {
		t.Fatal("opened a missing database")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("created %d files", len(entries))
	}
}
