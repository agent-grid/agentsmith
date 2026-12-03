package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const runnerUnit = "agentsmith-runners"
const agentUnit = "agentsmith-agent"

// EnableRunnerHost runs only from the local elevated provision command.
// The installer mutex serializes SAM, SCM and installation-record changes.
func EnableRunnerHost(account string) error {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("enabling managed runners requires an elevated Administrator prompt")
	}
	unlock, err := lockSCMInstaller()
	if err != nil {
		return err
	}
	defer unlock()
	if err := checkLocalSAM(); err != nil {
		return err
	}
	binary, err := installedSCMBinary()
	if err != nil {
		return err
	}
	machine, err := scmMachinePath()
	if err != nil {
		return err
	}
	dir, err := openSCMDirectory(machine, windows.FILE_TRAVERSE|windows.FILE_WRITE_DATA|windows.FILE_APPEND_DATA, installOwnsSCMFile)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(dir)
	record, err := loadInstallRecord(dir)
	if err != nil {
		return err
	}
	account, err = runnerAccountName(account, record.Agent.Name, record.Runner)
	if err != nil {
		return err
	}
	manager, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer manager.Disconnect()
	if err := checkAgentUnit(manager, record, binary); err != nil {
		return err
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	drive, err := openSCMDirectory(filepath.VolumeName(system)+`\`, windows.FILE_TRAVERSE|windows.FILE_APPEND_DATA, adminOwnsSCMFile)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(drive)
	if record.Runner == nil {
		if err := installRunnerSide(manager, dir, drive, record, binary, account); err != nil {
			return err
		}
		record, err = loadInstallRecord(dir)
		if err != nil {
			return err
		}
		if record.Runner == nil {
			return errors.New("runner installation record missing after creation")
		}
	}
	sid, err := localAccountSID(account)
	if err != nil || sid.String() != record.Runner.SID {
		return errors.New("recorded runner account no longer matches its local SID")
	}
	if err := checkRunnerDirectories(dir, drive, record); err != nil {
		return err
	}
	unit, err := manager.OpenService(runnerUnit)
	if err != nil {
		return err
	}
	defer unit.Close()
	cfg, err := unit.Config()
	if err != nil {
		return err
	}
	if cfg.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS || cfg.SidType != windows.SERVICE_SID_TYPE_UNRESTRICTED ||
		!strings.EqualFold(cfg.ServiceStartName, `.\`+account) || cfg.BinaryPathName != `"`+binary+`" runner host` {
		return errors.New("existing runner host service differs from its installation record")
	}
	return startRunnerHost(unit)
}

func checkAgentUnit(manager *mgr.Mgr, record installRecord, binary string) error {
	agent, err := openSCMService(manager, agentUnit, windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		return err
	}
	defer agent.Close()
	cfg, err := agent.Config()
	if err != nil {
		return err
	}
	sid, err := localAccountSID(record.Agent.Name)
	if err != nil || !record.Agent.matches(record.Agent.Name, sid.String()) ||
		cfg.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS ||
		!strings.EqualFold(cfg.ServiceStartName, `.\`+record.Agent.Name) || cfg.BinaryPathName != `"`+binary+`" agent run` {
		return errors.New("agent service differs from its installation record")
	}
	return nil
}

type runnerInstallDir struct {
	parent windows.Handle
	name   string
	id     **installFileID
}

func runnerDirectories(machine, drive windows.Handle, r *installRecord) []runnerInstallDir {
	return []runnerInstallDir{
		{drive, "asw", &r.WorkID},
		{machine, "runners", &r.RunnersID},
		{machine, "runner-host", &r.HostID},
	}
}

func checkRunnerDirectories(machine, drive windows.Handle, record installRecord) error {
	for _, d := range runnerDirectories(machine, drive, &record) {
		h, err := scopedSCMEntry(d.parent, d.name, 0, windows.FILE_OPEN, true, nil)
		if err != nil {
			return err
		}
		id, err := scmEntryID(h, true)
		windows.CloseHandle(h)
		if err != nil || *d.id == nil || **d.id != id {
			return fmt.Errorf("%s differs from the recorded directory", d.name)
		}
	}
	return nil
}

func installRunnerSide(manager *mgr.Mgr, machine, drive windows.Handle, r installRecord, binary, account string) (result error) {
	if _, err := localAccountSID(account); !errors.Is(err, accountMissing) {
		if err != nil {
			return err
		}
		return errors.New("runner account already exists and was not created by Agent Smith")
	}
	if existing, err := manager.OpenService(runnerUnit); err == nil {
		existing.Close()
		return errors.New("runner host service exists without an installation record")
	} else if !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return err
	}
	// Refuse even an empty pre-existing directory. Never repair it.
	r.Runner = &installAccount{Role: "runner", Name: account}
	for _, d := range runnerDirectories(machine, drive, &r) {
		h, err := scopedSCMEntry(d.parent, d.name, 0, windows.FILE_OPEN, true, nil)
		if err == nil {
			windows.CloseHandle(h)
			return fmt.Errorf("%s exists without an installation record", d.name)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	password, err := createSCMAccount(account)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			result = errors.Join(result, deleteSCMAccount(account))
		}
	}()
	sid, err := localAccountSID(account)
	if err != nil {
		return err
	}
	r.Runner.SID = sid.String()
	if r.Runner.SID == r.Agent.SID {
		return errors.New("service accounts must differ")
	}
	if err := verifySCMAccount(manager, account, sid); err != nil {
		return err
	}
	if err := lockSCMAccountPassword(account); err != nil {
		return err
	}
	if err := accountLogonRights(sid, false, "SeIncreaseQuotaPrivilege"); err != nil {
		return err
	}
	defer func() {
		if !committed {
			result = errors.Join(result, accountLogonRights(sid, true, "SeIncreaseQuotaPrivilege"))
		}
	}()
	unit, err := manager.CreateService(runnerUnit, binary, mgr.Config{
		DisplayName: "Agent Smith Runner Host", StartType: mgr.StartManual, ErrorControl: mgr.ErrorNormal,
		ServiceStartName: `.\` + account, Password: password, SidType: windows.SERVICE_SID_TYPE_UNRESTRICTED,
	}, "runner", "host")
	if err != nil {
		return err
	}
	defer unit.Close()
	defer func() {
		if !committed {
			result = errors.Join(result, unit.Delete())
		}
	}()
	hostSID, _, _, err := windows.LookupSID("", `NT SERVICE\`+runnerUnit)
	if err != nil {
		return err
	}
	if hostSID.String() != RunnerHostSID() {
		return errors.New("runner service SID differs from Windows")
	}
	agentSID, err := windows.StringToSid(r.Agent.SID)
	if err != nil {
		return err
	}
	for _, d := range runnerDirectories(machine, drive, &r) {
		owner, options := sid, scmDirOptions{reader: agentSID}
		if d.name == "runner-host" {
			owner, options = hostSID, scmDirOptions{high: true}
		}
		h, err := createSCMDirectoryAt(d.parent, d.name, "FA", owner, options)
		if err != nil {
			return err
		}
		defer func() {
			if !committed {
				result = errors.Join(result, markSCMDeleted(h))
			}
			windows.CloseHandle(h)
		}()
		id, err := scmEntryID(h, true)
		if err != nil {
			return err
		}
		*d.id = &id
	}
	cfg, err := unit.Config()
	if err != nil {
		return err
	}
	cfg.BinaryPathName = `"` + binary + `" runner host`
	cfg.StartType, cfg.DelayedAutoStart = mgr.StartAutomatic, true
	if err = unit.UpdateConfig(cfg); err != nil {
		return err
	}
	if err = unit.SetRecoveryActions([]mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: 10 * time.Second}, {Type: mgr.ServiceRestart, Delay: time.Minute}}, 86400); err != nil {
		return err
	}
	if err = unit.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return err
	}
	if err = writeInstallRecord(machine, r); err != nil {
		return err
	}
	committed = true
	return nil // start after the create-only directory handles have closed
}

func startRunnerHost(unit *mgr.Service) error {
	state, err := unit.Query()
	if err != nil {
		return err
	}
	if state.State == svc.Stopped {
		if err := unit.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			return err
		}
	}
	deadline := time.Now().Add(45 * time.Second)
	for {
		state, err := unit.Query()
		if err != nil {
			return err
		}
		switch state.State {
		case svc.Running:
			return nil
		case svc.StartPending:
			if time.Now().Before(deadline) {
				time.Sleep(150 * time.Millisecond)
				continue
			}
			return errors.New("runner host did not become ready before timeout")
		default:
			return fmt.Errorf("runner host did not start (SCM state %d, service exit %d)", state.State, state.ServiceSpecificExitCode)
		}
	}
}
