//go:build !windows

package serverupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func me() Account { return Account{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())} }

// realChild works with a copy of this test's program, which TestMain makes a
// child.
func realChild(t *testing.T, folder string) Child {
	t.Helper()
	path := filepath.Join(testutil.TrustedTempDir(t, config.SystemTrust().CheckPath), "agentsmith")
	from, err := os.Open("/dev/null")
	if exe, e := os.Executable(); e == nil {
		from, err = os.Open(exe)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	to, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0755)
	if err == nil {
		_, err = io.Copy(to, from)
		err = errors.Join(err, to.Close())
	}
	if err != nil {
		t.Fatal(err)
	}
	return Child{Program: path, Account: me(), Folder: folder, Trust: quickTrust()}
}

// fakeChild is a shell script in the place of the program.
func fakeChild(t *testing.T, script string) Child {
	t.Helper()
	path := filepath.Join(testutil.TrustedTempDir(t, config.SystemTrust().CheckPath), "agentsmith")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return Child{Program: path, Account: me(), Folder: "/", Trust: quickTrust()}
}

// The whole way, with a child for each thing that is done in the data folder.
func TestRoundsWithRealChildren(t *testing.T) {
	t.Parallel()
	if raceDetector {
		t.Skip("each child takes a second to start with it; CI runs this without")
	}
	for _, broken := range []string{"", "page"} {
		t.Run("version "+broken, func(t *testing.T) {
			t.Parallel()
			w := due(t, build{Migrates: true, Broken: broken})
			w.child = realChild(t, w.data).Data()
			for _, step := range []string{"copy: after", "program in: after"} {
				w.justKill(step)
				if w.boots(); step == "copy: after" {
					w.mustRound(Failed)
					w.pass(backOff)
				}
			}
			if broken == "" {
				w.mustRound(Updated)
				w.whole(newVersion)
				return
			}
			w.justKill("database aside: after")
			w.mustRound(WentBack)
			w.whole(oldVersion)
			w.sound(scene{ends: WentBack})
		})
	}
}

func TestChildAsksTheServer(t *testing.T) {
	t.Parallel()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			fmt.Fprintln(w, "ok")
		case "/api/agent/v1/info":
			json.NewEncoder(w).Encode(map[string]string{"version": "v0.2.0\x1b[31m\n" + strings.Repeat("x", 1000)})
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html></html>")
		}
	}))
	defer s.Close()
	c := realChild(t, "/")
	l, err := c.Server().Look(t.Context(), s.URL)
	if err != nil || !l.Healthy || !l.Page || !strings.HasPrefix(l.Version, "v0.2.0?[31m?xx") || len(l.Version) != maxText {
		t.Errorf("%+v %v", l, err)
	}
	if _, err := c.Server().Look(t.Context(), "http://127.0.0.1:1"); err == nil || err.Error() != "no answer" {
		t.Error(err)
	}
}

func TestChildReadsTheMachine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := realChild(t, dir)
	if id, err := c.Machine(t.Context()); id != "" || err != nil {
		t.Errorf("without an agent: %q %v", id, err)
	}
	path := filepath.Join(dir, "agent.json")
	os.WriteFile(path, []byte(`{"machine_id":"m1","agent_token":"asa_TESTTOKEN"}`), 0600)
	if id, err := c.Machine(t.Context()); id != "m1" || err != nil {
		t.Errorf("%q %v", id, err)
	}
	os.WriteFile(path, []byte(`asa_TESTTOKEN`), 0600)
	if _, err := c.Machine(t.Context()); err == nil || strings.Contains(err.Error(), "asa_") {
		t.Error(err)
	}
	os.Rename(path, path+"2")
	os.Symlink(path+"2", path)
	if _, err := c.Machine(t.Context()); err == nil {
		t.Error("a link was followed")
	}
}

