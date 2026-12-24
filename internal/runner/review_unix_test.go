//go:build !windows

package runner

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStopWrapperSignalsOnlyVerifiedGroup(t *testing.T) {
	for _, tc := range []struct {
		name, onInterrupt string
		stale, killed     bool
	}{
		{"SIGINT suffices", "exit 0", false, false},
		{"escalates to SIGKILL", ":", false, true},
		{"stale identity is refused", ":", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			script := fixtureScript(t, root, "run.sh", "trap ': > interrupted; "+tc.onInterrupt+"' INT\n: > ready\nwhile :; do :; done")
			cmd := exec.Command(script)
			cmd.Dir = root
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait() }()
			t.Cleanup(func() {
				select {
				case <-waited:
				default:
					if info, err := kernelProcess(cmd.Process.Pid); err == nil && info.group == cmd.Process.Pid {
						_ = killStartedGroup(cmd)
					}
					select {
					case <-waited:
					case <-time.After(3 * time.Second):
						t.Error("fixture group did not exit")
					}
				}
			})
			waitForFixtureFile(t, filepath.Join(root, "ready"))
			record, err := os.CreateTemp(root, "pid-*")
			if err != nil {
				t.Fatal(err)
			}
			defer record.Close()
			path := filepath.Join(root, pidFile)
			if err := saveWrapperPID(cmd, record, path); err != nil {
				t.Fatal(err)
			}
			if tc.stale {
				identity, err := readWrapper(root)
				if err != nil {
					t.Fatal(err)
				}
				data := fmt.Sprintf(`{"pid":%d,"start":%d}`, identity.PID, identity.Start+1)
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// A wrapper that should stop on SIGINT gets ample time on a busy
			// machine; only the one that ignores it must run into the kill.
			grace := 10 * time.Second
			if tc.killed {
				grace = 500 * time.Millisecond
			}
			err = stopWrapperAfter(t.Context(), root, grace)
			_, interruptedErr := os.Stat(filepath.Join(root, "interrupted"))
			if tc.stale {
				if err == nil || !strings.Contains(err.Error(), "unverified") || !errors.Is(interruptedErr, os.ErrNotExist) {
					t.Fatal("stale group was not refused before sending a signal")
				}
				return
			}
			if err != nil || interruptedErr != nil {
				t.Fatalf("SIGINT did not stop or reach the fixture wrapper: %v", err)
			}
			select {
			case waitErr := <-waited:
				waited <- waitErr
				var exit *exec.ExitError
				if tc.killed {
					if !errors.As(waitErr, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
						t.Fatalf("wrapper did not exit by SIGKILL: %v", waitErr)
					}
				} else if waitErr != nil {
					t.Fatalf("wrapper did not exit gracefully: %v", waitErr)
				}
			case <-time.After(time.Second):
				t.Fatal("stop returned before reaping fixture group")
			}
		})
	}
}

func TestWrapperPIDWriteRollbackKillsChildren(t *testing.T) {
	root := t.TempDir()
	script := fixtureScript(t, root, "run.sh", sleepingChild)
	cmd := exec.Command(script)
	cmd.Dir = root
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer killStartedGroup(cmd)
	pid := childPID(t, root)
	record, err := os.CreateTemp(root, "pid-*")
	if err != nil {
		t.Fatal(err)
	}
	defer record.Close()
	if err := saveWrapperPID(cmd, record, root); err == nil {
		t.Fatal("publishing PID over a directory succeeded")
	}
	assertProcessExited(t, pid)
}
