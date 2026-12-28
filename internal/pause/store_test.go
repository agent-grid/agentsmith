//go:build unix

package pause

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func testStore(t *testing.T) store {
	dir := testutil.TrustedTempDir(t, config.SystemTrust().CheckPath)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return store{dir: dir, trust: config.SystemTrust()}
}

func codeOf(err error) string {
	var r *refusal
	if errors.As(err, &r) {
		return r.code
	}
	return ""
}

func TestLock(t *testing.T) {
	s := testStore(t)
	unlock, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(); codeOf(err) != codeBusy {
		t.Fatalf("a second lock: %v", err)
	}
	unlock()
	if unlock, err = s.Lock(); err != nil {
		t.Fatal(err)
	}
	unlock()

	link := filepath.Join(s.dir, "link")
	testutil.Symlink(t, s.dir, link)
	open := filepath.Join(s.dir, "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"missing": filepath.Join(s.dir, "none"), "a link": link, "one that others can enter": open} {
		if _, err := (store{dir: dir, trust: s.trust}).Lock(); codeOf(err) != codeState {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := os.Chmod(s.dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := (store{dir: open, trust: s.trust}).Lock(); codeOf(err) != codeState {
		t.Errorf("below a folder that others can write to: %v", err)
	}
}

func TestStateFiles(t *testing.T) {
	s := testStore(t)
	if data, err := s.Load(); data != nil || err != nil {
		t.Fatalf("no state: %q, %v", data, err)
	}
	for _, want := range []string{"a long first one", "short"} {
		if err := s.Save([]byte(want)); err != nil {
			t.Fatal(err)
		}
		if data, err := s.Load(); string(data) != want || err != nil {
			t.Fatalf("%q, %v", data, err)
		}
	}
	held := func(want bool) {
		t.Helper()
		if got, err := s.Held(); got != want || err != nil {
			t.Fatalf("held %v, %v", got, err)
		}
	}
	held(false)
	if err := errors.Join(s.Unhold(), s.Hold("an id")); err != nil {
		t.Fatal(err)
	}
	held(true)
	for _, name := range []string{"state.json", holdName} {
		if info, err := os.Stat(filepath.Join(s.dir, name)); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v, %v", name, info, err)
		}
	}
	if err := s.Unhold(); err != nil {
		t.Fatal(err)
	}
	held(false)

	// Nothing is written through a link, and a link is no hold.
	other := filepath.Join(s.dir, "other")
	if err := os.WriteFile(other, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"state.json.new", holdName, "audit.log"} {
		testutil.Symlink(t, other, filepath.Join(s.dir, name))
	}
	if s.Save([]byte("x")) == nil || s.Audit([]byte("x")) == nil {
		t.Fatal("written through a link")
	}
	if held, err := s.Held(); held || err == nil {
		t.Fatalf("a link is taken for a hold: %v, %v", held, err)
	}
	if data, _ := os.ReadFile(other); string(data) != "kept" {
		t.Fatalf("%q", data)
	}
}

// A state that can't be written completely is not put in place of the old one.
func TestSaveKeepsTheOldStateOnAFailure(t *testing.T) {
	s := testStore(t)
	if err := s.Save([]byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.dir, "state.json.new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Save([]byte("new")); err == nil {
		t.Fatal("no error")
	}
	if data, err := s.Load(); string(data) != "old" || err != nil {
		t.Fatalf("%q, %v", data, err)
	}
}

func TestAuditOnlyAdds(t *testing.T) {
	s := testStore(t)
	for _, line := range []string{"first", "second"} {
		if err := s.Audit([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(s.dir, "audit.log")
	data, err := os.ReadFile(file)
	if info, _ := os.Stat(file); err != nil || !bytes.Equal(data, []byte("first\nsecond\n")) || info.Mode().Perm() != 0o600 {
		t.Fatalf("%q, %v", data, err)
	}
	for _, other := range []string{"", "second", "first\nsecond\nthird\n", "first\nsecnod\n"} {
		if endsWith(strings.NewReader(other), int64(len(other)), []byte("second\n")) == nil {
			t.Errorf("%q was taken for the line", other)
		}
	}
}

func TestReadOwned(t *testing.T) {
	trust := config.SystemTrust()
	dir := testStore(t).dir
	file := filepath.Join(dir, "sub", "file")
	if err := os.Mkdir(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("text"), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := readOwned(trust, file, 4); err != nil || string(data) != "text" {
		t.Fatalf("%q, %v", data, err)
	}
	refused := func(what, name string, max int64, trust config.Trust) {
		t.Helper()
		if _, err := readOwned(trust, name, max); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	refused("too long", file, 3, trust)
	refused("missing", file+"x", 9, trust)
	refused("a folder", filepath.Dir(file), 1<<20, trust)
	testutil.Symlink(t, file, filepath.Join(dir, "link"))
	refused("a link", filepath.Join(dir, "link"), 9, trust)
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("a pipe", filepath.Join(dir, "pipe"), 9, trust)
	if os.Geteuid() != 0 {
		stranger := trust
		stranger.EUID++
		refused("a file of another account", file, 9, stranger)
	}
	for path, mode := range map[string]os.FileMode{file: 0o664, filepath.Dir(file): 0o775} {
		was, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		refused("writable by the group: "+filepath.Base(path), file, 9, trust)
		if err := os.Chmod(path, was.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
}
