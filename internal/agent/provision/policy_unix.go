//go:build !windows

package provision

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

var enableRunnerHost = func(string) error { return nil }

func defaultPath() string {
	if runtime.GOOS == "darwin" {
		return "/Library/Application Support/agentsmith/provision.json"
	}
	return "/etc/agentsmith/provision.json"
}

func checkPolicyPath(path string) error {
	t := config.SystemTrust()
	t.EUID = 0
	return t.CheckPath(path)
}

// euid is the effective user id; tests replace it.
var policyEUID = os.Geteuid

const privilegeHint = "changing the provisioning allowlist needs root: run it with sudo"

func openPolicy() (*os.File, error) {
	if err := checkPath(Path); err != nil {
		return nil, err
	}
	return os.Open(Path)
}
func writePolicy(list []string, clean map[string][]string) error {
	dir := filepath.Dir(Path)
	if len(list) == 0 {
		if err := os.Remove(Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(file{Allow: list, Roles: clean}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".provision-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, Path); err != nil {
		return err
	}
	return checkPath(Path)
}
