package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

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
					t.Fatal(err)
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
			// CLI normalization is shared with observe; agent validation requires clean absolute roots.
			root, err := filepath.Abs(root)
			if err != nil {
				t.Fatal(err)
			}
			removed, err := applyUnobserve(f.home, root)
			if err != nil || removed != entry {
				t.Fatalf("removed = %+v, %v", removed, err)
			}
			after, err := config.Load(f.home)
			before.Observe = before.Observe[:1]
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("other state changed: %v", err)
			}
			next, _ := os.Stat(filepath.Join(f.home, "agent.json"))
			if next.Mode().Perm() != 0600 || !sameOwner(info, next) {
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
	before := f.agentJSON(t)
	for _, tc := range []struct {
		request string
		admin   bool
	}{
		{request(seed), false},
		{request("relative"), true},
		{request(f.root), true},
		{"{\"op\":\"unobserve\"}\n", true},
		{"{\"op\":\"unobserve\",\"root\":\"x\",\"observe\":{}}\n", true},
	} {
		if reply := f.serve(t, tc.request, tc.admin); reply.OK {
			t.Fatal("invalid request accepted")
		}
		if !bytes.Equal(before, f.agentJSON(t)) {
			t.Fatal("refusal changed state")
		}
	}
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		done <- serveAdmin(server, f.home, func() (bool, error) { return true, nil }, func(context.Context) (runnerList, error) { return runnerList{}, nil }, func(format string, args ...any) {})
	}()
	reply, err := exchangeAdmin(client, adminRequest{Op: adminUnobserve, Root: seed})
	client.Close()
	if err != nil || !reply.OK {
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
	if reply := f.serve(t, request(seed), true); !reply.OK {
		t.Fatal(reply.Error)
	}
	if got := f.logs[len(f.logs)-1]; got != `observe entry removed: name "build-1" id 1234` {
		t.Fatalf("log = %q", got)
	}
}

func TestUnobserveCLI(t *testing.T) {
	f := newAdminFixture(t)
	for _, args := range [][]string{nil, {"--bad"}, {f.root, "extra"}} {
		if err := unobserve(f.home, args); cliutil.Code(err) != cliutil.Usage {
			t.Fatalf("invalid arguments: %v", err)
		}
	}
	if err := unobserve(f.home, []string{"--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatal(err)
	}
}

func TestAdminUnobserveWriteFailure(t *testing.T) {
	f := newAdminFixture(t)
	// Invalid state cannot be replaced, and its path never reaches the reply.
	if err := os.WriteFile(filepath.Join(f.home, "agent.json"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(adminRequest{Op: adminUnobserve, Root: f.root})
	reply := f.serve(t, string(b)+"\n", true)
	if reply.OK || reply.Usage || reply.Error != "the agent could not write agent.json; see the agent log" {
		t.Fatalf("reply = %+v", reply)
	}
	if string(f.agentJSON(t)) != "invalid" {
		t.Fatal("failed update changed state")
	}
}
