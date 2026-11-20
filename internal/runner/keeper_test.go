package runner

import (
	"context"
	"github.com/agent-grid/agentsmith/internal/agent/config"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestKeeperRateLimit(t *testing.T) {
	home, root := keeperFixture(t)
	observed := Local{Root: ManagedRoot(home, "build-2-abcd")}
	managed := Local{Root: root, RunnerState: api.RunnerState{Managed: true}}
	keeper := NewKeeper()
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
	keeper := NewKeeper()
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
	keeper := NewKeeper()
	keeper.start = func(string) error {
		t.Fatal("started a removing runner from a stale snapshot")
		return nil
	}
	keeper.list = emptyProcessList
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
}

func keeperFixture(t *testing.T) (home, root string) {
	t.Helper()
	home = filepath.Join(t.TempDir(), "agent home")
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
	keeper := NewKeeper()
	keeper.list = func(context.Context) ([]Process, error) {
		return []Process{{PID: 11, Root: ManagedRoot(filepath.Join(link, filepath.Base(home)), filepath.Base(root))}}, nil
	}
	keeper.start = func(string) error {
		t.Fatal("keeper bypassed an existing listener via a path alias")
		return nil
	}
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
}
