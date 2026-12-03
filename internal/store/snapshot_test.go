package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"syscall"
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

// dirState is every entry of dir with its digest and mode.
func dirState(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		fi, _ := e.Info()
		out[e.Name()] = fmt.Sprintf("%s %x", fi.Mode(), fileDigest(t, filepath.Join(dir, e.Name())))
	}
	return out
}

func sameState(t *testing.T, before, after map[string]string) {
	t.Helper()
	var b, a []string
	for k := range before {
		b = append(b, k)
	}
	for k := range after {
		a = append(a, k)
	}
	sort.Strings(b)
	sort.Strings(a)
	if len(a) != len(b) {
		t.Fatalf("entries changed: before %v, after %v", b, a)
	}
	for k, v := range before {
		if after[k] != v {
			t.Fatalf("%s changed", k)
		}
	}
}

// A database copied while its writer was open has committed frames only in
// the WAL. A snapshot reads them, and db, -wal and -shm keep their bytes.
func TestOpenSnapshotLeavesPendingWAL(t *testing.T) {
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
	before := dirState(t, dir)

	st, closeFn, err := OpenSnapshot(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := st.GetSecret(ctx, SecretGitHubToken); err != nil || !found {
		t.Fatalf("committed WAL frame not visible: found=%v err=%v", found, err)
	}
	if err := st.PutSecret(ctx, "probe", "x"); err == nil {
		t.Fatal("a snapshot accepted a write")
	}
	closeFn()
	sameState(t, before, dirState(t, dir))
}

// A cleanly closed WAL-mode database has no sidecars; inspecting it must not
// create any, and the private copy is gone afterwards.
func TestOpenSnapshotCreatesNoSidecars(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "agentsmith.db")
	w, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.PutSecret(context.Background(), SecretGitHubToken, "ghp_TESTTOKENclean"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	before := dirState(t, dir)
	if len(before) != 1 {
		t.Fatalf("fixture has sidecars: %v", before)
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	st, closeFn, err := OpenSnapshot(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, _ := st.GetSecret(context.Background(), SecretGitHubToken); !found {
		t.Fatal("token not visible in the snapshot")
	}
	closeFn()
	sameState(t, before, dirState(t, dir))
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("snapshot copy left behind: %d entries", len(left))
	}
}

func TestOpenSnapshotRefusesMissingAndSymlink(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := OpenSnapshot(filepath.Join(dir, "agentsmith.db")); err == nil {
		t.Fatal("opened a missing database")
	}
	real := filepath.Join(t.TempDir(), "real.db")
	w, err := Open(real)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	link := filepath.Join(dir, "agentsmith.db")
	if err := os.Symlink(real, link); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skip("creating a symlink requires a Windows privilege or Developer Mode")
		}
		t.Fatal(err)
	}
	if _, _, err := OpenSnapshot(link); err == nil {
		t.Fatal("followed a symlinked database")
	}
}
