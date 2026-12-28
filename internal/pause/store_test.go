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
	run := filepath.Join(testutil.TrustedTempDir(t, config.SystemTrust().CheckPath), "run")
	return store{dir: dir, run: run, trust: config.SystemTrust()}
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
	for _, name := range []string{filepath.Join(s.dir, "state.json"), filepath.Join(s.run, holdName)} {
		if info, err := os.Stat(name); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v, %v", name, info, err)
		}
	}
	if err := s.Unhold(); err != nil {
		t.Fatal(err)
	}
	held(false)

	// Nothing is written through a link.
	other := filepath.Join(s.dir, "other")
	if err := os.WriteFile(other, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Join(s.dir, "state.json.new"), filepath.Join(s.dir, "audit.log"), filepath.Join(s.run, holdName+".new")} {
		testutil.Symlink(t, other, name)
	}
	if s.Save([]byte("x")) == nil || s.Hold("x") == nil || s.Audit([]byte("x")) == nil {
		t.Fatal("written through a link")
	}
	held(false) // a hold that was not finished is none
	if data, _ := os.ReadFile(other); string(data) != "kept" {
		t.Fatalf("%q", data)
	}
}

// spoil has what can become of the state file and of its folder. In no such
// case is a state read.
var spoil = map[string]func(t *testing.T, dir string) error{
	"missing":                     func(_ *testing.T, dir string) error { return os.Remove(filepath.Join(dir, "state.json")) },
	"a file that others can read": func(_ *testing.T, dir string) error { return os.Chmod(filepath.Join(dir, "state.json"), 0o640) },
	"a file that others can write": func(_ *testing.T, dir string) error {
		return os.Chmod(filepath.Join(dir, "state.json"), 0o602)
	},
	"too long": func(_ *testing.T, dir string) error {
		return os.Truncate(filepath.Join(dir, "state.json"), maxState+1)
	},
	"a link": func(t *testing.T, dir string) error {
		state, moved := filepath.Join(dir, "state.json"), filepath.Join(dir, "moved")
		err := os.Rename(state, moved)
		testutil.Symlink(t, moved, state)
		return err
	},
	"a pipe": func(_ *testing.T, dir string) error {
		state := filepath.Join(dir, "state.json")
		return errors.Join(os.Remove(state), syscall.Mkfifo(state, 0o600))
	},
	"a folder that others can enter": func(_ *testing.T, dir string) error { return os.Chmod(dir, 0o750) },
	// Moved to beside it: a temp folder may be on another disk.
	"no folder": func(_ *testing.T, dir string) error { return os.Rename(dir, dir+"-moved") },
	"a folder behind a link": func(t *testing.T, dir string) error {
		err := os.Rename(dir, dir+"-moved")
		testutil.Symlink(t, dir+"-moved", dir)
		return err
	},
}

func TestNoStateIsRead(t *testing.T) {
	for name, do := range spoil {
		s := testStore(t)
		if err := errors.Join(s.Save([]byte("text")), do(t, s.dir)); err != nil {
			t.Fatal(err)
		}
		if data, err := s.Load(); err == nil {
			t.Errorf("%s: %q", name, data)
		}
		if strings.Contains(name, "folder") && (s.Save([]byte("x")) == nil || s.Audit([]byte("x")) == nil) {
			t.Errorf("%s: something was written", name)
		}
	}
	if os.Geteuid() != 0 {
		s := testStore(t)
		if err := s.Save([]byte("text")); err != nil {
			t.Fatal(err)
		}
		if s.trust.EUID++; true {
			if data, err := s.Load(); err == nil {
				t.Errorf("of another account: %q", data)
			}
		}
	}
}

