//go:build !windows

package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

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
