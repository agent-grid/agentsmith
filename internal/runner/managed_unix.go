//go:build !windows

package runner

import (
	"context"
	"errors"
	"github.com/agent-grid/agentsmith/internal/api"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
)

const configEntry = "config.sh"

var runnerEUID = os.Geteuid

func configCommand(ctx context.Context, script string, args []string) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", `umask 077; exec "$@"`, "agentsmith", script}, args...)...)
	if err := platform.NewProcessGroup(cmd); err != nil {
		return nil, err
	}
	cmd.Cancel = func() error { return killStartedGroup(cmd) }
	return cmd, nil
}
func signalIdle(_ string, rec wrapperPID) error { return signalVerifiedGroup(rec.PID, syscall.SIGINT) }

func startRunner(root string) error {
	script := filepath.Join(root, "run.sh")
	if info, err := os.Lstat(script); err != nil || !info.Mode().IsRegular() {
		return errors.New("managed runner script is missing or invalid")
	}
	// Every directory on the way and the script itself are owned by this
	// account or root, with no foreign write access, so nobody else can swap
	// what the path below resolves to between this check and exec.
	if err := config.SystemTrust().CheckPath(script); err != nil {
		return err
	}

	output, err := platform.OpenNoFollow(filepath.Join(root, "agentsmith-run.log"),
		os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	defer output.Close()
	if info, err := output.Stat(); err != nil || !info.Mode().IsRegular() {
		return errors.New("managed runner log is not a regular file")
	}
	record, err := os.CreateTemp(root, ".agentsmith-pid-*")
	if err != nil {
		return err
	}
	defer record.Close()
	defer os.Remove(record.Name())

	cmd := exec.Command(script)
	cmd.Dir = root
	cmd.Env = runnerEnv()
	if err := platform.NewSession(cmd); err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = output, output
	// A nil Stdin connects the child to the null device.
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		go func() { _ = cmd.Wait() }()
	}()
	// From here the record is published whatever happens to the agent's
	// context: startRunner takes none, and a SIGTERM only ends the loop
	// between ticks. Only a forced stop can land in this gap; the next keeper
	// then finds the wrapper by its command line (wrapperInProcessList).
	if publishHook != nil {
		if err := publishHook(cmd); err != nil {
			return err
		}
	}
	return saveWrapperPID(cmd, record, filepath.Join(root, pidFile))
}

func wrapperInProcessList(ctx context.Context, root string) (bool, error) {
	out, err := exec.CommandContext(ctx, "ps", "-A", "-ww", "-o", "args=").Output()
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if isWrapperCommand(root, strings.TrimSpace(line)) {
			return true, nil
		}
	}
	return false, nil
}

func verifyWrapper(ctx context.Context, root string, record wrapperPID) (bool, error) {
	current, err := kernelProcess(record.PID)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current.start != record.Start {
		return false, nil
	}
	if current.group != record.PID || current.session != record.PID {
		return false, errors.New("recorded process does not own its process group")
	}
	out, err := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(record.PID), "-ww", "-o", "args=").Output()
	after, probeErr := kernelProcess(record.PID)
	if errors.Is(probeErr, syscall.ESRCH) || (probeErr == nil && after != current) {
		return false, nil
	}
	if probeErr != nil {
		return false, probeErr
	}
	if err != nil {
		return false, errors.New("could not read recorded wrapper command")
	}
	if !isWrapperCommand(root, strings.TrimSpace(string(out))) {
		return false, errors.New("recorded process command does not match the managed wrapper")
	}
	return true, nil
}

func stopWrapperAfter(ctx context.Context, root string, grace time.Duration) error {
	record, err := readWrapper(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	verified, err := verifyWrapper(probe, root, record)
	if err != nil {
		return err
	}
	if !verified {
		alive, err := groupAlive(record.PID)
		if err != nil {
			return err
		}
		if alive {
			return errors.New("will not signal an unverified runner process group")
		}
		return nil
	}

	members, err := groupMembers(probe, record)
	if err != nil {
		return err
	}
	if err := signalVerifiedGroup(record.PID, syscall.SIGINT); err != nil {
		return err
	}
	if gone, err := waitForGroup(ctx, record.PID, grace); err != nil || gone {
		return err
	}
	// The wrapper may have exited since SIGINT. Require a kernel-verified
	// original member before sending SIGKILL to a group with that number.
	if !hasOriginalMember(record.PID, members) {
		alive, err := groupAlive(record.PID)
		if err != nil || !alive {
			return err
		}
		return errors.New("could not verify remaining runner process group")
	}
	if err := signalVerifiedGroup(record.PID, syscall.SIGKILL); err != nil {
		return err
	}
	gone, err := waitForGroup(ctx, record.PID, 5*time.Second)
	if err != nil {
		return err
	}
	if !gone {
		return errors.New("runner wrapper process group did not exit")
	}
	return nil
}

func consoleBreak([]string) error { return errors.New("console breaks require Windows") }

const configScriptName = configEntry

var openRunnerFile = platform.OpenNoFollow

func restrictConfig(cmd *exec.Cmd) (func(), error) { cmd.Env = runnerEnv(); return func() {}, nil }

func ProtectAgentProcess() error    { return nil }
func managedConsole([]string) error { return errors.New("managed consoles require Windows") }

func claimWork(string) error   { return nil }
func releaseWork(string) error { return nil }

func managedDirectory(home string) string     { return filepath.Join(home, "runners") }
func insideHost() bool                        { return false }
func configureHostDrainer(*Drainer)           {}
func runHostService() error                   { return errors.New("runner host requires Windows") }
func remoteKeep(context.Context, string) bool { return true }
func hostAdd(context.Context, string, api.RunnerSpec, []int, string, string, io.Writer) ([]api.AddedRunner, error) {
	return nil, errors.New("runner host requires Windows")
}
func hostRemove(context.Context, string, string, string) error {
	return errors.New("runner host requires Windows")
}

func pinArchive(string) (func(), error)       { return func() {}, nil }
func configRoot(root string) string           { return root }
func createRegistration(string, string) error { return nil }
func publishSettings(string) error            { return nil }
func removeRegistration(string) error         { return nil }

func AdminCall(context.Context, AdminRequest) (AdminReply, error) {
	return AdminReply{}, errors.New("admin pipe requires Windows")
}
func ServeAdmin(context.Context, AdminHandler) (bool, error) { return false, nil }

func launchRunner() error { return errors.New("console launcher requires Windows") }

func wrapperRecordPath(root string) string { return filepath.Join(root, pidFile) }
func unregisterMarker(root string) string  { return filepath.Join(root, ".agentsmith-unregistered") }

func pinExtractionDirectory(string) (func(), error) { return func() {}, nil }