// What comes back is checked, and nothing that a child does can hold the round.
func TestChildThatMisbehaves(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ script, want string }{
		"garbage":           {`echo hello`, "can't be read"},
		"nothing":           {`exit 0`, "can't be read"},
		"fails":             {`echo '{"format":1}'; exit 3`, "without an answer"},
		"two values":        {`echo '{"format":1}{"format":1}'`, "can't be read"},
		"unknown field":     {`echo '{"format":1,"more":1}'`, "can't be read"},
		"other format":      {`echo '{"format":2}'`, "can't be read"},
		"too long":          {`while :; do echo '                                                                 '; done`, "too long"},
		"too long, goes on": {`trap '' PIPE; while :; do echo '                                                                 '; done 2>/dev/null`, "too long"},
		"hangs":             {`sleep 60`, "longer than it may"},
		"ignores":           {`trap '' TERM HUP INT PIPE; while :; do :; done`, "longer than it may"},
		"leaves a child":    {`sleep 60 & echo '{"format":1}'`, "left something running"},
		"killed":            {`kill -9 $$`, "without an answer"},
		"bad text":          {`printf '{"format":1,"error":"a\\u001b[31m\\nb"}'`, "a?[31m?b"},
		"long text":         {`printf '{"format":1,"error":"%01000d"}' 0`, strings.Repeat("0", maxText)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			limit := 30 * time.Second
			if strings.Contains(c.want, "longer") {
				limit = time.Second
			}
			began := time.Now()
			out, err := fakeChild(t, c.script).call(t.Context(), limit, childRequest{Do: doData})
			if err == nil || !strings.Contains(err.Error(), c.want) || len(err.Error()) > maxText || out.Error != "" {
				t.Errorf("%+v %v", out, err)
			}
			if time.Since(began) > 25*time.Second {
				t.Errorf("took %s", time.Since(began))
			}
		})
	}
	// The round itself is told to stop.
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(200*time.Millisecond, cancel)
	if _, err := fakeChild(t, "sleep 60").Data().Do(ctx, Request{Op: OpCopy}); err == nil {
		t.Error("no error")
	}
	if _, err := fakeChild(t, "cat").Data().Do(t.Context(), Request{Files: map[string]string{"a": strings.Repeat("x", maxRequest)}}); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Error(err)
	}
}

func TestChildRefusesARequest(t *testing.T) {
	t.Parallel()
	c := realChild(t, "/")
	good, _ := json.Marshal(childRequest{Format: childFormat, UID: me().UID, GID: me().GID, Do: doMachine, Folder: "/nowhere"})
	other, _ := json.Marshal(childRequest{Format: childFormat, UID: me().UID + 1, GID: me().GID, Do: doMachine, Folder: "/nowhere"})
	for name, in := range map[string]string{
		"good": string(good) + "\n", "another account": string(other) + "\n",
		"garbage": "hello\n", "two values": string(good) + string(good) + "\n", "more after it": string(good) + "\n ",
		"unknown field": `{"format":1,"x":1}` + "\n", "not whole": string(good), "too long": strings.Repeat(" ", maxRequest+1) + "\n",
	} {
		cmd, err := c.command(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		stdin, _ := cmd.StdinPipe()
		stdout, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			io.WriteString(stdin, in)
			if name == "not whole" {
				stdin.Close()
			}
		}()
		out, _ := io.ReadAll(stdout)
		err = cmd.Wait()
		switch name {
		case "good":
			if err != nil || string(out) != `{"format":1}`+"\n" {
				t.Errorf("%s: %q %v", name, out, err)
			}
		case "another account":
			if !strings.Contains(string(out), "does not have the rights") {
				t.Errorf("%s: %q", name, out)
			}
		case "more after it": // it may have been quicker
		default:
			if err == nil || len(out) > 0 {
				t.Errorf("%s: %q %v", name, out, err)
			}
		}
	}
}

