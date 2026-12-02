package runner

import (
	"context"
	"errors"
	"fmt"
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

// ErrRunnerBusy: a removal without --force found the runner running a job.
var ErrRunnerBusy = errors.New("runner is busy; use --force to remove it anyway")

// RemoveIdle removes one managed runner only when it is idle, never forced,
// unregistering it with token (SPEC.md §3.5 remove orders). A busy runner
// returns ErrRunnerBusy and is left as it was.
func RemoveIdle(ctx context.Context, home, name, token string, out io.Writer) error {
	return removal{list: ListProcesses, stop: stopWrapper, unregister: unregisterRunner}.run(ctx, home, name, token, false, out)
}

type removal struct {
	list       func(context.Context) ([]Process, error)
	stop       func(context.Context, string) error
	unregister func(context.Context, string, string, io.Writer) error
}

func (r removal) run(ctx context.Context, home, name, token string, force bool, out io.Writer) error {
	root := ManagedRoot(home, name)
	if root == "" {
		return errors.New("invalid managed runner name")
	}
	cfg, err := config.Load(home)
	if err != nil {
		return err
	}
	if managedIndex(cfg, name) < 0 {
		return errors.New("runner is not managed by agentsmith")
	}
	lock, err := lockRunner(home, name)
	if err != nil {
		return err
	}
	defer lock.Close()

	wasRemoving := false
	if err := config.Update(home, func(cfg *config.Config) error {
		i := managedIndex(*cfg, name)
		if i < 0 {
			return errors.New("runner is not managed by agentsmith")
		}
		wasRemoving = cfg.Managed[i].State == config.Removing
		cfg.Managed[i].State = config.Removing
		return nil
	}); err != nil {
		return err
	}

	listener, busy, err := r.runnerActivity(ctx, root)
	if err != nil || (busy && !force) {
		// This attempt never acted on the runner. Restore normal supervision
		// unless a previous attempt had already put it into removal.
		if !wasRemoving {
			if restoreErr := config.Update(home, func(cfg *config.Config) error {
				if i := managedIndex(*cfg, name); i >= 0 {
					cfg.Managed[i].State = ""
				}
				return nil
			}); restoreErr != nil {
				return fmt.Errorf("runner remains marked removing: %w", restoreErr)
			}
		}
		if err != nil {
			return err
		}
		return ErrRunnerBusy
	}

	_, statErr := os.Lstat(root)
	switch {
	case errors.Is(statErr, os.ErrNotExist):
		if !wasRemoving || listener || busy {
			return errors.New("managed runner directory is missing")
		}
	case statErr != nil:
		return statErr
	default:
		if err := validateRunnerDir(root); err != nil {
			return err
		}
		if err := r.stop(ctx, root); err != nil {
			return err
		}
		listener, busy, err := r.runnerActivity(ctx, root)
		if err != nil {
			return err
		}
		if listener || busy {
			return errors.New("runner processes remain outside the verified wrapper group")
		}
		if token != "" {
			marker := filepath.Join(root, ".agentsmith-unregistered")
			if _, err := os.Lstat(marker); errors.Is(err, os.ErrNotExist) {
				if err := r.unregister(ctx, root, token, out); err != nil {
					return fmt.Errorf("unregister failed; runner remains marked removing: %w", err)
				}
				file, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				if err := file.Close(); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
		}
		if err := os.RemoveAll(root); err != nil {
			return err
		}
	}
	if err := config.Update(home, func(cfg *config.Config) error {
		i := managedIndex(*cfg, name)
		if i >= 0 {
			cfg.Managed = append(cfg.Managed[:i], cfg.Managed[i+1:]...)
		}
		return nil
	}); err != nil {
		return err
	}
	fmt.Fprintf(out, "Managed runner removed: %s\n", name)
	return nil
}

func managedIndex(cfg config.Config, name string) int {
	for i, runner := range cfg.Managed {
		if runner.Name == name {
			return i
		}
	}
	return -1
}

func (r removal) runnerActivity(ctx context.Context, root string) (listener, busy bool, err error) {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	processes, err := r.list(probe)
	if err != nil {
		return false, false, errors.New("could not verify runner activity")
	}
	key := physicalRoot(root)
	listeners := make(map[int]bool)
	for _, proc := range processes {
		if physicalRoot(proc.Root) == key && !proc.Worker {
			listeners[proc.PID] = true
		}
	}
	for _, proc := range processes {
		if proc.Worker && (physicalRoot(proc.Root) == key || listeners[proc.PPID]) {
			busy = true
		}
	}
	return len(listeners) != 0, busy, nil
}

func stopWrapper(ctx context.Context, root string) error {
	return stopWrapperAfter(ctx, root, 10*time.Second)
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

func groupMembers(ctx context.Context, record wrapperPID) (map[int]processIdentity, error) {
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,pgid=").Output()
	if err != nil {
		return nil, errors.New("could not list runner process group")
	}
	members := make(map[int]processIdentity)
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		group, groupErr := strconv.Atoi(fields[1])
		if pidErr != nil || groupErr != nil || pid <= 1 || group != record.PID {
			continue
		}
		member, err := kernelProcess(pid)
		if err == nil && member.group == group && member.session == group {
			members[pid] = member
		}
	}
	if members[record.PID].start != record.Start {
		return nil, errors.New("runner wrapper exited while verifying its process group; retry removal")
	}
	return members, nil
}

func hasOriginalMember(group int, members map[int]processIdentity) bool {
	for pid, expected := range members {
		if current, err := kernelProcess(pid); err == nil && current == expected && current.group == group {
			return true
		}
	}
	return false
}

func signalVerifiedGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 1 {
		return errors.New("invalid runner process group")
	}
	err := platform.SignalGroup(pgid, sig)
	// macOS can return EPERM while the verified group contains only zombies.
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return nil
	}
	return err
}

func groupAlive(pgid int) (bool, error) {
	if pgid <= 1 {
		return false, errors.New("invalid runner process group")
	}
	switch err := platform.SignalGroup(pgid, 0); {
	case err == nil || errors.Is(err, syscall.EPERM):
		return true, nil
	case errors.Is(err, syscall.ESRCH):
		return false, nil
	default:
		return false, err
	}
}

func waitForGroup(ctx context.Context, pgid int, timeout time.Duration) (bool, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		alive, err := groupAlive(pgid)
		if err != nil || !alive {
			return !alive, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
			return false, nil
		case <-ticker.C:
		}
	}
}
