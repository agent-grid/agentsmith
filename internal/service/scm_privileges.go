package service

import (
	"errors"
	"fmt"
	"strings"
)

// scmBackupPrivileges are the two privileges behind backup and restore
// semantics.
var scmBackupPrivileges = []string{"SeBackupPrivilege", "SeRestorePrivilege"}

// scmPrivilegeToken is the privileges in the token this process opens from
// itself (OpenProcessToken on the current process). The rules below leave
// the two privileges disabled in it and undo nothing at exit: the process
// ends with the command. What the shell that started the command then shows
// for its own privileges was not measured.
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

// startDisabled runs before uninstall opens anything. An administrator's
// token holds the two privileges, and they are not always disabled when the
// command starts: in an SSH session on Windows 11 both were measured enabled
// (`whoami /priv`). PowerShell remoting is a network logon too and may do
// the same; that was not checked. With them enabled, each open that asks for
// backup semantics, which is how Windows opens any directory, would pass
// whatever a DACL says, for the whole run. So both are disabled here, in
// this process's token, and read back. If either cannot be shown disabled,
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
