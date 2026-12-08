package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrWindowsManagedRunnersDisabled means enrollment succeeded but the
// optional runner request requires the separate Windows runner host.
var ErrWindowsManagedRunnersDisabled = errors.New("enrolled, but managed runners are not enabled on this machine")

const scmAgent = "agentsmith-agent"
const scmUsage = "usage: agentsmith service install agent [--user USER] [--join URL [--allow-http] [--join-token-file FILE]] | service enroll agent --join URL [--allow-http] [--join-token-file FILE] | service uninstall|status agent"

const scmRestartFirst = 10 * time.Second
const scmRestartLater = 60 * time.Second

type scmAgentConfig struct {
	binary, account, home string
}

func (c scmAgentConfig) commandLine() string { return `"` + c.binary + `" agent run` }

func (c scmAgentConfig) args() []string        { return []string{"agent", "run"} }
func (c scmAgentConfig) environment() []string { return []string{"AGENTSMITH_HOME=" + c.home} }

func (c scmAgentConfig) startName() string { return ".\\" + c.account }

func checkSCMAccount(sid string, memberships func() (admin, remoteDesktop bool, err error), observed func() ([]string, error)) error {
	admin, remoteDesktop, err := memberships()
	switch {
	case err != nil:
		return errors.New("could not verify the local service account's group memberships")
	case admin:
		return errors.New("the service account belongs to Administrators")
	case remoteDesktop:
		return errors.New("the service account belongs to Remote Desktop Users")
	}
	return checkObservedRunners(sid, observed)
}

// checkObservedRunners fails closed when an observed runner uses sid, or when
// the runner accounts cannot be determined. Install, enroll and uninstall all
// call it before they change the service, the account or its profile.
func checkObservedRunners(sid string, observed func() ([]string, error)) error {
	accounts, err := observed()
	if err != nil {
		return errors.New("could not verify the accounts of observed runners")
	}
	for _, account := range accounts {
		if strings.EqualFold(account, sid) {
			return errors.New("the service account owns an observed runner")
		}
	}
	return nil
}

type installAccount struct {
	Role string `json:"role"`
	Name string `json:"name"`
	SID  string `json:"sid"`
}

func (a installAccount) matches(name, sid string) bool {
	return a.Role == "agent" && a.SID != "" && a.SID == sid && strings.EqualFold(a.Name, name)
}

// localSCMAccount accepts only an explicitly local account. SCM can
// return the machine name as the qualifier even when registered with ".".
func localSCMAccount(principal, computer string) (string, bool) {
	qualifier, account, ok := strings.Cut(principal, `\`)
	local := qualifier == "." || (computer != "" && strings.EqualFold(qualifier, computer))
	return account, ok && local && accountName.MatchString(account)
}

// checkUninstallExecutable refuses to uninstall from a binary inside the
// installation directory: Windows cannot delete a running image, so the
// directory would survive after the service, account and home were removed.
// It runs before anything is changed.
func checkUninstallExecutable(executable, installed string) error {
	dir := filepath.Dir(installed)
	inside := strings.EqualFold(filepath.Clean(filepath.Dir(executable)), filepath.Clean(dir))
	if !inside {
		running, errRunning := os.Stat(executable)
		target, errTarget := os.Stat(installed)
		inside = errRunning == nil && errTarget == nil && os.SameFile(running, target)
	}
	if inside {
		return errors.New("uninstall cannot remove the copy of agentsmith.exe it is running from; copy agentsmith.exe outside " +
			dir + " and run service uninstall agent from that copy. Nothing was removed")
	}
	return nil
}
