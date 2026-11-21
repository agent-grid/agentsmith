package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestKeeperRateLimit(t *testing.T) {
	home, root := keeperFixture(t)
	observed := Local{Root: ManagedRoot(home, "build-2-abcd")}
	managed := Local{Root: root, RunnerState: api.RunnerState{Managed: true}}
	keeper := testKeeper()
	epoch := time.Unix(0, 0)
	now := epoch
	keeper.now = func() time.Time { return now }
	keeper.list = emptyProcessList
	count := 0
	keeper.start = func(path string) error {
		if path != root {
			t.Fatal("keeper attempted to start an observed runner")
		}
		count++
		return nil
	}
	for _, tc := range []struct {
		offset   time.Duration
		listener bool
		count    int
		failing  bool
	}{
		{0, true, 0, false},
		{time.Second, false, 1, false},
		{2 * time.Second, false, 2, false},
		{3 * time.Second, false, 3, false},
		{4 * time.Second, false, 4, false},
		{5 * time.Second, false, 5, false},
		{6 * time.Second, false, 5, true},
		{time.Hour, false, 5, true},
		{time.Hour + time.Second, false, 5, true},
	} {
		now = epoch.Add(tc.offset)
		managed.Listener = tc.listener
		roots := []Local{managed, observed}
		keeper.Reconcile(t.Context(), home, roots)
		if count != tc.count || roots[0].Failing != tc.failing {
			t.Fatalf("at %s: starts=%d failing=%t, want %d/%t", tc.offset, count, roots[0].Failing, tc.count, tc.failing)
		}
	}

	remove := removal{
		list: emptyProcessList,
		stop: func(context.Context, string) error {
			cfg, err := config.Load(home)
			if err != nil || cfg.Managed[0].State != config.Removing {
				t.Fatal("failing runner was not marked removing before stop")
			}
			return nil
		},
	}
	if err := remove.run(t.Context(), home, filepath.Base(root), "", false, io.Discard); err != nil {
		t.Fatal(err)
	}

}

func TestKeeperWaitsForRecordedWrapper(t *testing.T) {
	home, root := keeperFixture(t)
	keeper := testKeeper()
	keeper.list = emptyProcessList
	keeper.alive = func(context.Context, string) (bool, error) { return true, nil }
	keeper.start = func(string) error {
		t.Fatal("launched a second wrapper while the first was alive")
		return nil
	}
	roots := []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}}
	keeper.Reconcile(t.Context(), home, roots)
	if roots[0].Listener || roots[0].Failing {
		t.Fatal("wrapper liveness changed listener or failing status")
	}
}

func TestKeeperSkipsRemovingRunner(t *testing.T) {
	home, root := keeperFixture(t)
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.Managed[0].State = config.Removing
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	keeper := testKeeper()
	keeper.start = func(string) error {
		t.Fatal("started a removing runner from a stale snapshot")
		return nil
	}
	keeper.list = emptyProcessList
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
}

// trustedTempDir returns a fresh 0700 directory whose whole path passes the
// agent's trust check, so the real starter accepts runners under it. Go's
// default temp dir is fine on macOS (/var/folders/…) but is the sticky,
// world-writable /tmp on Ubuntu, which the check rightly refuses; then a
// private directory under the user's cache or home directory is used.
func trustedTempDir(t *testing.T) string {
	t.Helper()
	if dir := t.TempDir(); config.SystemTrust().CheckPath(dir) == nil {
		return dir
	}
	var bases []string
	if cache, err := os.UserCacheDir(); err == nil {
		bases = append(bases, cache)
	}
	if home, err := os.UserHomeDir(); err == nil {
		bases = append(bases, home)
	}
	for _, base := range bases {
		if config.SystemTrust().CheckPath(base) != nil {
			continue
		}
		parent, err := os.MkdirTemp(base, "agentsmith-test-*")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(parent) })
		dir := filepath.Join(parent, "t")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := config.SystemTrust().CheckPath(dir); err != nil {
			t.Fatalf("private test directory is not trusted: %v", err)
		}
		return dir
	}
	t.Fatal("no temp, cache or home directory passes the agent trust check")
	return ""
}

