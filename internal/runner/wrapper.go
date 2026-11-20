package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/agent/config"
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
	file, err := os.OpenFile(filepath.Join(root, pidFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return record, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return record, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 1024 ||
		json.NewDecoder(io.LimitReader(file, 1024)).Decode(&record) != nil ||
		record.PID <= 1 || record.Start <= 0 {
		return wrapperPID{}, errors.New("invalid managed wrapper PID record")
	}
	return record, nil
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

func isWrapperCommand(root, command string) bool {
	for _, script := range []string{"run.sh", "run-helper.sh"} {
		path := filepath.Join(root, script)
		for _, prefix := range []string{"", "/bin/bash ", "bash ", "/bin/sh ", "sh "} {
			if command == prefix+path {
				return true
			}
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
func lockRunner(home, root string) (*os.File, error) {
	if root != ManagedRoot(home, filepath.Base(root)) {
		return nil, errors.New("invalid managed runner root")
	}
	return config.Lock(filepath.Dir(root), filepath.Base(root), true)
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
