package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func uninstallSCMAgent(manager *mgr.Mgr) error { return removeSCMInstallation(manager, true) }

// rollbackSCMInstall undoes a first install whose enrollment failed: the
// service, the account with its rights and profile, the agent home and the
// installation record that this run created, each found through that record
// (the account by its SID, the directories by their file IDs) as uninstall
// finds them. The installation directory is not this command's: whoever placed
// the executable removes it.
func rollbackSCMInstall(manager *mgr.Mgr, cause error) error {
	return scmRolledBack(cause, removeSCMInstallation(manager, false))
}

// removeSCMInstallation removes what the installation record names.
// withBinary is false only for a rollback, which runs from the installed
// executable and leaves the installation directory alone.
func removeSCMInstallation(manager *mgr.Mgr, withBinary bool) error {
	if err := checkLocalSAM(); err != nil {
		return err
	}
	// Before the first open: the backup and restore privileges are disabled
	// in this process, whatever the session started it with.
	if err := scmProcessPrivileges.startDisabled(scmBackupPrivileges); err != nil {
		return err
	}
	machinePath, err := scmMachinePath()
	if err != nil {
		return err
	}
	machine, err := openSCMDirectory(machinePath, windows.FILE_LIST_DIRECTORY|windows.DELETE, installOwnsSCMFile)
	if errors.Is(err, os.ErrNotExist) {
		service, err := manager.OpenService(scmAgent)
		switch {
		case errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST):
			return nil
		case err != nil:
			return err
		default:
			service.Close()
			return errors.New("the agent service has no installation record; it was left untouched")
		}
	}
	if err != nil {
		return err
	}
	machineFile := os.NewFile(uintptr(machine), machinePath)
	defer machineFile.Close()
	record, err := loadInstallRecord(machine)
	if err != nil {
		return err
	}
	sid, err := windows.StringToSid(record.Agent.SID)
	if err != nil || !strings.HasPrefix(sid.String(), "S-1-5-21-") ||
		sid.SubAuthority(uint32(sid.SubAuthorityCount())-1) < 1000 {
		return errors.New("install.json has an invalid dedicated account SID")
	}
	current, accountErr := localAccountSID(record.Agent.Name)
	switch {
	case accountErr == nil && !current.Equals(sid):
		return errors.New("the local account has a different SID from install.json; it was left untouched")
	case accountErr != nil && !errors.Is(accountErr, accountMissing):
		return accountErr
	}
	binary, err := scmBinaryPath()
	if err != nil {
		return err
	}
	// A rollback takes no upgrade lock and does not look at the installation
	// directory: it runs inside service install agent, which holds the
	// installer mutex (lockSCMInstaller), the service it registered a moment
	// ago has never been confirmed running, and the rollback removes nothing
	// in that directory. An upgrade started meanwhile works on the
	// executable only, which stays.
	var binDir *binaryDir // nil: nothing to lock or remove
	if withBinary {
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		if err := checkUninstallExecutable(executable, binary); err != nil {
			return err
		}
		// The installation directory is checked and the upgrade lock taken
		// before anything changes: no upgrade runs during uninstall, and a file
		// that neither install nor upgrade created stops it here, not halfway.
		binDir, err = lockRecordedBinaryDir(filepath.Dir(binary), record.BinDir)
		switch {
		case scmForeignBinaryDir(err, errors.Is(accountErr, accountMissing)):
			// Another directory took the recorded one's place after an
			// earlier run removed it. The record does not name it, so it is
			// neither locked nor removed: binDir stays nil.
			fmt.Fprintf(os.Stderr, "agentsmith: note: %s\n", scmForeignBinaryDirNote(filepath.Dir(binary)))
		case err != nil:
			return fmt.Errorf("%w; nothing was removed", err)
		}
		defer binDir.close()
	}
	// An observed runner may have been moved onto the recorded account since
	// install. Its logon rights, account and profile are then not ours to
	// remove: stop before touching the service or anything else.
	if err := checkObservedRunners(sid.String(), func() ([]string, error) {
		return observedRunnerAccounts(manager)
	}); err != nil {
		return fmt.Errorf("%w; nothing was removed", err)
	}
	if err := stopAndDeleteSCMAgent(manager, scmAgentConfig{
		binary: binary, account: record.Agent.Name, home: record.Home,
	}); err != nil {
		return err
	}

	cleanup := scmCleanup{
		removeRights: func() error {
			err := accountLogonRights(sid, true)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		},
		removeAccount: func() error { return deleteRecordedSCMAccount(sid) },
		removeProfile: func() error { return deleteSCMProfile(sid) },
		removeHome:    func() error { return removeRecordedHome(machine, machinePath, record) },
		removeBinary:  binDir.remove,
		finish:        func() error { return removeSCMInstallRecord(machineFile) },
		profileLoaded: func() (bool, error) { return scmProfileLoaded(sid) },
		profileBusy: func(err error) bool {
			return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
				errors.Is(err, windows.ERROR_BUSY)
		},
		profile: scmProfileFolder(sid),
		now:     time.Now,
		wait:    time.Sleep,
	}
	return cleanup.run()
}