func keeperFixture(t *testing.T) (home, root string) {
	t.Helper()
	home = filepath.Join(trustedTempDir(t), "agent home")
	name := "build-1-abcd"
	root = ManagedRoot(home, name)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.Managed = []config.Managed{{Name: name}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return home, root
}

func emptyProcessList(context.Context) ([]Process, error) { return nil, nil }

// testKeeper runs as a non-root service account whose state is trusted, so
// keeper tests behave the same under root and with a sticky /tmp.
func testKeeper() *Keeper {
	keeper := NewKeeper()
	keeper.euid = func() int { return 501 }
	keeper.trust = func(string) error { return nil }
	return keeper
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &logs
}

func TestRootKeeperIsObserveOnly(t *testing.T) {
	home, root := keeperFixture(t)
	logs := captureLog(t)
	keeper := testKeeper()
	keeper.euid = func() int { return 0 }
	keeper.list = emptyProcessList
	keeper.start = func(string) error {
		t.Fatal("a root agent started a managed runner")
		return nil
	}
	for range 3 {
		roots := []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}}
		keeper.Reconcile(t.Context(), home, roots)
		if roots[0].Failing || !roots[0].Managed {
			t.Fatal("observe-only changed the reported runner state")
		}
	}
	if n := strings.Count(logs.String(), "agent runs as root"); n != 1 {
		t.Fatalf("root warning logged %d times, want once", n)
	}
	if strings.Count(logs.String(), "\n") != 1 {
		t.Fatal("root warning is not one line")
	}
}

func TestKeeperRefusesUntrustedRunnerRoot(t *testing.T) {
	home, root := keeperFixture(t)
	logs := captureLog(t)
	keeper := testKeeper()
	keeper.list = emptyProcessList
	var checked []string
	refuse := true
	keeper.trust = func(path string) error {
		checked = append(checked, path)
		if refuse {
			return errors.New(filepath.Dir(path) + " is writable by group or others")
		}
		return nil
	}
	started := 0
	keeper.start = func(string) error { started++; return nil }
	for range 2 {
		roots := []Local{{Root: root, RunnerState: api.RunnerState{Managed: true, RootHash: "abc123"}}}
		keeper.Reconcile(t.Context(), home, roots)
		if !roots[0].Failing {
			t.Fatal("an untrusted managed runner was not reported failing")
		}
	}
	if started != 0 {
		t.Fatal("keeper started a runner from an untrusted root")
	}
	if len(checked) != 2 || checked[0] != root {
		t.Fatalf("trust checked %q, want the managed root each tick", checked)
	}
	if n := strings.Count(logs.String(), "managed runner abc123 not started"); n != 1 {
		t.Fatalf("refusal logged %d times, want once", n)
	}
	lockFile := filepath.Join(home, "runners", "."+filepath.Base(root)+".lock")
	if _, err := os.Lstat(lockFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("keeper created its runner lock before validating the root: %v", err)
	}

	refuse = false
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
	if started != 1 {
		t.Fatal("keeper did not resume once the root was trusted")
	}
}

func TestStartRunnerRefusesForeignScript(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing a file's owner needs root")
	}
	_, root := keeperFixture(t)
	script := filepath.Join(root, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(script, 502, 502); err != nil {
		t.Fatal(err)
	}
	if err := startRunner(root); err == nil || !strings.Contains(err.Error(), "owned by uid 502") {
		t.Fatalf("started a run.sh owned by another account: %v", err)
	}
}

func TestDetachedFixtureWrapperIsRecordedAndVerified(t *testing.T) {
	_, root := keeperFixture(t)
	script := filepath.Join(root, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n: > private-file\n/bin/sleep 1\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(root, "inherited-mode")
	if err := os.WriteFile(probe, nil, 0666); err != nil {
		t.Fatal(err)
	}
	mode, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	if err := startRunner(root); err != nil {
		t.Fatal(err)
	}
	record, err := readWrapper(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		timeout, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if gone, err := waitForGroup(timeout, record.PID, 2*time.Second); err != nil || !gone {
			t.Error("temporary fixture wrapper did not exit naturally")
		}
	})
	alive, err := wrapperAlive(t.Context(), root)
	if err != nil || !alive {
		t.Fatalf("temporary wrapper could not be verified: alive=%t, error=%v", alive, err)
	}
	protected := filepath.Join(root, "private-file")
	waitForFixtureFile(t, protected)
	info, err := os.Stat(protected)
	if err != nil || info.Mode().Perm() != mode.Mode().Perm() {
		t.Fatal("detached runner did not preserve the inherited umask")
	}
	record.Start++
	verified, err := verifyWrapper(t.Context(), root, record)
	if err != nil || verified {
		t.Fatal("a stale PID record was accepted")
	}
}

func TestKeeperFindsListenerByPhysicalRootUnderLock(t *testing.T) {
	home, root := keeperFixture(t)
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(home), link); err != nil {
		t.Fatal(err)
	}
	keeper := testKeeper()
	keeper.list = func(context.Context) ([]Process, error) {
		return []Process{{PID: 11, Root: ManagedRoot(filepath.Join(link, filepath.Base(home)), filepath.Base(root))}}, nil
	}
	keeper.start = func(string) error {
		t.Fatal("keeper bypassed an existing listener via a path alias")
		return nil
	}
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
}
