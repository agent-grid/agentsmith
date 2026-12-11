package service

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// scmProfileBusyExit: the agent is uninstalled, and the one thing left is the
// removed account's profile, which Windows still has in use.
const scmProfileBusyExit = 8

const (
	// scmProfileWindow bounds the whole wait for the account's profile: for
	// Windows to unload its registry hive once the service process has gone,
	// and for a file in the profile that something still has open. On
	// Windows 11 the hive of a service account was never seen to unload
	// before a restart (#365), so a longer wait would not help.
	scmProfileWindow     = 30 * time.Second
	scmProfileFirstDelay = 250 * time.Millisecond
	scmProfileMaxDelay   = 2 * time.Second
)

const scmUninstallAgain = "run `agentsmith service uninstall agent` once more from a copy of agentsmith.exe"

// errSCMStopUninstall marks a failure after which no further step is safe:
// uninstall stops there and removes nothing more.
var errSCMStopUninstall = errors.New("uninstall stopped")

type scmCleanup struct {
	removeRights, removeAccount, removeProfile func() error
	removeHome, removeBinary, finish           func() error
	// profileLoaded reports whether Windows still has the account's registry
	// hive loaded. While it has, the profile cannot be deleted, and trying
	// only deletes part of it. An error means the state is unknown, which
	// counts as loaded.
	profileLoaded func() (bool, error)
	// profileBusy reports a removal that failed because a file is in use.
	profileBusy func(error) bool
	// profile is the profile folder, for the message; it may be empty.
	profile string
	now     func() time.Time
	wait    func(time.Duration)
}

func (c scmCleanup) run() error {
	var left []string
	do := func(name string, cleanup func() error) error {
		err := cleanup()
		if err != nil {
			left = append(left, fmt.Sprintf("%s (%v)", name, err))
		}
		return err
	}
	do("service account rights", c.removeRights)

	// The profile is deleted only when two things hold.
	//
	// Windows reports its hive unloaded. The state is read again before every
	// attempt, and a state that cannot be read counts as loaded. On a stock
	// machine the account can log on only as the service (install denies it
	// interactive, remote and network logon; it has no batch-logon right and
	// nobody knows its password), and Windows keeps a service account's
	// profile loaded from the service's first start until the next restart
	// (seen on Windows 11, #365). So an unloaded hive means the service has
	// not run since the restart, and nothing it started can still be running.
	// Deleting the account would not give that: it does not end a process
	// that already runs as the account.
	//
	// And the account is gone, so nothing can log on as it afterwards. The
	// hive is given its time to unload before the account is deleted.
	//
	// Not done here: a scan for processes still running as the account
	// before a delete in the same boot. On a Windows that unloads the hive
	// while such a process lives, the scan would be defence in depth against
	// a Windows bug in the profile delete itself (following a link placed
	// during the delete). It belongs with the Windows Server pass.
	deadline := c.now().Add(scmProfileWindow)
	loaded, stateErr := c.waitProfileUnloaded(deadline)
	accountErr := do("service account", c.removeAccount)
	busy := false
	switch {
	case stateErr != nil:
		left = append(left, fmt.Sprintf("service account profile (not touched: %v)", scmProfileStateUnknown(stateErr)))
	case loaded:
		busy = true
	case accountErr != nil:
		left = append(left, "service account profile (not touched: the account could not be deleted)")
	default:
		switch inUse, err := c.removeUnloadedProfile(deadline); {
		case err != nil:
			left = append(left, fmt.Sprintf("service account profile (%v)", err))
		case inUse:
			busy = true
		}
	}
	if err := do("agent home", c.removeHome); errors.Is(err, errSCMStopUninstall) {
		return fmt.Errorf("Windows agent uninstall stopped and removed nothing further; it had left %s. "+
			"Resolve the reported errors, then %s.", strings.Join(left, ", "), scmUninstallAgain)
	}
	do("installation directory", c.removeBinary)

	inUse := scmProfileInUse("removed service account", c.profile)
	switch {
	case len(left) == 0 && !busy:
		return c.finish()
	case len(left) == 0:
		return &cliutil.Error{Code: scmProfileBusyExit, Err: scmProfileLeft{folder: c.profile}}
	}
	if busy {
		left = append(left, "service account profile ("+inUse+"; a restart of Windows frees it)")
	}
	left = append(left, "installation record and its parent directory")
	return fmt.Errorf("Windows agent uninstall left %s. Resolve the reported errors, then %s.", strings.Join(left, ", "), scmUninstallAgain)
}

func scmProfileInUse(account, folder string) string {
	inUse := "Windows still has the " + account + "'s profile in use"
	if folder != "" {
		inUse += " (" + folder + ")"
	}
	return inUse
}

// scmProfileLeft is a removal that finished except for the account's
// profile, which Windows still has in use. The record names the profile by
// SID, so it stays for the run that removes the profile.
type scmProfileLeft struct{ folder string }

