//go:build !windows

package provision

import (
	"github.com/agent-grid/agentsmith/internal/agent/config"
	"os"
	"runtime"
)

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

func ensurePolicyDir(dir string) error   { return os.MkdirAll(dir, 0755) }
func preparePolicyWrite(string) error    { return nil }
func protectPolicyFile(f *os.File) error { return f.Chmod(0644) }