const scmProfileList = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList\`

// scmProfileLoaded reports whether Windows has the account's registry hive,
// or its classes hive, loaded. It reads the system's list of loaded hives and
// never opens the hive: an open key in it is what keeps a hive from unloading.
func scmProfileLoaded(sid *windows.SID) (bool, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\hivelist`, registry.QUERY_VALUE)
	if err != nil {
		return false, err
	}
	defer key.Close()
	for _, hive := range []string{sid.String(), sid.String() + "_Classes"} {
		_, _, err := key.GetValue(`\REGISTRY\USER\`+hive, nil)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, registry.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// scmProfileFolder is the profile folder Windows registered for the account,
// for the operator's message only; nothing is opened by this path.
func scmProfileFolder(sid *windows.SID) string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, scmProfileList+sid.String(), registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	folder, _, err := key.GetStringValue("ProfileImagePath")
	if err != nil {
		return ""
	}
	return folder
}

func removeSCMInstallRecord(machine *os.File) error {
	entries, err := machine.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != installRecordName {
			return fmt.Errorf("left an unowned machine directory entry %q", entry.Name())
		}
	}
	handle := windows.Handle(machine.Fd())
	if err := removeNamedSCMFile(handle, installRecordName); err != nil {
		return err
	}
	return markSCMDeleted(handle)
}

// NetUserDel takes a name. Resolve the recorded SID in the local SAM and
// check the resulting name still resolves to that SID before deleting it.
func deleteRecordedSCMAccount(sid *windows.SID) error {
	name, domain, kind, err := sid.LookupAccount("")
	if errors.Is(err, windows.ERROR_NONE_MAPPED) {
		return nil
	}
	if err != nil {
		return err
	}
	computer, err := windows.ComputerName()
	if err != nil {
		return err
	}
	if kind != windows.SidTypeUser || !strings.EqualFold(domain, computer) {
		return errors.New("the recorded SID is not a local user")
	}
	current, err := localAccountSID(name)
	if errors.Is(err, accountMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if !current.Equals(sid) {
		return errors.New("the account no longer matches the recorded SID")
	}
	if err := deleteSCMAccount(name); !errors.Is(err, accountMissing) {
		return err
	}
	return nil
}

func stopAndDeleteSCMAgent(manager *mgr.Mgr, settings scmAgentConfig) error {
	service, err := manager.OpenService(scmAgent)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil
	}
	if err != nil {
		return err
	}
	defer service.Close()
	cfg, err := service.Config()
	if err != nil {
		return err
	}
	if cfg.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS || cfg.BinaryPathName != settings.commandLine() ||
		!matchesSCMLocalAccount(cfg.ServiceStartName, settings.account) {
		return ErrForeignUnit
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	status, err := waitSCMAgent(ctx, service, func(s svc.Status) bool { return s.State != svc.StartPending })
	if err != nil {
		return err
	}
	var process windows.Handle
	if status.ProcessId != 0 {
		process, err = windows.OpenProcess(windows.SYNCHRONIZE, false, status.ProcessId)
		if err != nil && !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return fmt.Errorf("open the agent service process for exit verification: %w", err)
		}
		if process != 0 {
			defer windows.CloseHandle(process)
		}
	}
	if status.State != svc.Stopped && status.State != svc.StopPending {
		if _, err := service.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return err
		}
	}
	if _, err := waitSCMAgent(ctx, service, func(s svc.Status) bool { return s.State == svc.Stopped }); err != nil {
		return err
	}
	if err := service.Delete(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return err
	}
	if process != 0 {
		deadline, _ := ctx.Deadline()
		remaining := max(0, time.Until(deadline).Milliseconds())
		result, err := windows.WaitForSingleObject(process, uint32(remaining))
		if err != nil {
			return fmt.Errorf("wait for the agent service process to exit: %w", err)
		}
		if result != windows.WAIT_OBJECT_0 {
			return errors.New("the agent service process has not exited; run `agentsmith service uninstall agent` again after it exits")
		}
	}
	return nil
}

func removeRecordedHome(machine windows.Handle, machinePath string, record installRecord) error {
	var h windows.Handle
	var err error
	if strings.EqualFold(filepath.Dir(record.Home), machinePath) {
		h, err = scopedSCMEntry(machine, filepath.Base(record.Home), windows.FILE_LIST_DIRECTORY|windows.DELETE, windows.FILE_OPEN, true, nil)
	} else {
		h, err = checkedServiceDir(record.Home, record.HomeID, record.Agent.SID)
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	home := os.NewFile(uintptr(h), record.Home)
	defer home.Close()
	got, err := scmEntryID(h, true)
	if err != nil || got != record.HomeID {
		return errors.New("agent home no longer matches the installation record")
	}
	allowed := func(owner string) bool { return owner == record.Agent.SID || adminOwnsSCMFile(owner) }
	if err := inspectSCMFileACL(h, allowed, allowed, fileMutation); err != nil {
		return err
	}
	if err := removeSCMState(home, record.Agent.SID); err != nil {
		return err
	}
	return markSCMDeleted(h)
}

// binaryDir is the recorded installation directory, held with the upgrade
// lock. A nil binaryDir is a directory that is already gone.
type binaryDir struct {
	path string
	dir  *os.File
	lock windows.Handle
}

// lockRecordedBinaryDir opens the recorded installation directory, takes the
// upgrade lock in it, and checks that every entry is one install or upgrade
// creates. The lock is opened with delete access and without sharing delete,
// so an upgrade cannot open it until uninstall ends.
func lockRecordedBinaryDir(path string, id installFileID) (*binaryDir, error) {
	h, err := checkedServiceDir(path, id, "")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d := &binaryDir{path: path, dir: os.NewFile(uintptr(h), path)}
	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)")
	if err != nil {
		d.close()
		return nil, err
	}
	lock, err := scopedSCMEntry(h, UpgradeLockName, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.DELETE,
		windows.FILE_OPEN_IF, false, sd)
	if err != nil {
		d.close()
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, errors.New("an agentsmith upgrade is running; wait for it to finish")
		}
		return nil, fmt.Errorf("cannot open the upgrade lock in %s: %w", path, err)
	}
	d.lock = lock
	if err := inspectSCMFileACL(lock, adminOwnsSCMFile, adminOwnsSCMFile, fileMutation); err != nil {
		d.close()
		return nil, fmt.Errorf("the upgrade lock in %s: %w", path, err)
	}
	if err := windows.LockFileEx(lock, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped)); err != nil {
		d.close()
		return nil, errors.New("an agentsmith upgrade is running; wait for it to finish")
	}
	if _, err := d.entries(); err != nil {
		d.close()
		return nil, err
	}
	return d, nil
}

// entries lists the directory afresh: a new os.File on a duplicate of the
// held handle restarts the scan, so the second listing sees what changed.
func (d *binaryDir) entries() ([]string, error) {
	var dup windows.Handle
	process := windows.CurrentProcess()
	if err := windows.DuplicateHandle(process, windows.Handle(d.dir.Fd()), process, &dup, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, err
	}
	listing := os.NewFile(uintptr(dup), d.path)
	defer listing.Close()
	names, err := listing.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	return names, checkInstallDirEntries(names)
}

// remove deletes the binaries, the journal and swap temps, then the lock it
// holds, then the directory. It runs after the service has stopped, so no
// image in the directory is still running.
func (d *binaryDir) remove() error {
	if d == nil {
		return nil
	}
	names, err := d.entries()
	if err != nil {
		return err
	}
	h := windows.Handle(d.dir.Fd())
	for _, name := range names {
		if strings.EqualFold(name, UpgradeLockName) {
			continue
		}
		if err := removeNamedSCMFile(h, name); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if err := markSCMDeleted(d.lock); err != nil {
		return err
	}
	windows.CloseHandle(d.lock)
	d.lock = 0
	return markSCMDeleted(h)
}

func (d *binaryDir) close() {
	if d == nil {
		return
	}
	if d.lock != 0 {
		windows.CloseHandle(d.lock)
		d.lock = 0
	}
	d.dir.Close()
}

func removeNamedSCMFile(parent windows.Handle, name string) error {
	h, err := scopedSCMEntry(parent, name, windows.DELETE, windows.FILE_OPEN, false, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if err := inspectSCMFileACL(h, adminOwnsSCMFile, adminOwnsSCMFile, fileMutation); err != nil {
		return err
	}
	return markSCMDeleted(h)
}

var deleteProfileW = windows.NewLazySystemDLL("userenv.dll").NewProc("DeleteProfileW")

func deleteSCMProfile(sid *windows.SID) error {
	// Check only the profile registration under HKLM and close it before
	// asking Windows to delete the profile. Leave the user's hive unopened
	// so the User Profile Service can unload it asynchronously.
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, scmProfileList+sid.String(), registry.QUERY_VALUE)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	key.Close()
	identity, _ := windows.UTF16PtrFromString(sid.String())
	ok, _, err := deleteProfileW.Call(uintptr(unsafe.Pointer(identity)), 0, 0)
	if ok == 0 && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
