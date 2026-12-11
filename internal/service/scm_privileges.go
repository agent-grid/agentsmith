package service

import (
	"errors"
	"fmt"
	"strings"
)

// scmBackupPrivileges are the two privileges behind backup and restore
// semantics.
var scmBackupPrivileges = []string{"SeBackupPrivilege", "SeRestorePrivilege"}

// scmPrivilegeToken is the privileges of this process's own token. Every
// process has its own token, so a change here reaches neither the shell that
// started the command nor anything else, and needs no undoing at exit.
type scmPrivilegeToken struct {
	// enabled reports whether the privilege is enabled. One the token does
	// not hold is not.
	enabled func(name string) (bool, error)
	// set enables or disables the privilege. For one the token does not hold
	// it changes nothing and is not an error.
	set func(name string, on bool) error
}

// disableAll disables every named privilege, whoever enabled it, and reads
// each back. It fails unless every one of them then reads disabled: a
// privilege whose state cannot be read counts as still enabled.
func (t scmPrivilegeToken) disableAll(names []string) error {
	var problems []string
	for _, name := range names {
		if err := t.set(name, false); err != nil {
			problems = append(problems, fmt.Sprintf("disabling %s failed (%v)", name, err))
		}
	}
	clean := true
	for _, name := range names {
		switch on, err := t.enabled(name); {
		case err != nil:
			clean = false
			problems = append(problems, fmt.Sprintf("the state of %s could not be read (%v)", name, err))
		case on:
			clean = false
			problems = append(problems, name+" is still enabled")
		}
	}
	if clean {
		return nil
	}
	return errors.New(strings.Join(problems, "; "))
}

// startDisabled runs before uninstall opens anything. An elevated prompt
// holds the two privileges disabled, but a remote session (SSH, PowerShell
// remoting) starts every process with them enabled, and then each open that
// asks for backup semantics, which is how Windows opens any directory, would
// pass whatever a DACL says, for the whole run. So both are disabled here,
// in this process only, and read back. If either cannot be shown disabled,
// uninstall does not start.
func (t scmPrivilegeToken) startDisabled(names []string) error {
	if err := t.disableAll(names); err != nil {
		return fmt.Errorf("uninstall did not start and nothing was removed: %v. "+
			"Run it again from an elevated PowerShell on the machine itself (Run as administrator)", err)
	}
	return nil
}

// withEnabled enables the named privileges for the one call of open, then
// disables every one of them again and reads each back, also when enabling
// stopped partway or open failed. When they cannot be shown disabled, the
// rule that they are enabled for one open only no longer holds for what
// follows, so the error is errSCMStopUninstall whatever open returned.
func (t scmPrivilegeToken) withEnabled(names []string, open func() error) error {
	var err error
	for _, name := range names {
		if err = t.set(name, true); err != nil {
			err = fmt.Errorf("enable %s: %w", name, err)
			break
		}
	}
	if err == nil {
		err = open()
	}
	if disableErr := t.disableAll(names); disableErr != nil {
		return fmt.Errorf("%w: the backup and restore privileges could not be disabled again: %v", errSCMStopUninstall, disableErr)
	}
	return err
}
