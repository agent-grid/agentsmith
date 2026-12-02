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
	sid, accountErr := localAccountSID(record.Agent.Name)
	switch {
	case accountErr == nil && !record.Agent.matches(record.Agent.Name, sid.String()):
		return errors.New("the local account has a different SID from install.json; it was left untouched")
	case accountErr != nil && !errors.Is(accountErr, accountMissing):
		return accountErr
	}
	binary, err := scmBinaryPath()
	if err != nil {
		return err
	}
	if err := stopAndDeleteSCMAgent(manager, scmAgentConfig{
		binary: binary, account: record.Agent.Name, home: record.Home,
	}); err != nil {
		return err
	}
	if accountErr == nil {
		if err := deleteSCMProfile(sid); err != nil {
			return fmt.Errorf("remove the dedicated service account profile: %w", err)
		}
		if err := accountLogonRights(sid, true); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove the dedicated service account rights: %w", err)
		}
		if err := deleteSCMAccount(record.Agent.Name); err != nil {
			return err
		}
	}

	if err := removeRecordedHome(machine, machinePath, record); err != nil {
		return fmt.Errorf("service removed; left the recorded agent home: %w", err)
	}
	entries, err := machineFile.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != installRecordName {
			return fmt.Errorf("service removed; left an unowned machine directory entry %q", entry.Name())
		}
	}

	if err := removeRecordedBinaryDir(filepath.Dir(binary), record.BinDir); err != nil {
		return fmt.Errorf("service removed; left the recorded installation directory: %w", err)
	}
	if err := removeNamedSCMFile(machine, installRecordName); err != nil {
		return err
	}
	return markSCMDeleted(machine)
}

func stopAndDeleteSCMAgent(manager *mgr.Mgr, settings scmAgentConfig) error {
	service, err := manager.OpenService(scmAgent)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) || errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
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
		!strings.EqualFold(cfg.ServiceStartName, settings.startName()) {
		return ErrForeignUnit
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	status, err := waitSCMAgent(ctx, service, func(s svc.Status) bool { return s.State != svc.StartPending })
	if err != nil {
		return err
	}
	if status.State != svc.Stopped && status.State != svc.StopPending {
		if _, err := service.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return err
		}
	}
	if _, err := waitSCMAgent(ctx, service, func(s svc.Status) bool { return s.State == svc.Stopped }); err != nil {
		return err
	}
	return service.Delete()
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
		case "agentsmith.exe", "agentsmith.prev.exe":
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
	// Let the Windows profile service find and remove the registered
	// profile for this SID. Never construct a profile path from a username.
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
	if ok == 0 {
		return err
	}
	return nil
}
