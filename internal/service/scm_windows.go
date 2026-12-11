package service

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/version"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const scmRegistryPath = `SYSTEM\CurrentControlSet\Services\` + scmAgent

func windowsService(action, role string, args []string) error {
	if role != "agent" {
		return cliutil.Usagef("the Windows service is available for the agent only")
	}
	flags := flag.NewFlagSet("service", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	account := flags.String("user", "agentsmith", "")
	joinURL := flags.String("join", "", "")
	allowHTTP := flags.Bool("allow-http", false, "")
	tokenFile := flags.String("join-token-file", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || !accountName.MatchString(*account) || len(*account) > 20 ||
		((*allowHTTP || *tokenFile != "") && *joinURL == "") {
		return cliutil.Usagef("%s", scmUsage)
	}
	switch action {
	case "install":
	case "enroll":
		if *joinURL == "" || *account != "agentsmith" {
			return cliutil.Usagef("%s", scmUsage)
		}
	case "status", "uninstall":
		if len(args) != 0 {
			return cliutil.Usagef("%s", scmUsage)
		}
	default:
		return cliutil.Usagef("%s", scmUsage)
	}
	if action == "status" {
		p := probeSCMAgent()
		if p.Detail != "" {
			return errors.New(p.Detail)
		}
		if !p.Installed {
			return errors.New("the agent service is not installed")
		}
		state := "stopped"
		if p.Running {
			state = "running"
		}
		fmt.Printf("%s is %s\n", scmAgent, state)
		return nil
	}
	if !windows.GetCurrentProcessToken().IsElevated() {
		return cliutil.Usagef("run service %s from an elevated Windows prompt", action)
	}
	unlock, err := lockSCMInstaller()
	if err != nil {
		return err
	}
	defer unlock()
	manager, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer manager.Disconnect()
	if action == "uninstall" {
		return uninstallSCMAgent(manager)
	}
	var token string
	if *joinURL != "" {
		base, err := url.Parse(*joinURL)
		if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" ||
			(base.Scheme != "https" && (base.Scheme != "http" || !*allowHTTP)) || (base.Path != "" && base.Path != "/") {
			return cliutil.Usagef("provide a dashboard origin and pipe a join token on stdin")
		}
		if *tokenFile != "" {
			token, err = readSCMTokenFile(*tokenFile)
		} else {
			if cliutil.IsTerminal(os.Stdin) {
				return cliutil.Usagef("pipe the join token on stdin or use --join-token-file")
			}
			token, err = config.ReadToken(os.Stdin)
			if err != nil {
				err = cliutil.Wrap(cliutil.Usage, err)
			}
		}
		if err != nil {
			return err
		}
	}
	if action == "enroll" {
		if err := checkLocalSAM(); err != nil {
			return err
		}
		if _, err := installedSCMBinary(); err != nil {
			return err
		}
		unit, err := findSCMAgent()
		if err != nil {
			return err
		}
		if unit == nil {
			return errors.New("register the agent first with service install agent")
		}
		account := strings.TrimPrefix(unit.Account, `.\`)
		sid, err := localAccountSID(account)
		if err != nil {
			return err
		}
		machine, err := scmMachinePath()
		if err != nil {
			return err
		}
		dir, err := openSCMDirectory(machine, 0, installOwnsSCMFile)
		if err != nil {
			return err
		}
		record, err := loadInstallRecord(dir)
		windows.CloseHandle(dir)
		if err != nil {
			return err
		}
		if !record.Agent.matches(account, sid.String()) || !strings.EqualFold(record.Home, unit.Home) {
			return ErrForeignUnit
		}
		if err := verifySCMAccount(manager, account, sid); err != nil {
			return err
		}
		service, err := manager.OpenService(scmAgent)
		if err != nil {
			return err
		}
		defer service.Close()
		_, err = enrollAndStartSCMAgent(service, sid, *joinURL, *allowHTTP, token)
		return err
	}
	return installSCMAgent(manager, *account, *joinURL, *allowHTTP, token)
}

// SCM and SAM updates are machine-wide. A mutex on this OS thread
// prevents two installers from racing a password rotation or uninstall.
func lockSCMInstaller() (func(), error) {
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;BA)(A;;GA;;;SY)")
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	name, _ := windows.UTF16PtrFromString(`Global\AgentSmithServiceInstall`)
	handle, err := windows.CreateMutex(&sa, false, name)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, err
	}
	runtime.LockOSThread()
	result, err := windows.WaitForSingleObject(handle, 10000)
	if err != nil || (result != windows.WAIT_OBJECT_0 && result != windows.WAIT_ABANDONED) {
		runtime.UnlockOSThread()
		windows.CloseHandle(handle)
		return nil, errors.New("another Agent Smith service operation is in progress")
	}
	return func() {
		windows.ReleaseMutex(handle)
		windows.CloseHandle(handle)
		runtime.UnlockOSThread()
	}, nil
}

// JoinWindowsAgent sends enrollment to the registered agent account through
// the SCM bootstrap. It never writes agent state from the elevated CLI.
// JoinWindowsAgent is the elevated `join URL (- | --join-token-file FILE)`
// on Windows: it runs `service enroll agent`, whose join runs as the agent
// account.
func JoinWindowsAgent(args []string) error {
	transformed, err := windowsJoinArgs(args)
	if err != nil {
		return err
	}
	if err := windowsJoinNeedsElevation(windows.GetCurrentProcessToken().IsElevated()); err != nil {
		return err
	}
	return windowsService("enroll", "agent", transformed)
}

func installSCMAgent(manager *mgr.Mgr, account, joinURL string, allowHTTP bool, token string) error {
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
	machineDir, machineErr := openSCMDirectory(machine, windows.FILE_LIST_DIRECTORY, installOwnsSCMFile)
	if machineErr != nil && !errors.Is(machineErr, os.ErrNotExist) {
		return fmt.Errorf("open Agent Smith machine directory: %w", machineErr)
	}

	sid, accountErr := localAccountSID(account)
	var password, home string
	if machineErr == nil {
		defer windows.CloseHandle(machineDir)
		record, err := loadInstallRecord(machineDir)
		if err != nil {
			return fmt.Errorf("verify the existing Agent Smith machine directory: %w", err)
		}
		if _, err := localAccountSID(record.Agent.Name); errors.Is(err, accountMissing) {
			// An uninstall that had to leave the account's profile keeps
			// the record, which names that profile, for its next run.
			return errors.New("an earlier Agent Smith installation is not fully removed; " + scmUninstallAgain +
				" (after a restart of Windows, if it reported the profile in use), then install again")
		}
		if accountErr != nil || !record.Agent.matches(account, sid.String()) {
			return errors.New("the local account does not match install.json; existing accounts are not taken over")
		}
		if err := verifySCMAccount(manager, account, sid); err != nil {
			return err
		}
		if err := checkRecordedSCMPaths(record, binary); err != nil {
			return err
		}
		if homeOverride := os.Getenv("AGENTSMITH_HOME"); homeOverride != "" && !strings.EqualFold(filepath.Clean(homeOverride), record.Home) {
			return errors.New("AGENTSMITH_HOME differs from the recorded installation")
		}
		home = record.Home
		password, err = randomSCMPassword()
		if err != nil {
			return err
		}
		if err := accountLogonRights(sid, false); err != nil {
			return err
		}
	} else {
		if accountErr == nil {
			if err := verifySCMAccount(manager, account, sid); err != nil {
				return err
			}
			return errors.New("the local account already exists and was not created by Agent Smith; choose another name")
		}
		if !errors.Is(accountErr, accountMissing) {
			return accountErr
		}
		if service, err := manager.OpenService(scmAgent); err == nil {
			service.Close()
			return errors.New("an agent service exists without an Agent Smith installation record")
		} else if !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return err
		}
		home = filepath.Join(machine, "agent")
		if override := os.Getenv("AGENTSMITH_HOME"); override != "" {
			if !validPath(override) || len(filepath.VolumeName(override)) != 2 || strings.Contains(override[2:], ":") {
				return cliutil.Usagef("AGENTSMITH_HOME must name an absolute local Windows path")
			}
			home = filepath.Clean(override)
		}
		if _, err := os.Lstat(home); !errors.Is(err, os.ErrNotExist) {
			return errors.New("the agent home already exists or cannot be checked")
		}
		password, sid, err = createSCMInstallation(manager, binary, machine, home, account)
		if err != nil {
			return err
		}
	}

	settings := scmAgentConfig{binary: binary, account: account, home: home}
	service, err := registerSCMAgent(manager, settings, password, machineErr == nil)
	if err != nil {
		return err
	}
	defer service.Close()
	// The version record lets an elevated upgrade apply the downgrade rule
	// without reading the agent's own state. Without it, upgrade treats the
	// installed version as unknown and fails closed, so a failure here is
	// reported and the install goes on.
	if ver := version.Untrusted(api.Version); ver != version.Invalid {
		if err := recordInstalledVersion(binary, ver); err != nil {
			fmt.Fprintf(os.Stderr, "agentsmith: warning: could not write the version record (%v); upgrade will need --allow-downgrade once\n", err)
		}
	}
	if joinURL == "" {
		fmt.Printf("Installed %s. Run agentsmith join to enroll it.\n", scmAgent)
		return nil
	}
	enrolled, err := enrollAndStartSCMAgent(service, sid, joinURL, allowHTTP, token)
	if scmInstallRollsBack(machineErr != nil, enrolled, err) {
		return rollbackSCMInstall(manager, err)
	}
	if enrolled && err != nil && !errors.Is(err, ErrWindowsManagedRunnersDisabled) {
		// Enrolled, then a later step failed: the account, the credential
		// and the service stay.
		return fmt.Errorf("%w; the installation was kept: once the cause is fixed, start the %s service", err, scmAgent)
	}
	return err
}

func scmMachinePath() (string, error) {
	root, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "agentsmith"), nil
}

func createSCMInstallation(manager *mgr.Mgr, binary, machine, home, account string) (password string, sid *windows.SID, err error) {
	password, err = createSCMAccount(account)
	if err != nil {
		return "", nil, err
	}
	complete := false
	var grantedSID *windows.SID
	// Keep a committed record if the later SCM registration fails. A
	// subsequent install can authenticate it and retry with a new password.
	var dirs []windows.Handle
	defer func() {
		for i := len(dirs) - 1; i >= 0; i-- {
			if !complete {
				err = errors.Join(err, markSCMDeleted(dirs[i]))
			}
			windows.CloseHandle(dirs[i])
		}
		if !complete {
			if grantedSID != nil {
				err = errors.Join(err, accountLogonRights(grantedSID, true))
			}
			err = errors.Join(err, deleteSCMAccount(account))
		}
	}()

	sid, err = localAccountSID(account)
	if err != nil {
		return "", nil, err
	}
	if err = verifySCMAccount(manager, account, sid); err != nil {
		return "", nil, err
	}
	if err = lockSCMAccountPassword(account); err != nil {
		return "", nil, err
	}
	if err = accountLogonRights(sid, false); err != nil {
		return "", nil, fmt.Errorf("grant service logon and restrict other logon types: %w", err)
	}
	grantedSID = sid
	machineDir, err := createSCMDirectory(machine, "GRGX", sid)
	if err != nil {
		return "", nil, fmt.Errorf("create protected machine directory: %w", err)
	}
	dirs = append(dirs, machineDir)
	var homeDir windows.Handle
	if strings.EqualFold(filepath.Dir(home), machine) {
		homeDir, err = createSCMDirectoryAt(machineDir, filepath.Base(home), "FA", sid)
	} else {
		homeDir, err = createSCMDirectory(home, "FA", sid)
	}
	if err != nil {
		return "", nil, fmt.Errorf("create protected agent home: %w", err)
	}
	dirs = append(dirs, homeDir)
	machineID, err := scmEntryID(dirs[0], true)
	if err != nil {
		return "", nil, err
	}
	homeID, err := scmEntryID(dirs[1], true)
	if err != nil {
		return "", nil, err
	}
	bin, err := openSCMDirectory(filepath.Dir(binary), 0, adminOwnsSCMFile)
	if err != nil {
		return "", nil, err
	}
	binID, err := scmEntryID(bin, true)
	windows.CloseHandle(bin)
	if err != nil {
		return "", nil, err
	}
	record := installRecord{
		Agent:   installAccount{Role: "agent", Name: account, SID: sid.String()},
		Machine: machineID, Home: home, HomeID: homeID, BinDir: binID,
	}
	if err := writeInstallRecord(dirs[0], record); err != nil {
		return "", nil, fmt.Errorf("write installation record: %w", err)
	}
	complete = true
	return password, sid, nil
}

func registerSCMAgent(manager *mgr.Mgr, settings scmAgentConfig, password string, rotate bool) (*mgr.Service, error) {
	service, err := manager.OpenService(scmAgent)
	if err == nil {
		defer service.Close()
		cfg, err := service.Config()
		if err != nil {
			return nil, err
		}
		if !rotate || cfg.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS ||
			!matchesSCMLocalAccount(cfg.ServiceStartName, settings.account) || cfg.BinaryPathName != settings.commandLine() {
			return nil, ErrForeignUnit
		}
	} else if !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil, err
	}

	if rotate {
		if err := resetSCMPassword(settings.account, password); err != nil {
			return nil, err
		}
	}
	if service != nil {
		secret, err := windows.UTF16FromString(password)
		if err != nil {
			return nil, err
		}
		defer clear(secret)
		if err := windows.ChangeServiceConfig(service.Handle, windows.SERVICE_NO_CHANGE, windows.SERVICE_NO_CHANGE,
			windows.SERVICE_NO_CHANGE, nil, nil, nil, nil, nil, &secret[0], nil); err != nil {
			return nil, fmt.Errorf("update the SCM password; retry service install to complete it: %w", err)
		}
		return manager.OpenService(scmAgent)
	}
	service, err = manager.CreateService(scmAgent, settings.binary, mgr.Config{
		DisplayName: "Agent Smith Agent", Description: "Reports and supervises self-hosted runners.",
		StartType: mgr.StartAutomatic, DelayedAutoStart: true, ErrorControl: mgr.ErrorNormal,
		ServiceStartName: settings.startName(), Password: password,
	}, settings.args()...)
	if err != nil {
		return nil, fmt.Errorf("register the agent with SCM: %w", err)
	}
	if err := configureSCMAgent(service, settings); err != nil {
		deleteErr := service.Delete()
		service.Close()
		return nil, errors.Join(err, deleteErr)
	}
	return service, nil
}

func configureSCMAgent(service *mgr.Service, settings scmAgentConfig) error {
	commandLine, err := windows.UTF16PtrFromString(settings.commandLine())
	if err != nil {
		return err
	}
	if err := windows.ChangeServiceConfig(service.Handle, windows.SERVICE_NO_CHANGE, windows.SERVICE_NO_CHANGE,
		windows.SERVICE_NO_CHANGE, commandLine, nil, nil, nil, nil, nil, nil); err != nil {
		return err
	}
	if err := setServiceEnvironment(settings.environment()); err != nil {
		return err
	}
	// Neither the heartbeat loop nor enrollment needs SeImpersonatePrivilege.
	privileges := append(windows.StringToUTF16("SeChangeNotifyPrivilege"), 0)
	required := &privileges[0]
	err = windows.ChangeServiceConfig2(service.Handle, windows.SERVICE_CONFIG_REQUIRED_PRIVILEGES_INFO, (*byte)(unsafe.Pointer(&required)))
	runtime.KeepAlive(privileges)
	if err != nil {
		return fmt.Errorf("restrict service privileges: %w", err)
	}
	if err := service.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: scmRestartFirst},
		{Type: mgr.ServiceRestart, Delay: scmRestartLater},
	}, 86400); err != nil {
		return err
	}
	return service.SetRecoveryActionsOnNonCrashFailures(true)
}

func enrollAndStartSCMAgent(service *mgr.Service, sid *windows.SID, joinURL string, allowHTTP bool, token string) (enrolled bool, err error) {
	return enrollAndStart(scmEnrollService{service}, func() error {
		return enrollSCMAgent(service, sid, joinURL, allowHTTP, token)
	})
}

// scmEnrollService drives the agent service for enrollAndStart.
type scmEnrollService struct{ service *mgr.Service }

func (s scmEnrollService) Running() (bool, error) {
	status, err := s.service.Query()
	if err != nil {
		return false, err
	}
	return status.State != svc.Stopped, nil
}

func (s scmEnrollService) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	status, err := waitSCMAgent(ctx, s.service, func(st svc.Status) bool { return st.State != svc.StartPending })
	if err != nil {
		return err
	}
	if status.State != svc.Stopped && status.State != svc.StopPending {
		if _, err := s.service.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return err
		}
	}
	_, err = waitSCMAgent(ctx, s.service, func(st svc.Status) bool { return st.State == svc.Stopped })
	return err
}

func (s scmEnrollService) Start() error {
	if err := s.service.Start(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	status, err := waitSCMAgent(ctx, s.service, func(st svc.Status) bool { return st.State == svc.Running || st.State == svc.Stopped })
	if err != nil {
		return err
	}
	if status.State == svc.Stopped {
		return fmt.Errorf("the agent service stopped during startup (Windows exit %d, agent exit %d)", status.Win32ExitCode, status.ServiceSpecificExitCode)
	}
	return nil
}

func (s scmEnrollService) SetRecovery(on bool) error {
	return s.service.SetRecoveryActionsOnNonCrashFailures(on)
}

func installedSCMBinary() (string, error) {
	expected, err := scmBinaryPath()
	if err != nil {
		return "", err
	}
	binary, err := os.Executable()
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(binary, expected) {
		return "", errors.New("install the verified agentsmith.exe under Program Files before registering the service")
	}
	if err := checkSCMBinaryACL(binary); err != nil {
		return "", fmt.Errorf("check installed executable security: %w", err)
	}
	return binary, nil
}

func scmBinaryPath() (string, error) {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "agentsmith", "agentsmith.exe"), nil
}

func createSCMDirectory(path, access string, sid *windows.SID) (windows.Handle, error) {
	parent, err := openSCMDirectoryFor(filepath.Dir(path), windows.FILE_APPEND_DATA, adminOwnsSCMFile, true)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(parent)
	return createSCMDirectoryAt(parent, filepath.Base(path), access, sid)
}

func createSCMDirectoryAt(parent windows.Handle, name, access string, sid *windows.SID) (windows.Handle, error) {
	sddl := "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;" // SYSTEM and elevated Administrators
	if access == "FA" {
		sddl += "OICI"
	}
	sddl += ";" + access + ";;;" + sid.String() + ")"
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return 0, err
	}
	return scopedSCMEntry(parent, name, windows.FILE_LIST_DIRECTORY|windows.FILE_WRITE_DATA|windows.FILE_APPEND_DATA|windows.DELETE,
		windows.FILE_CREATE, true, sd)
}

func setServiceEnvironment(env []string) error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, scmRegistryPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.SetStringsValue("Environment", env)
}

func waitSCMAgent(ctx context.Context, service *mgr.Service, done func(svc.Status) bool) (svc.Status, error) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		status, err := service.Query()
		if err != nil || done(status) {
			return status, err
		}
		select {
		case <-ctx.Done():
			return status, fmt.Errorf("waiting for the agent service: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func openSCMService(manager *mgr.Mgr, name string, access uint32) (*mgr.Service, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.OpenService(manager.Handle, p, access)
	if err != nil {
		return nil, err
	}
	return &mgr.Service{Name: name, Handle: handle}, nil
}

func connectSCMRead() (*mgr.Mgr, error) {
	handle, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, err
	}
	return &mgr.Mgr{Handle: handle}, nil
}

func probeSCMAgent() Probe {
	p := Probe{Manager: "scm", Name: scmAgent, System: true}
	manager, err := connectSCMRead()
	if err != nil {
		p.Detail = "could not connect to the Windows Service Control Manager"
		return p
	}
	defer manager.Disconnect()
	service, err := openSCMService(manager, scmAgent, windows.SERVICE_QUERY_STATUS)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return p
	}
	if err != nil {
		p.Detail = "could not query the Windows agent service"
		return p
	}
	defer service.Close()
	p.Installed = true
	status, err := service.Query()
	if err != nil {
		p.Detail = "could not query the Windows agent service status"
	}
	p.Running = status.State == svc.Running
	return p
}

func findSCMAgent() (*AgentUnit, error) {
	manager, err := connectSCMRead()
	if err != nil {
		return nil, err
	}
	defer manager.Disconnect()
	service, err := openSCMService(manager, scmAgent, windows.SERVICE_QUERY_CONFIG)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer service.Close()
	cfg, err := service.Config()
	if err != nil {
		return nil, err
	}
	expected, err := scmBinaryPath()
	if err != nil {
		return nil, err
	}
	account, local := lookupSCMLocalAccount(cfg.ServiceStartName)
	args, err := windows.DecomposeCommandLine(cfg.BinaryPathName)
	if err != nil || !local || len(args) != 3 || !strings.EqualFold(args[0], expected) ||
		cfg.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS || args[1] != "agent" || args[2] != "run" ||
		cfg.BinaryPathName != (scmAgentConfig{binary: args[0]}).commandLine() {
		return nil, ErrForeignUnit
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, scmRegistryPath, registry.QUERY_VALUE)
	if err != nil {
		return nil, err
	}
	defer key.Close()
	env, _, err := key.GetStringsValue("Environment")
	if err != nil || len(env) != 1 {
		return nil, ErrForeignUnit
	}
	home, ok := strings.CutPrefix(env[0], "AGENTSMITH_HOME=")
	if !ok || !validPath(home) {
		return nil, ErrForeignUnit
	}
	return &AgentUnit{Manager: "scm", System: true, Binary: args[0], Home: home, Account: (scmAgentConfig{account: account}).startName()}, nil
}

func lookupSCMLocalAccount(principal string) (string, bool) {
	if account, ok := localSCMAccount(principal, ""); ok {
		return account, true
	}
	computer, err := windows.ComputerName()
	if err != nil {
		return "", false
	}
	return localSCMAccount(principal, computer)
}

func matchesSCMLocalAccount(principal, expected string) bool {
	account, local := lookupSCMLocalAccount(principal)
	return local && strings.EqualFold(account, expected)
}