func TestChildRights(t *testing.T) {
	t.Parallel()
	no, yes := func() bool { return false }, func() bool { return true }
	q := childRequest{UID: 501, GID: 20}
	root := childRequest{Root: true}
	for name, c := range map[string]struct {
		q              childRequest
		uid, euid, gid int
		back           func() bool
		ok             bool
	}{
		"its account":         {q, 501, 501, 20, no, true},
		"root can come back":  {q, 501, 501, 20, yes, false},
		"another uid":         {q, 502, 502, 20, no, false},
		"another gid":         {q, 501, 501, 0, no, false},
		"root still there":    {q, 501, 0, 20, no, false},
		"root, not told":      {childRequest{}, 0, 0, 0, yes, false},
		"root, told":          {root, 0, 0, 0, yes, true},
		"root for an account": {childRequest{UID: 501, GID: 20, Root: true}, 0, 0, 0, yes, false},
	} {
		if err := c.q.allowed(c.uid, c.euid, c.gid, c.back); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Who is not root can't become it, and can't work for somebody else.
	if os.Geteuid() != 0 {
		c := fakeChild(t, "exit 0")
		c.Account.UID++
		if _, err := c.Data().Do(t.Context(), Request{Op: OpHold}); err == nil || !strings.Contains(err.Error(), "only root") {
			t.Error(err)
		}
	}
	if got := groupList(20, []string{"20", "12", "x", "12", "80"}, "linux"); !slices.Equal(got, []uint32{20, 12, 80}) {
		t.Error(got)
	}
	var many []string
	for i := range 40 {
		many = append(many, strconv.Itoa(i))
	}
	if got := groupList(20, many, "darwin"); len(got) != maxGroups || got[0] != 20 {
		t.Error(got)
	}
	if got := groupList(20, many, "linux"); len(got) != 40 {
		t.Error(got)
	}
}

// A server that is root's: only when nobody else can write on the way.
func TestChildOfRootNeedsASafeFolder(t *testing.T) {
	t.Parallel()
	c := fakeChild(t, "exit 0")
	dir := filepath.Join(filepath.Dir(c.Program), "data")
	os.Mkdir(dir, 0700)
	c.Account, c.Folder = Account{}, dir
	_, err := c.command(t.Context())
	if os.Geteuid() != 0 && (err == nil || !strings.Contains(err.Error(), "only root can work")) {
		t.Errorf("the folder is safe: %v", err)
	}
	os.Chmod(dir, 0777)
	if _, err := c.command(t.Context()); err == nil || !strings.Contains(err.Error(), "only root may be able to write") {
		t.Error(err)
	}
}

// Nobody else may be able to write to the program, and the child has no handle
// but its own three and nothing of our environment.
func TestChildGetsNothing(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	c := fakeChild(t, `{ for f in /dev/fd/*; do echo "fd ${f##*/}"; done; /usr/bin/env; pwd; } >`+out+`; echo '{"format":1}'`)
	t.Setenv("AGENTSMITH_TEST_SECRET", "asa_TESTTOKEN")
	// As if whoever started the round had left handles open.
	var open []int
	for range 3 {
		fd, err := unix.FcntlInt(1, unix.F_DUPFD, 200) // without close-on-exec, and no number that a shell uses
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, fd)
		defer syscall.Close(fd)
	}
	if _, err := c.Data().Do(t.Context(), Request{Op: OpHold}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil || !strings.Contains(string(data), "fd 0\n") {
		t.Fatalf("%q %v", data, err)
	}
	for _, fd := range open {
		if strings.Contains(string(data), fmt.Sprintf("fd %d\n", fd)) {
			t.Errorf("handle %d came along", fd)
		}
	}
	if s := string(data); strings.Contains(s, "TESTTOKEN") || strings.Contains(s, "HOME=") || !strings.Contains(s, "PATH=/usr/bin:/bin\n") || !strings.HasSuffix(s, "\n/\n") {
		t.Errorf("%q", s)
	}
	os.Chmod(c.Program, 0777)
	if _, err := c.Data().Do(t.Context(), Request{Op: OpHold}); err == nil || !strings.Contains(err.Error(), "not safe to run") {
		t.Error(err)
	}
}

// A new own copy is a new file. So a hard link that somebody made to the old
// one does not lead to it, and neither does a handle.
func TestOwnCopyIsANewFile(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	own := filepath.Join(w.folder, ownProgram)
	w.write(own, []byte("old"), 0600)
	link := filepath.Join(w.data, "link")
	if err := os.Link(own, link); err != nil {
		t.Fatal(err)
	}
	handle, err := os.OpenFile(own, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	w.addRelease(build{Version: newVersion})
	w.due()
	w.mustRound(Updated)
	os.WriteFile(link, []byte("planted"), 0600)
	handle.WriteAt([]byte("planted too"), 0)
	data, err := os.ReadFile(own)
	if err != nil || sumOf(data) != sumOf(w.releases[newVersion]["agentsmith-linux-amd64"]) {
		t.Errorf("%.60q %v", data, err)
	}
	if info, err := os.Stat(own); err != nil || info.Mode().Perm() != 0755 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		t.Errorf("%v %v", info.Mode(), err)
	}
}

// grow makes the database so large that a copy of it takes a while.
func (w *world) grow() {
	s := w.store()
	defer s.Close()
	w.exec(s, `CREATE TABLE big(x BLOB)`)
	w.exec(s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<96) INSERT INTO big SELECT randomblob(1<<20) FROM n`)
}

// stopAt ends a child while the file exists and is not yet whole.
func stopAt(t *testing.T, path string, do func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- do(ctx) }()
	for {
		select {
		case err := <-ended:
			t.Fatalf("it ended before it was stopped: %v", err)
		default:
		}
		if info, err := os.Stat(path); err == nil && info.Size() > 0 {
			cancel()
			if err := <-ended; err == nil {
				t.Fatal("it was quicker")
			}
			return
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// A child that is killed at its limit leaves half a file. It never has the name
// of a whole one, and the next try makes a whole one.
func TestChildKilledWhileItCopies(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.Stop(t.Context())
	w.grow()
	db := filepath.Join(w.data, databaseName)
	data := realChild(t, w.data).Data()
	do := func(op string, file FileID) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := data.Do(ctx, Request{Op: op, Round: testRound, File: file})
			return err
		}
	}
	work := filepath.Join(w.data, workName)
	whole := func(path string) {
		t.Helper()
		f, err := store.InspectForUpdate(t.Context(), path, store.UpdateInspect{Sound: true})
		if err != nil || f.Sound != "ok" || len(w.rowNames(path)) != w.rows {
			t.Errorf("%s: %+v %v", filepath.Base(path), f, err)
		}
	}
	saved := filepath.Join(work, copyName(testRound))
	stopAt(t, filepath.Join(work, partName(testRound)), do(OpCopy, FileID{}))
	if _, err := os.Stat(saved); err == nil {
		t.Error("half a copy has the name of a whole one")
	}
	if err := do(OpCopy, FileID{})(t.Context()); err != nil {
		t.Fatal(err)
	}
	whole(saved)

	stopAt(t, filepath.Join(work, restoreName(testRound)), do(OpReady, FileID{}))
	out, err := data.Do(t.Context(), Request{Op: OpReady, Round: testRound})
	if err != nil {
		t.Fatal(err)
	}
	whole(filepath.Join(work, restoreName(testRound)))

	stopAt(t, filepath.Join(work, "aside", "next-"+testRound, databaseName), do(OpAside, out.File))
	if out, err := data.Do(t.Context(), Request{Op: OpSaved, Round: testRound}); err != nil || out.Saved {
		t.Errorf("half a copy counts as saved: %+v %v", out, err)
	}
	if err := do(OpBack, out.File)(t.Context()); err == nil {
		t.Error("the database was replaced, and the newer one was not saved")
	}
	if err := do(OpAside, out.File)(t.Context()); err != nil {
		t.Fatal(err)
	}
	whole(filepath.Join(work, "aside", testRound, databaseName))
	if err := do(OpBack, out.File)(t.Context()); err != nil {
		t.Fatal(err)
	}
	whole(db)
	if err := do(OpTidy, FileID{})(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, pattern := range []string{"part-*", "restore-*", "aside/next-*"} {
		if left, _ := filepath.Glob(filepath.Join(work, pattern)); len(left) > 0 {
			t.Error("left behind:", left)
		}
	}
}

// roundToKill starts a real child that copies, and waits to be killed.
func roundToKill(arg string) {
	program, folder, _ := strings.Cut(arg, "|")
	c := Child{Program: program, Account: me(), Folder: folder, Trust: quickTrust()}
	_, err := c.Data().Do(context.Background(), Request{Op: OpCopy, Round: testRound})
	fmt.Println(err)
	os.Exit(0)
}

// No child works on when its round was killed.
func TestChildEndsWithItsRound(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.Stop(t.Context())
	w.grow()
	c := realChild(t, w.data)
	part := filepath.Join(w.data, workName, partName(testRound))
	parent := exec.Command(c.Program, "a round that is killed", c.Program+"|"+w.data)
	stopAt(t, part, func(ctx context.Context) error {
		if err := parent.Start(); err != nil {
			return err
		}
		stop := context.AfterFunc(ctx, func() { parent.Process.Kill() }) // SIGKILL
		defer stop()
		return parent.Wait()
	})
	// The next child gets the lock, so the first one has ended.
	if _, err := c.Data().Do(t.Context(), Request{Op: OpCopy, Round: testRound}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(part); err == nil {
		t.Error("the part is still there")
	}
}

func TestWaitsForAnEarlierChild(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	d, err := LocalData{Dir: w.data}.open(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := (LocalData{Dir: w.data}).Do(ctx, Request{Op: OpDropCopy, Round: testRound}); err == nil || !strings.Contains(err.Error(), "an earlier step still works") {
		t.Error(err)
	}
	time.AfterFunc(100*time.Millisecond, d.close)
	if _, err := (LocalData{Dir: w.data}).Do(t.Context(), Request{Op: OpDropCopy, Round: testRound}); err != nil {
		t.Error(err)
	}
	lock := filepath.Join(w.data, workName, "lock")
	os.Remove(lock)
	os.Symlink("/dev/null", lock)
	if _, err := (LocalData{Dir: w.data}).Do(t.Context(), Request{Op: OpDropCopy, Round: testRound}); err == nil {
		t.Error("a link was followed")
	}
}

func TestLookupAccount(t *testing.T) {
	t.Parallel()
	a, err := LookupAccount("root")
	if err != nil || a.UID != 0 || len(a.Groups) == 0 || a.Groups[0] != a.GID || runtime.GOOS == "darwin" && len(a.Groups) > maxGroups {
		t.Errorf("%+v %v", a, err)
	}
	if _, err := LookupAccount("no-such-account-here"); err == nil {
		t.Error("no error")
	}
}