func (e scmProfileLeft) Error() string {
	return "the agent is uninstalled, with one leftover: " + scmProfileInUse("removed service account", e.folder) +
		". Restart Windows, then " + scmUninstallAgain +
		": it removes the profile and the installation record, which is kept until then because it names that profile."
}

func scmProfileStateUnknown(err error) error {
	return fmt.Errorf("whether Windows still has it loaded could not be read: %w", err)
}

// waitProfileUnloaded waits, until the deadline, for Windows to unload the
// account's registry hive. It reports whether the hive still counts as loaded
// at the end, and the error of the last read when that read failed: an
// unknown state counts as loaded.
func (c scmCleanup) waitProfileUnloaded(deadline time.Time) (bool, error) {
	delay := scmProfileFirstDelay
	for {
		loaded, err := c.profileLoaded()
		if err == nil && !loaded {
			return false, nil
		}
		remaining := deadline.Sub(c.now())
		if remaining <= 0 {
			return true, err
		}
		c.wait(min(delay, remaining))
		delay = min(2*delay, scmProfileMaxDelay)
	}
}

// removeUnloadedProfile asks Windows to delete the profile, retrying a file
// in use until the deadline. Before every attempt it reads the hive's state
// again: a profile that is loaded, or whose state cannot be read, is never
// passed to the removal. inUse reports a profile left because Windows still
// uses it.
func (c scmCleanup) removeUnloadedProfile(deadline time.Time) (inUse bool, err error) {
	delay := scmProfileFirstDelay
	for {
		loaded, err := c.profileLoaded()
		if err != nil {
			return false, fmt.Errorf("left as it is: %w", scmProfileStateUnknown(err))
		}
		if loaded {
			return true, nil
		}
		err = c.removeProfile()
		if err == nil || !c.profileBusy(err) {
			return false, err
		}
		remaining := deadline.Sub(c.now())
		if remaining <= 0 {
			return true, nil
		}
		c.wait(min(delay, remaining))
		delay = min(2*delay, scmProfileMaxDelay)
	}
}

// errSCMDirNotRecorded: the directory at a recorded path was opened and is
// not the recorded one (another file ID).
var errSCMDirNotRecorded = errors.New("directory no longer matches the installation record")

// scmForeignBinaryDir reports whether uninstall goes on without the
// installation directory. An earlier run already removed the recorded account,
// and with it the recorded directory; what is at that path now is another
// directory (an executable placed again, by hand or by an installer), which
// the record does not name. Uninstall leaves it exactly as it is, says so,
// and finishes with the profile and the record. While the account exists, a
// directory that does not match still stops uninstall before anything changes,
// and so does every other failure to open or lock the directory.
func scmForeignBinaryDir(lockErr error, accountGone bool) bool {
	return accountGone && errors.Is(lockErr, errSCMDirNotRecorded)
}

func scmForeignBinaryDirNote(dir string) string {
	return dir + " is not the directory this installation recorded, so uninstall leaves it as it is; remove it yourself if it is not wanted"
}

// scmInstallRollsBack reports whether an install is undone: this run created
// the installation (account, directories, record, service) and its enrollment
// did not succeed, so the machine would be left with an agent that reports to
// no dashboard (#366). An installation that existed before this run is never
// rolled back. Nor is one whose enrollment succeeded, whatever failed after
// it (the runner the token asked for, the service's recovery setting, the
// service's start): the dashboard has accepted that machine and spent the
// join code, and the account holds the credential it issued.
func scmInstallRollsBack(created, enrolled bool, err error) bool {
	return created && !enrolled && err != nil
}

// scmRolledBack is the result of a first install whose enrollment failed and
// was undone: the enrollment error and its exit code, and what, if anything,
// the rollback could not remove.
//
// The line never says the dashboard is as it was unless that is known
// (scmDashboardUntouched): otherwise it tells the operator to look.
func scmRolledBack(cause, rollback error) error {
	dashboard := ""
	if !scmDashboardUntouched(cause) {
		dashboard = ". The dashboard may have accepted this machine before the failure: if Machines lists it, disconnect it there, and use a new command"
	}
	var profile scmProfileLeft
	switch {
	case rollback == nil:
		// The executable is not this command's: install.ps1 removes the one
		// it placed; one placed by hand stays.
		return fmt.Errorf("%w; the install was undone: the account, the service and the agent data it created are removed, "+
			"and the executable stays where it was placed%s", cause, dashboard)
	case errors.As(rollback, &profile):
		return fmt.Errorf("%w; the install was undone, except that %s. Before installing again, restart Windows and run "+
			"`agentsmith service uninstall agent` from a copy of agentsmith.exe: it removes that profile and the installation record kept for it%s",
			cause, scmProfileInUse("new service account", profile.folder), dashboard)
	}
	// Anything else, also a removal that did not start at all: say only that
	// the undo is incomplete, and let the removal's own words say how far.
	return fmt.Errorf("%w; the install could not be fully undone: %v%s", cause, rollback, dashboard)
}
