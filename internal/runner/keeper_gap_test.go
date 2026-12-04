//go:build !windows

package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// writeFixtureWrapper writes a run.sh that stays alive as a shell (not exec'd
// into its child), like the runner's own wrapper.
func writeFixtureWrapper(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "run.sh"), []byte("#!/bin/sh\n/bin/sleep 20\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
}

func setPublishHook(t *testing.T, hook func(*exec.Cmd) error) {
	t.Helper()
	publishHook = hook
	t.Cleanup(func() { publishHook = nil })
}

func killGroupOnCleanup(t *testing.T, pid *int) {
	t.Helper()
	t.Cleanup(func() {
		if *pid > 1 {
			_ = syscall.Kill(-*pid, syscall.SIGKILL)
		}
	})
}

// The keeper gap of finding 3: the agent is stopped after cmd.Start and before
// agentsmith.pid is published. The next keeper must see the running wrapper by
// its command line and start no second one.
func TestKeeperRecoversUnpublishedWrapper(t *testing.T) {
	home, root := keeperFixture(t)
	writeFixtureWrapper(t, root)
	pid := 0
	killGroupOnCleanup(t, &pid)
	errStopped := errors.New("agent stopped before publishing")
	setPublishHook(t, func(cmd *exec.Cmd) error {
		pid = cmd.Process.Pid
		return errStopped
	})
	if err := startRunner(root); !errors.Is(err, errStopped) {
		t.Fatalf("fixture start: %v", err)
	}
	publishHook = nil
	if _, err := os.Lstat(filepath.Join(root, pidFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the stopped start published a pid record")
	}
	waitForWrapperInPS(t, root, true)

	starts := 0
	keeper := NewKeeper() // real ps for listeners and for wrappers
	keeper.start = func(string) error {
		starts++
		return nil
	}
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
	if starts != 0 {
		t.Fatal("keeper started a second wrapper beside an unpublished one")
	}

	// Control: once that wrapper is gone, the same keeper starts one.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	waitForWrapperInPS(t, root, false)
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
	if starts != 1 {
		t.Fatalf("keeper did not restart a dead wrapper: starts=%d", starts)
	}
}

// A graceful stop (SIGTERM cancels the agent's context) that arrives while a
// keeper pass is starting a wrapper still lets the pass publish the record.
func TestKeeperFinishesPublicationOnStop(t *testing.T) {
	home, root := keeperFixture(t)
	writeFixtureWrapper(t, root)
	pid := 0
	killGroupOnCleanup(t, &pid)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	setPublishHook(t, func(cmd *exec.Cmd) error {
		pid = cmd.Process.Pid
		cancel() // the stop lands between cmd.Start and the pid record
		return nil
	})
	keeper := NewKeeper()
	keeper.list = emptyProcessList
	keeper.Reconcile(ctx, home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
	if ctx.Err() == nil || pid == 0 {
		t.Fatal("the fixture stop did not happen inside the start")
	}
	record, err := readWrapper(root)
	if err != nil || record.PID != pid {
		t.Fatalf("pid record not published after the stop: %+v %v", record, err)
	}
	alive, err := wrapperAlive(t.Context(), root)
	if err != nil || !alive {
		t.Fatalf("published wrapper is not recognised: alive=%t err=%v", alive, err)
	}
}

func TestWrapperInProcessListMatchesOnlyThisRoot(t *testing.T) {
	_, root := keeperFixture(t)
	other := filepath.Join(filepath.Dir(root), "build-2-abcd")
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	writeFixtureWrapper(t, other)
	pid := 0
	killGroupOnCleanup(t, &pid)
	setPublishHook(t, func(cmd *exec.Cmd) error {
		pid = cmd.Process.Pid
		return errors.New("stop")
	})
	_ = startRunner(other)
	waitForWrapperInPS(t, other, true)
	if found, err := wrapperInProcessList(t.Context(), root); err != nil || found {
		t.Fatalf("a sibling runner's wrapper counted for this root: %t %v", found, err)
	}
}

func waitForWrapperInPS(t *testing.T, root string, want bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		found, err := wrapperInProcessList(t.Context(), root)
		if err != nil {
			t.Fatal(err)
		}
		if found == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("wrapper in ps = %t, want %t", found, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
