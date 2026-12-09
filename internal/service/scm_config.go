package service

import (
	"encoding/json"
	"errors"
	"fmt"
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

// runnerServiceError names the runner service whose account could not be
// determined, so the operator knows which one to fix or remove. It carries
// the service name and the Windows error only, never runner data.
func runnerServiceError(service, problem string, err error) error {
	return fmt.Errorf("runner service %q %s: %v", service, problem, err)
}

// checkObservedRunners fails closed when an observed runner uses sid, or when
// the runner accounts cannot be determined. Install, enroll and uninstall all
// call it before they change the service, the account or its profile.
func checkObservedRunners(sid string, observed func() ([]string, error)) error {
	accounts, err := observed()
	if err != nil {
		return fmt.Errorf("could not verify the accounts of observed runners: %v", err)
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
	// The directories are compared by file identity, not by path: an 8.3
	// short name, a \\?\ prefix or a link names the same directory under
	// another string. A running executable whose directory cannot be read is
	// treated as inside (fail closed).
	inside := true
	if exeDir, err := os.Stat(filepath.Dir(executable)); err == nil {
		installDir, err := os.Stat(dir)
		inside = err == nil && os.SameFile(exeDir, installDir)
	}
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

// Names in the Windows installation directory. install.ps1 puts the binary
// there; `agentsmith upgrade` adds the previous binary, its lock, its journal
// and the temp entries of a swap. Uninstall removes exactly these.
const (
	WinBinaryName        = "agentsmith.exe"
	WinPrevBinaryName    = "agentsmith.prev.exe"
	UpgradeLockName      = ".agentsmith-upgrade.lock"
	UpgradeJournalName   = ".agentsmith-upgrade.journal"
	UpgradeTempPrefix    = ".agentsmith-upgrade-"
	UpgradeJournalPrefix = ".agentsmith-journal-"
	// UpgradeVersionsName is the admin-only {sha256 → version} record that
	// elevated install and upgrade write, so the downgrade rule never needs
	// the agent's own state.
	UpgradeVersionsName = ".agentsmith-versions.json"
)

// InstallDirEntryOwned reports whether name is one of the installation
// directory entries that install or upgrade creates, compared as NTFS does.
func InstallDirEntryOwned(name string) bool {
	lower := strings.ToLower(name)
	switch lower {
	case WinBinaryName, WinPrevBinaryName, UpgradeLockName, UpgradeJournalName, strings.ToLower(UpgradeVersionsName):
		return true
	}
	for _, prefix := range []string{UpgradeTempPrefix, UpgradeJournalPrefix} {
		if len(lower) > len(prefix) && strings.HasPrefix(lower, prefix) && !strings.ContainsAny(lower, `\/:`) {
			return true
		}
	}
	return false
}

// checkInstallDirEntries returns an error naming the first entry that
// neither install nor upgrade created: an administrator's own file there is
// left alone, and so is the directory.
func checkInstallDirEntries(names []string) error {
	for _, name := range names {
		if !InstallDirEntryOwned(name) {
			return fmt.Errorf("unowned installation directory entry %q", name)
		}
	}
	return nil
}

// maxVersionRecord bounds the version record.
const maxVersionRecord = 64 << 10

type versionRecordFile struct {
	Versions map[string]string `json:"versions"`
}

// ParseVersionRecord reads the version record: digests must be 64 lower-case
// hex characters. The versions are checked by the reader.
func ParseVersionRecord(data []byte) (map[string]string, error) {
	if len(data) > maxVersionRecord {
		return nil, errors.New("the version record is too large")
	}
	var rec versionRecordFile
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("the version record is unreadable: %w", err)
	}
	for sum := range rec.Versions {
		if !isSHA256Hex(sum) {
			return nil, errors.New("the version record names an invalid digest")
		}
	}
	if rec.Versions == nil {
		rec.Versions = map[string]string{}
	}
	return rec.Versions, nil
}

// VersionRecord is the record after sum → ver is added; old entries are kept
// only for the digests in keep (the builds still at the binary or .prev).
func VersionRecord(old map[string]string, keep map[string]bool, sum, ver string) ([]byte, error) {
	if !isSHA256Hex(sum) || ver == "" {
		return nil, errors.New("invalid version record entry")
	}
	out := map[string]string{}
	for k, v := range old {
		if keep[k] {
			out[k] = v
		}
	}
	out[sum] = ver
	return json.Marshal(versionRecordFile{Versions: out})
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
