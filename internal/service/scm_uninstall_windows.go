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

func uninstallSCMAgent(manager *mgr.Mgr) error {
	if err := checkLocalSAM(); err != nil {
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
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if err := checkUninstallExecutable(executable, binary); err != nil {
		return err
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
		removeBinary:  func() error { return removeRecordedBinaryDir(filepath.Dir(binary), record.BinDir) },
		finish:        func() error { return removeSCMInstallRecord(machineFile) },
		profileBusy: func(err error) bool {
			return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
				errors.Is(err, windows.ERROR_BUSY)
		},
		now:  time.Now,
		wait: time.Sleep,
	}
	return cleanup.run()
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
	if err := removeSCMState(home, record.Agent.SID, 0); err != nil {
		return err
	}
	return markSCMDeleted(h)
}

func removeRecordedBinaryDir(path string, id installFileID) error {
	h, err := checkedServiceDir(path, id, "")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(h), path)
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	// The original directory was recorded, but an administrator may have
	// placed unrelated files in it later. Leave those entries alone.
	for _, entry := range entries {
		switch strings.ToLower(entry.Name()) {
		case "agentsmith.exe":
		default:
			return fmt.Errorf("unowned installation directory entry %q", entry.Name())
		}
	}
	for _, entry := range entries {
		if err := removeNamedSCMFile(h, entry.Name()); err != nil {
			return err
		}
	}
	return markSCMDeleted(h)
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
	key, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList\`+sid.String(), registry.QUERY_VALUE)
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
