package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
)

type wrapperPID struct {
	PID   int   `json:"pid"`
	Start int64 `json:"start"`
}

type processIdentity struct {
	group, session int
	start          int64
}

const pidFile = "agentsmith.pid"

func readWrapper(root string) (wrapperPID, error) {
	var record wrapperPID
	file, err := openRunnerFile(filepath.Join(root, pidFile), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return record, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return record, err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) || info.Size() > 1024 ||
		json.NewDecoder(io.LimitReader(file, 1024)).Decode(&record) != nil ||
		record.PID <= 1 || record.Start <= 0 {
		return wrapperPID{}, errors.New("invalid managed wrapper PID record")
	}
	return record, nil
}

func isWrapperCommand(root, command string) bool {
	for _, prefix := range []string{"/bin/bash ", "bash ", "/bin/sh ", "sh ", ""} {
		path, ok := strings.CutPrefix(command, prefix)
		if ok && filepath.IsAbs(path) && (filepath.Base(path) == "run.sh" || filepath.Base(path) == "run-helper.sh") &&
			physicalRoot(filepath.Dir(path)) == physicalRoot(root) {
			return true
		}
	}
	return false
}

func wrapperAlive(ctx context.Context, root string) (bool, error) {
	pid, err := readWrapper(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return verifyWrapper(ctx, root, pid)
}

// Lock files live beside runner directories so removal does not unlink a held lock.
func lockRunner(home, name string) (*os.File, error) {
	if !managedName.MatchString(name) {
		return nil, errors.New("invalid managed runner name")
	}
	if runtime.GOOS == "windows" && !insideHost() {
		return config.Lock(home, "runner-"+name, true)
	}
	return config.Lock(managedDirectory(home), name, true)
}

func validateRunnerDir(root string) error {
	for _, dir := range []string{filepath.Dir(root), root} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return errors.New("managed runner directory is missing or invalid")
		}
	}
	return nil
}

func killStartedGroup(cmd *exec.Cmd) error {
	pid := cmd.Process.Pid
	if pid <= 1 {
		return errors.New("invalid child process group")
	}
	if err := platform.SignalGroup(pid, syscall.SIGKILL); errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	} else {
		return err
	}
}

// ManagedAlive reports whether the run.sh wrapper recorded for a managed
// runner root is still that runner's wrapper. Read-only: it reads
// agentsmith.pid and inspects the process; it never signals anything.
func ManagedAlive(ctx context.Context, root string) (bool, error) {
	return wrapperAlive(ctx, root)
}
