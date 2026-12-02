//go:build !windows

package config

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

func Home() (string, error) {
	if path := os.Getenv("AGENTSMITH_HOME"); path != "" {
		return filepath.Abs(path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".agentsmith"), nil
}

func EnsureHome(home string) error {
	if err := MakePrivateDirs(home); err != nil {
		return err
	}
	info, err := os.Lstat(home)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("agent home must be a directory with permissions 0700")
	}
	return nil
}

// MakePrivateDirs leaves existing parents alone and gives each new directory
// mode 0700, even when the inherited umask masks owner permissions.
func MakePrivateDirs(path string) error {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return nil
	}
	parent := filepath.Dir(path)
	if parent != path {
		if err := MakePrivateDirs(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(path, 0700); err != nil {
		if info, statErr := os.Stat(path); errors.Is(err, os.ErrExist) && statErr == nil && info.IsDir() {
			return nil
		}
		return err
	}
	return os.Chmod(path, 0700)
}

func openStateFile(path string) (*os.File, error) {
	return platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func checkConfigFile(path string, info os.FileInfo) error {
	if info.Mode().Perm() != 0600 {
		return errors.New("agent.json must have permissions 0600")
	}
	return SystemTrust().CheckInfo(path, info)
}

func createStateTemp(dir, prefix, suffix string) (*os.File, error) {
	return os.CreateTemp(dir, prefix+"*"+suffix)
}

func setStateMode(file *os.File) error {
	return file.Chmod(0600)
}

func stateOwner(_ string, info os.FileInfo) (uint32, error) {
	uid, ok := platform.FileUID(info)
	if !ok {
		return 0, errors.New("could not read agent.state owner")
	}
	return uid, nil
}

func openStateLock(path string) (*os.File, error) {
	return platform.OpenNoFollow(path, os.O_CREATE|os.O_RDWR|syscall.O_NONBLOCK, 0600)
}

func lockStateFile(file *os.File, nonblocking bool) error {
	return platform.Lock(file, false, nonblocking)
}