// Whatever has the name of the hold says sealed, also in a folder with other
// rights. Only one that the start condition would not see is an error besides.
// Each of them can be removed.
func TestAnyHoldCounts(t *testing.T) {
	for name, tc := range map[string]struct {
		do     func(t *testing.T, dir, hold string) error
		unseen bool
	}{
		"empty":            {func(_ *testing.T, _, hold string) error { return os.Truncate(hold, 0) }, false},
		"damaged":          {func(_ *testing.T, _, hold string) error { return os.WriteFile(hold, []byte{0, 1}, 0o600) }, false},
		"no rights at all": {func(_ *testing.T, _, hold string) error { return os.Chmod(hold, 0) }, false},
		"everybody's":      {func(_ *testing.T, _, hold string) error { return os.Chmod(hold, 0o666) }, false},
		"a folder": {func(_ *testing.T, _, hold string) error {
			return errors.Join(os.Remove(hold), os.Mkdir(hold, 0o700))
		}, false},
		"a link that leads nowhere": {func(t *testing.T, dir, hold string) error {
			err := os.Remove(hold)
			testutil.Symlink(t, filepath.Join(dir, "none"), hold)
			return err
		}, true},
		"in a folder of everybody":             {func(_ *testing.T, dir, _ string) error { return os.Chmod(dir, 0o777) }, false},
		"in a folder that nobody can enter":    {func(_ *testing.T, dir, _ string) error { return os.Chmod(dir, 0o700) }, true},
		"in one that only the group can enter": {func(_ *testing.T, dir, _ string) error { return os.Chmod(dir, 0o750) }, true},
	} {
		s := testStore(t)
		if err := errors.Join(s.Hold("id"), tc.do(t, s.run, filepath.Join(s.run, holdName))); err != nil {
			t.Fatal(err)
		}
		if held, err := s.Held(); !held || tc.unseen != (err != nil) {
			t.Errorf("%s: %v, %v", name, held, err)
		}
		if err := s.Unhold(); err != nil {
			t.Errorf("%s: not removed: %v", name, err)
		}
		if held, err := s.Held(); held || err != nil {
			t.Errorf("%s: still there: %v, %v", name, held, err)
		}
	}

	// Without a folder there is none, and nothing to remove. A folder that can't
	// be read says nothing.
	s := testStore(t)
	if held, err := s.Held(); held || err != nil || s.Unhold() != nil {
		t.Errorf("without a folder: %v, %v", held, err)
	}
	if err := os.WriteFile(s.run, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if held, err := s.Held(); held || err == nil || s.Unhold() == nil {
		t.Errorf("a file in place of the folder: %v, %v", held, err)
	}
}

// The start condition runs as the runner's account. So everybody can enter the
// folder of the hold, whatever the umask is, and only its owner can change it.
func TestTheFolderOfTheHold(t *testing.T) {
	was := syscall.Umask(0o077)
	defer syscall.Umask(was)
	for name, make := range map[string]func(dir string) error{
		"none":                  func(string) error { return nil },
		"one with fewer rights": func(dir string) error { return os.Mkdir(dir, 0o700) },
	} {
		s := testStore(t)
		if err := errors.Join(make(s.run), s.Hold("id")); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if info, err := os.Stat(s.run); err != nil || info.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, %v", name, info, err)
		}
		if held, err := s.Held(); !held || err != nil {
			t.Errorf("%s: %v, %v", name, held, err)
		}
	}
	for name, make := range map[string]func(s *store) error{
		"one that others can write to": func(s *store) error { return errors.Join(os.Mkdir(s.run, 0o755), os.Chmod(s.run, 0o775)) },
		"one below such a folder":      func(s *store) error { return os.Chmod(filepath.Dir(s.run), 0o777) },
		"a file":                       func(s *store) error { return os.WriteFile(s.run, nil, 0o600) },
		"a link": func(s *store) error {
			err := os.Mkdir(s.run+"-moved", 0o755)
			testutil.Symlink(t, s.run+"-moved", s.run)
			return err
		},
		"one of another account": func(s *store) error { s.trust.EUID++; return nil },
	} {
		if name == "one of another account" && os.Geteuid() == 0 {
			continue
		}
		s := testStore(t)
		if err := make(&s); err != nil {
			t.Fatal(err)
		}
		if s.Hold("id") == nil {
			t.Errorf("%s: written", name)
		}
		if held, _ := s.Held(); held {
			t.Errorf("%s: a hold", name)
		}
	}
}

