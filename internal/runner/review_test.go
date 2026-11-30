package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
)

func TestRejectUnsafeLabels(t *testing.T) {
	for _, label := range []string{"-help", "two words", "qa\tci", "qa\u00a0ci", "qa,ci", "ci.fast", "_test", "Overflow-CI",
		"release-mac", "signer", "deploy-1", "publish", "self-hosted", "linux", "ARM64", "macos", "x64"} {
		spec := api.RunnerSpec{Repo: "acme/web", Labels: []string{label}}
		if err := validateLabels(spec); err == nil {
			t.Errorf("provisioning accepted label %q", label)
		}
		if !strings.Contains(label, ",") {
			if err := Main([]string{"add", "--repo", "acme/web", "--labels", label}); err == nil || !strings.Contains(err.Error(), "label") {
				t.Errorf("CLI accepted label %q: %v", label, err)
			}
		}
	}
	if err := validateLabels(api.RunnerSpec{Labels: []string{"overflow-ci", "spare-ci"}}); err == nil {
		t.Error("accepted two extra labels")
	}
	if err := validateLabels(api.RunnerSpec{NoDefaultLabels: true, Labels: []string{"as-gpu"}}); err == nil {
		t.Error("accepted --no-default-labels")
	}
	labels := splitLabels(" as-gpu, overflow-ci, agentsmith ")
	if strings.Join(labels, ",") != "as-gpu,overflow-ci,agentsmith" {
		t.Fatal("CLI did not trim each label")
	}
	if err := validateLabels(api.RunnerSpec{Labels: labels}); err != nil {
		t.Fatal(err)
	}
}

func TestInstallCleansFailedConfigurations(t *testing.T) {
	for _, tc := range []struct {
		name, script, message string
		ok                    bool
	}{
		{"configured", ": > .runner", "", true},
		{"exit zero without settings", "exit 0", "did not create", false},
		{"nonzero exit", "exit 1", "config.sh failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "agent")
			runners := filepath.Join(home, "runners")
			if err := config.MakePrivateDirs(runners); err != nil {
				t.Fatal(err)
			}
			archive, _ := makeArchive(t, []archiveEntry{{tar.TypeReg, "config.sh", "#!/bin/sh\n" + tc.script + "\n", 0700}})
			var out bytes.Buffer
			_, err := installRunner(t.Context(), home, archive, "1.2.3", api.RunnerSpec{Repo: "acme/web"}, "linux-x64-1", "TEST_REGISTRATION_TOKEN", &out)
			entries, readErr := os.ReadDir(runners)
			if readErr != nil {
				t.Fatal(readErr)
			}
			cfg, cfgErr := config.Load(home)
			if tc.ok {
				if err != nil || len(entries) != 1 || cfgErr != nil || len(cfg.Managed) != 1 {
					t.Fatal("successful install did not publish a managed entry")
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.message) || len(entries) != 0 || !errors.Is(cfgErr, os.ErrNotExist) {
				t.Fatalf("failed installation left directory or config state: %v", err)
			}
			if tc.name == "nonzero exit" {
				name, _, _ := strings.Cut(strings.TrimPrefix(err.Error(), "configure "), ":")
				want := fmt.Sprintf("Runner %q may be registered on GitHub. Remove it in acme/web → Settings → Actions → Runners.", name)
				if !managedName.MatchString(name) || !strings.Contains(out.String(), want) {
					t.Fatal("nonzero configure exit without settings omitted the named GitHub cleanup hint")
				}
			}
		})
	}
}

func TestInstallPreservesRecoverableRunnerDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		saveFailure  bool
	}{
		{"configure failed after writing settings", ": > .runner; exit 1", false},
		{"local save failed after configure", ": > .runner", true},
		{"missing dependencies", "printf '%s\n' ./bin/installdependencies.sh; exit 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dependencies := tc.name == "missing dependencies"
			if dependencies && runtime.GOOS != "linux" {
				t.Skip("dependency hint is Linux-only")
			}
			home := filepath.Join(t.TempDir(), "agent")
			runners := filepath.Join(home, "runners")
			if err := config.MakePrivateDirs(runners); err != nil {
				t.Fatal(err)
			}
			if tc.saveFailure {
				if err := os.Mkdir(filepath.Join(home, ".config.lock"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			archive, _ := makeArchive(t, []archiveEntry{{tar.TypeReg, "config.sh", "#!/bin/sh\n" + tc.script + "\n", 0700}})
			var out bytes.Buffer
			if _, err := installRunner(t.Context(), home, archive, "1.2.3", api.RunnerSpec{Repo: "acme/web"}, "linux-x64-1", "TEST_REGISTRATION_TOKEN", &out); err == nil {
				t.Fatal("fixture install should fail")
			}
			entries, err := os.ReadDir(runners)
			if err != nil || len(entries) != 1 {
				t.Fatal("recoverable runner directory was removed")
			}
			name := entries[0].Name()
			root := filepath.Join(runners, name)
			if dependencies {
				if !strings.Contains(out.String(), strconv.Quote(root)) || !strings.Contains(out.String(), "sudo ./bin/installdependencies.sh") {
					t.Fatal("dependency hint does not point to the retained directory")
				}
			} else {
				if _, err := os.Stat(filepath.Join(root, ".runner")); err != nil {
					t.Fatal("runner settings were removed")
				}
				if !strings.Contains(out.String(), strconv.Quote(name)) || !strings.Contains(out.String(), "acme/web → Settings → Actions → Runners") {
					t.Fatal("missing GitHub recovery instructions for the runner")
				}
			}
			if _, err := config.Load(home); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed runner was recorded as managed")
			}
		})
	}
}

func TestUnregisterDistinguishesSuccessfulOutput(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		want         string
	}{
		{"success", "rm .runner", ""},
		{"false success", "exit 0", "did not clear .runner"},
		{"argument warning", "printf '%s' 'Unrecognized command'; printf '%s\\n' '-line input arguments for command remove'; rm .runner", "unrecognized command or argument"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			fixtureScript(t, root, "config.sh", `[ "$#" = 1 ] && [ "$1" = remove ] && [ "$ACTIONS_RUNNER_INPUT_TOKEN" = TEST_REMOVAL_TOKEN ] || exit 1`+"\n"+tc.script)
			if err := os.WriteFile(filepath.Join(root, ".runner"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			err := unregisterRunner(t.Context(), root, "TEST_REMOVAL_TOKEN", io.Discard)
			if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
				t.Fatalf("unexpected unregister outcome: %v", err)
			}
		})
	}
}

func TestConfigCancellationKillsChildren(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(strconv.FormatBool(remove), func(t *testing.T) {
			root := t.TempDir()
			fixtureScript(t, root, "config.sh", sleepingChild)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if remove {
					done <- unregisterRunner(ctx, root, "TEST_REMOVAL_TOKEN", io.Discard)
				} else {
					done <- configureRunner(ctx, root, "build-1-abcd", api.RunnerSpec{Repo: "acme/web"}, "TEST_REGISTRATION_TOKEN", io.Discard)
				}
			}()
			pid := childPID(t, root)
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("cancelled config command succeeded")
				}
			case <-time.After(4 * time.Second):
				t.Fatal("cancelled config command did not exit")
			}
			assertProcessExited(t, pid)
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
			err = stopWrapperAfter(t.Context(), root, 500*time.Millisecond)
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

const sleepingChild = "/bin/sleep 30 &\nprintf '%s\\n' \"$!\" > child.pid\nwait"

func fixtureScript(t *testing.T, root, name, body string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitForFixtureFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("temporary script did not reach its ready marker")
}

func childPID(t *testing.T, root string) int {
	t.Helper()
	path := filepath.Join(root, "child.pid")
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		data, err := os.ReadFile(path)
		if err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 1 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("temporary script did not record its child PID")
	return 0
}

func assertProcessExited(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		if _, err := kernelProcess(pid); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("temporary child survived its process group's cancellation")
}
