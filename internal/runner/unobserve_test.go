package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/cliutil"
)

func TestUnobserveRemoval(t *testing.T) {
	for _, form := range []string{"exact", "clean", "relative", "symlink", "case"} {
		t.Run(form, func(t *testing.T) {
			f := newAdminFixture(t)
			root := f.root
			switch form {
			case "clean":
				root += string(filepath.Separator) + "."
			case "relative":
				cwd, _ := os.Getwd()
				var err error
				root, err = filepath.Rel(cwd, root)
				if err != nil {
					t.Skip("relative path crosses volumes")
				}
			case "symlink":
				root = filepath.Join(filepath.Dir(f.root), "alias")
				if err := os.Symlink(f.root, root); err != nil {
					t.Skip("symlink unavailable")
				}
			case "case":
				if runtime.GOOS != "windows" {
					t.Skip("Windows case folding")
				}
				root = strings.ToUpper(root)
			}
			entry := config.Observed{Root: f.root, Name: "build-1", ID: 1234}
			if err := config.Update(f.home, func(c *config.Config) error {
				c.Observe = append(c.Observe, entry)
				c.Managed = []config.Managed{{Name: "build-2-abcd", Repo: "acme/web"}}
				c.DisplayName = "build-1"
				c.Drain = json.RawMessage(`{"desired":"drain"}`)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before, _ := config.Load(f.home)
			info, _ := os.Stat(filepath.Join(f.home, "agent.json"))
			testUnobserveCLIAction(t, f, root)
			after, err := config.Load(f.home)
			before.Observe = before.Observe[:1]
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("other state changed: %v", err)
			}
			next, _ := os.Stat(filepath.Join(f.home, "agent.json"))
			if (runtime.GOOS != "windows" && next.Mode().Perm() != 0600) || !sameOwner(info, next) {
				t.Fatal("mode or owner changed")
			}
			if _, err := os.Stat(f.root); err != nil {
				t.Fatal("runner directory changed")
			}
		})
	}
}

func TestUnobserveRefusals(t *testing.T) {
	f := newAdminFixture(t)
	managed := ManagedRoot(f.home, "build-2-abcd")
	if err := config.Update(f.home, func(c *config.Config) error {
		c.Managed = []config.Managed{{Name: "build-2-abcd"}}
		c.Observe = append(c.Observe, config.Observed{Root: managed, Name: "overlap"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := f.agentJSON(t)
	for _, tc := range []struct {
		root string
		want error
		code int
	}{
		{f.root, errObserveMissing, 1},
		{managed, errObserveManaged, 1},
		{"relative", nil, 2},
		{f.root + string(filepath.Separator) + "..", nil, 2},
	} {
		_, err := applyUnobserve(f.home, tc.root)
		if err == nil || cliutil.Code(err) != tc.code || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Fatalf("refusal = %v", err)
		}
		if !bytes.Equal(before, f.agentJSON(t)) {
			t.Fatal("refusal changed state")
		}
	}
}

func TestAdminUnobserve(t *testing.T) {
	f := newAdminFixture(t)
	seed := filepath.Dir(f.root)
	request := func(root string) string {
		b, _ := json.Marshal(adminRequest{Op: adminUnobserve, Root: root})
		return string(b) + "\n"
	}
	managed := ManagedRoot(f.home, "build-2-abcd")
	if err := config.Update(f.home, func(c *config.Config) error { c.Managed = []config.Managed{{Name: "build-2-abcd"}}; return nil }); err != nil {
		t.Fatal(err)
	}
	before := f.agentJSON(t)
	for _, tc := range []struct {
		request string
		want    string
		code    int
	}{
		{request("relative"), "runner ROOT must be an absolute, clean path", 2},
		{request(f.root), errObserveMissing.Error(), 1},
		{request(managed), errObserveManaged.Error(), 1},
		{"{\"op\":\"unobserve\"}\n", "invalid request", 1},
		{adminRequestLine(adminRequest{Op: adminUnobserve, Root: seed, Observe: &config.Observed{}}), "invalid request", 1},
		{adminRequestLine(adminRequest{Op: adminObserve, Root: seed, Observe: &config.Observed{Root: f.root, Name: "build-1"}}), "invalid request", 1},
		{adminRequestLine(adminRequest{Op: adminList, Root: seed}), "invalid request", 1},
	} {
		reply := f.serveDispatch(t, tc.request)
		if reply.OK || reply.Error != tc.want || reply.Usage != (tc.code == 2) {
			t.Fatalf("reply = %+v; want %s exit %d", reply, tc.want, tc.code)
		}

		if !bytes.Equal(before, f.agentJSON(t)) {
			t.Fatal("refusal changed state")
		}
	}
	client, server := net.Pipe()
	client.SetDeadline(time.Now().Add(2 * time.Second))
	server.SetDeadline(time.Now().Add(2 * time.Second))
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		done <- serveAdmin(server, f.home, adminWriterFunc(func() (string, error) { return "user/logon", nil }), func(context.Context) (runnerList, error) { return runnerList{}, nil }, func(format string, args ...any) {})
	}()
	reply, err := exchangeAdmin(client, adminRequest{Op: adminUnobserve, Root: seed})
	client.Close()
	if err != nil || !reply.OK || reply.Removed == nil || reply.Removed.Name != "seed" || reply.Removed.ID != 0 {
		t.Fatalf("exchange = %+v, %v", reply, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(f.home)
	if err != nil || len(cfg.Observe) != 0 {
		t.Fatal("entry remains")
	}
	// Re-add and remove through the log-capturing fixture.
	if err := applyObserve(f.home, config.Observed{Root: seed, Name: "build-1", ID: 1234}); err != nil {
		t.Fatal(err)
	}
	if reply := f.serveDispatch(t, request(seed)); !reply.OK {
		t.Fatal(reply.Error)
	}
	if got := f.logs[len(f.logs)-1]; got != `observe entry removed: name "build-1" id 1234` {
		t.Fatalf("log = %q", got)
	}
}

func TestUnobserveCLI(t *testing.T) {
	if unobserveNotice != "removing the entry makes AgentSmith stop treating that folder as an observed runner and can reopen managed admission; remove the runner's folder first and keep the entry while the folder exists" {
		t.Fatal("folder-first notice changed")
	}
	f := newAdminFixture(t)
	for _, args := range [][]string{nil, {"--bad"}, {f.root, "extra"}} {
		if err := unobserve(f.home, args); cliutil.Code(err) != cliutil.Usage {
			t.Fatalf("invalid arguments: %v", err)
		}
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	err = unobserve(f.home, []string{"--help"})
	os.Stdout = old
	w.Close()
	out, _ := io.ReadAll(r)
	r.Close()
	if !errors.Is(err, flag.ErrHelp) || !strings.Contains(string(out), unobserveNotice) {
		t.Fatalf("help = %q, %v", out, err)
	}
}

func TestAdminUnobserveWriteFailure(t *testing.T) {
	f := newAdminFixture(t)
	// Invalid state cannot be replaced, and its path never reaches the reply.
	if err := os.WriteFile(filepath.Join(f.home, "agent.json"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(adminRequest{Op: adminUnobserve, Root: f.root})
	reply := f.serveDispatch(t, string(b)+"\n")
	if reply.OK || reply.Usage || reply.Error != "the agent could not write agent.json; see the agent log" {
		t.Fatalf("reply = %+v", reply)
	}
	if string(f.agentJSON(t)) != "invalid" {
		t.Fatal("failed update changed state")
	}
}

func adminRequestLine(req adminRequest) string { b, _ := json.Marshal(req); return string(b) + "\n" }

// Holding the config lock makes the output order observable without a timing race.
func testUnobserveCLIAction(t *testing.T, f *adminFixture, root string) {
	t.Helper()
	lock, err := config.Lock(f.home, "config", false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	var logs bytes.Buffer
	oldLog, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	defer func() { log.SetOutput(oldLog); log.SetFlags(oldFlags) }()
	before := f.agentJSON(t)
	done := make(chan error, 1)
	go func() { defer close(done); done <- unobserve(f.home, []string{root}) }()
	defer func() { lock.Close(); <-done }() // also when a check stops the test
	line := make(chan string, 1)
	go func() { text, _ := bufio.NewReader(r).ReadString('\n'); line <- text }()
	select {
	case text := <-line:
		if text != unobserveNotice+"\n" {
			t.Errorf("notice = %q", text)
		}
		if !bytes.Equal(before, f.agentJSON(t)) {
			t.Error("removal preceded warning")
		}
	case <-time.After(3 * time.Second):
		t.Error("warning was not printed before locked update")
	}
	lock.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if logs.String() != "observe entry removed: name \"build-1\" id 1234\n" {
		t.Fatalf("log = %q", logs.String())
	}
	if err := unobserve(f.home, []string{root}); cliutil.Code(err) != 1 || !errors.Is(err, errObserveMissing) {
		t.Fatalf("repeat exit: %v", err)
	}
}

type failedAdminReply struct{ io.Reader }

func (failedAdminReply) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestAdminUnobserveLostReply(t *testing.T) {
	f := newAdminFixture(t)
	root := filepath.Dir(f.root)
	request := adminRequestLine(adminRequest{Op: adminUnobserve, Root: root})
	if err := dispatchAdmin(failedAdminReply{strings.NewReader(request)}, f.home, adminRequest{Op: adminUnobserve, Root: root}, nil, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(f.home)
	if err != nil || len(cfg.Observe) != 0 {
		t.Fatal("lost reply rolled back removal")
	}
	reply := f.serveDispatch(t, request)
	if reply.OK || reply.Usage || reply.Error != errObserveMissing.Error() {
		t.Fatalf("retry = %+v", reply)
	}
}

func TestUnobserveAmbiguousRoots(t *testing.T) {
	f := newAdminFixture(t)
	aliases := []string{filepath.Join(filepath.Dir(f.root), "alias-1"), filepath.Join(filepath.Dir(f.root), "alias-2")}
	for _, alias := range aliases {
		if err := os.Symlink(f.root, alias); err != nil {
			t.Skip("symlink unavailable")
		}
	}
	if err := config.Update(f.home, func(c *config.Config) error {
		c.Observe = []config.Observed{{Root: aliases[0], Name: "first"}, {Root: aliases[1], Name: "second"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := f.agentJSON(t)
	if _, err := applyUnobserve(f.home, f.root); !errors.Is(err, errObserveAmbiguous) {
		t.Fatalf("ambiguous = %v", err)
	}
	if !bytes.Equal(before, f.agentJSON(t)) {
		t.Fatal("ambiguous request changed state")
	}
	removed, err := applyUnobserve(f.home, aliases[1])
	if err != nil || removed.Name != "second" {
		t.Fatalf("exact = %+v, %v", removed, err)
	}
	cfg, err := config.Load(f.home)
	if err != nil || len(cfg.Observe) != 1 || cfg.Observe[0].Name != "first" {
		t.Fatal("wrong entry removed")
	}
}