// A state that can't be written completely is not put in place of the old one,
// and a line that can't is not taken for written.
func TestSaveKeepsTheOldStateOnAFailure(t *testing.T) {
	const most = 1 << 20 // bytes in a file, once the disk is full; go test's own files have fewer
	for name, fault := range map[string]func(s store){
		"it can't begin": func(s store) {
			for _, file := range []string{"state.json.new", "audit.log"} {
				if err := os.Mkdir(filepath.Join(s.dir, file), 0o700); err != nil {
					t.Fatal(err)
				}
			}
		},
		"the disk is full halfway": func(store) {
			var was syscall.Rlimit
			if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &was); err != nil {
				t.Fatal(err)
			}
			now := was
			now.Cur = most
			if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &now); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &was) })
		},
	} {
		s := testStore(t)
		if err := s.Save([]byte("old")); err != nil {
			t.Fatal(err)
		}
		fault(s)
		if long := make([]byte, most+1); s.Save(long) == nil || s.Audit(long) == nil {
			t.Errorf("%s: no error", name)
		}
		if data, err := s.Load(); string(data) != "old" || err != nil {
			t.Errorf("%s: %q, %v", name, data, err)
		}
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
	// What a full disk left of an earlier line stays on its own.
	if err := os.WriteFile(file, append(data, "thi"...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Audit([]byte("fourth")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(file); string(data) != "first\nsecond\nthi\nfourth\n" {
		t.Fatalf("%q", data)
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

func TestPlace(t *testing.T) {
	s := testStore(t)
	defer syscall.Umask(syscall.Umask(0o077))
	file := filepath.Join(s.dir, "rule")
	is := func(what, text string, mode os.FileMode) {
		t.Helper()
		data, err := os.ReadFile(file)
		info, err2 := os.Lstat(file)
		if err != nil || err2 != nil || string(data) != text || info.Mode() != mode {
			t.Fatalf("%s: %q, %v, %v, %v", what, data, info, err, err2)
		}
		if _, err := os.Lstat(file + ".new"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: something is left: %v", what, err)
		}
	}
	if err := place(s.trust, file, []byte("a longer text"), 0o755, nil); err != nil {
		t.Fatal(err)
	}
	is("the first", "a longer text", 0o755)

	// Another program looks at it before it takes its place.
	seen := ""
	look := func(verdict error) func(string) error {
		return func(path string) error {
			data, err := os.ReadFile(path)
			seen = filepath.Base(path) + ": " + string(data)
			return errors.Join(verdict, err)
		}
	}
	if err := place(s.trust, file, []byte("bad"), 0o440, look(errors.New("no"))); err == nil || seen != "rule.new: bad" {
		t.Fatalf("%v, saw %q", err, seen)
	}
	is("after a refusal", "a longer text", 0o755)
	if err := place(s.trust, file, []byte("good"), 0o440, look(nil)); err != nil || seen != "rule.new: good" {
		t.Fatalf("%v, saw %q", err, seen)
	}
	is("a new one", "good", 0o440)
	if err := place(s.trust, file, []byte("again"), 0o440, nil); err != nil {
		t.Fatal(err)
	}
	is("one more", "again", 0o440)

	other := filepath.Join(s.dir, "other")
	if err := os.WriteFile(other, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.Symlink(t, other, file+".new")
	if err := place(s.trust, file, []byte("x"), 0o440, nil); err == nil {
		t.Fatal("written through a link")
	}
	if data, _ := os.ReadFile(other); string(data) != "kept" {
		t.Fatalf("%q", data)
	}
}

func TestOnlyInFoldersOfRoots(t *testing.T) {
	s := testStore(t)
	open := filepath.Join(s.dir, "open")
	if err := errors.Join(os.Mkdir(open, 0o755), os.Chmod(open, 0o775)); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{open, filepath.Join(s.dir, "none")} {
		if err := place(s.trust, filepath.Join(dir, "x"), nil, 0o600, nil); err == nil {
			t.Errorf("%s: a file was placed", filepath.Base(dir))
		}
		if err := makeFolder(s.trust, filepath.Join(dir, "x"), 0o700); err == nil {
			t.Errorf("%s: a folder was made", filepath.Base(dir))
		}
	}
}

func TestMakeFolderAndRemove(t *testing.T) {
	s := testStore(t)
	defer syscall.Umask(syscall.Umask(0o077))
	dir := filepath.Join(s.dir, "libexec")
	mode := func(want os.FileMode) {
		t.Helper()
		if info, err := os.Lstat(dir); err != nil || info.Mode() != os.ModeDir|want {
			t.Fatalf("%v, %v", info, err)
		}
	}
	if err := makeFolder(s.trust, dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mode(0o755)
	// One that is there stays as it is.
	if err := makeFolder(s.trust, dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mode(0o755)

	file := filepath.Join(dir, "x")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := remove(file); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if err := remove(filepath.Join(s.dir, "none", "x")); err != nil {
		t.Errorf("without its folder: %v", err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := remove(dir); err == nil {
		t.Error("what could not be removed was not noticed")
	}
}
