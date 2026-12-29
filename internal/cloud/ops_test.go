package cloud

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOpsUsage(t *testing.T) {
	for _, args := range [][]string{
		nil, {"backup"}, {"backup", "--key", "sensitive-input"}, {"backup", "--unknown=sensitive-input"},
		{"restore", "--key-file", "relative", "--in", "relative"}, {"restore", "--current-dir", "only"},
	} {
		if err := operations(args); !errors.Is(err, errOpsUsage) || strings.Contains(err.Error(), "sensitive-input") {
			t.Fatal("unsafe CLI error")
		}
	}
}

func TestOpsOffline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX storage")
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "source")
	dest := filepath.Join(root, "target")
	out := filepath.Join(root, "backup")
	keyFile := filepath.Join(root, "key")
	key := make([]byte, 32)
	rand.Read(key)
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(key)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockData(dir)
	if err != nil {
		t.Fatal(err)
	}
	opsSource(t, dir)
	backup := []string{"backup", "--key-file", keyFile, "--data-dir", dir, "--out", out}
	verify := []string{"backup", "--key-file", keyFile, "--verify", out}
	restore := []string{"restore", "--key-file", keyFile, "--in", out, "--current-dir", dir, "--data-dir", dest}
	if !errors.Is(operations(backup), errDataLock) || !errors.Is(operations(restore), errDataLock) {
		t.Fatal("storage lock bypassed")
	}
	unlock()
	if err := operations(backup); err != nil {
		t.Fatal(err)
	}
	if err := operations(backup); !errors.Is(err, errOutput) {
		t.Fatal("overwrote backup")
	}
	if err := operations(verify); err != nil {
		t.Fatal(err)
	}
	if err := operations(restore); err != nil {
		t.Fatal(err)
	}
	if err := operations(restore); !errors.Is(err, errDestination) {
		t.Fatal("overwrote nonempty target")
	}
	for _, path := range []string{out, filepath.Join(dest, "control.db"), fleetDBPath(dest, strings.Repeat("a", 32))} {
		if st, err := os.Lstat(path); err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("missing or public output")
		}
	}
	if err = os.Chmod(keyFile, 0644); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(operations(verify), errOpsFile) {
		t.Fatal("public key file accepted")
	}
	if err = os.Chmod(keyFile, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(keyFile, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readBackupKey(link); err == nil {
		t.Fatal("followed symlink")
	}
	if err := os.WriteFile(keyFile, []byte("obviously-invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(operations(verify), errOpsFile) {
		t.Fatal("malformed key accepted")
	}
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(key)), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(out, 10); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(root, "bad")
	restore[len(restore)-1] = bad
	if !errors.Is(operations(restore), errArchive) {
		t.Fatal("corrupt archive restored")
	}
	if entries, err := os.ReadDir(bad); err != nil || len(entries) > 0 {
		t.Fatal("failed restore left partial state")
	}
	if err := os.Mkdir(filepath.Join(bad, restorePrefix+"interrupted"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := lockData(bad); err == nil {
		t.Fatal("interrupted restore served")
	}
}
