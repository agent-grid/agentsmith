package service

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

var (
	netapi                            = windows.NewLazySystemDLL("netapi32.dll")
	netUserAdd                        = netapi.NewProc("NetUserAdd")
	netUserSetInfo                    = netapi.NewProc("NetUserSetInfo")
	netUserDel                        = netapi.NewProc("NetUserDel")
	netUserGetLocalGroups             = netapi.NewProc("NetUserGetLocalGroups")
	dsRoleGetPrimaryDomainInformation = netapi.NewProc("DsRoleGetPrimaryDomainInformation")
	dsRoleFreeMemory                  = netapi.NewProc("DsRoleFreeMemory")
	advapi                            = windows.NewLazySystemDLL("advapi32.dll")
	lsaOpenPolicy                     = advapi.NewProc("LsaOpenPolicy")
	lsaAddAccountRights               = advapi.NewProc("LsaAddAccountRights")
	lsaRemoveAccountRights            = advapi.NewProc("LsaRemoveAccountRights")
	lsaClose                          = advapi.NewProc("LsaClose")
	lsaNtStatusToWinError             = advapi.NewProc("LsaNtStatusToWinError")
)

const accountMissing = windows.Errno(2221) // NERR_UserNotFound

type localUserInfo1 struct {
	name, password         *uint16
	passwordAge, privilege uint32
	home, comment          *uint16
	flags                  uint32
	script                 *uint16
}

func checkLocalSAM() error {
	var role *uint32
	status, _, _ := dsRoleGetPrimaryDomainInformation.Call(0, 1, uintptr(unsafe.Pointer(&role)))
	if status != 0 {
		return fmt.Errorf("verify local account database: %w", windows.Errno(status))
	}
	defer dsRoleFreeMemory.Call(uintptr(unsafe.Pointer(role)))
	if role == nil || *role >= 4 {
		return errors.New("install the agent on a Windows machine with a local account database")
	}
	return nil
}

func randomSCMPassword() (string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	// The fixed characters meet Windows password complexity requirements.
	return "Aa9!" + base64.RawURLEncoding.EncodeToString(random[:]), nil
}

func createSCMAccount(account string) (string, error) {
	password, err := randomSCMPassword()
	if err != nil {
		return "", err
	}
	name, _ := windows.UTF16PtrFromString(account)
	secret, _ := windows.UTF16FromString(password)
	defer clear(secret)
	info := localUserInfo1{
		name: name, password: &secret[0], privilege: 1, // USER_PRIV_USER
		flags: 0x0200 | 0x10000, // UF_NORMAL_ACCOUNT | UF_DONT_EXPIRE_PASSWD
	}
	status, _, _ := netUserAdd.Call(0, 1, uintptr(unsafe.Pointer(&info)), 0)
	if status != 0 {
		return "", fmt.Errorf("create dedicated local account: %w", windows.Errno(status))
	}
	return password, nil
}

func resetSCMPassword(account, password string) error {
	name, _ := windows.UTF16PtrFromString(account)
	secret, err := windows.UTF16FromString(password)
	if err != nil {
		return err
	}
	defer clear(secret)
	value := &secret[0] // USER_INFO_1003 has one LPWSTR field.
	status, _, _ := netUserSetInfo.Call(0, uintptr(unsafe.Pointer(name)), 1003, uintptr(unsafe.Pointer(&value)), 0)
	if status != 0 {
		return fmt.Errorf("rotate the dedicated service account password: %w", windows.Errno(status))
	}
	return nil
}

// NetUserSetInfo level 1008 sets USER_INFO_1008 flags. NetUserAdd ignores
// UF_PASSWD_CANT_CHANGE, so set it in a separate call before registration.
func lockSCMAccountPassword(account string) error {
	name, _ := windows.UTF16PtrFromString(account)
	flags := uint32(0x0200 | 0x10000 | 0x0040) // NORMAL_ACCOUNT | DONT_EXPIRE_PASSWD | PASSWD_CANT_CHANGE
	status, _, _ := netUserSetInfo.Call(0, uintptr(unsafe.Pointer(name)), 1008, uintptr(unsafe.Pointer(&flags)), 0)
	if status != 0 {
		return fmt.Errorf("restrict service account password changes: %w", windows.Errno(status))
	}
	return nil
}

func deleteSCMAccount(account string) error {
	name, _ := windows.UTF16PtrFromString(account)
	status, _, _ := netUserDel.Call(0, uintptr(unsafe.Pointer(name)))
	if status != 0 {
		return windows.Errno(status)
	}
	return nil
}

func localAccountSID(account string) (*windows.SID, error) {
	name, _ := windows.UTF16PtrFromString(account)
	var info *byte
	if err := windows.NetUserGetInfo(nil, name, 0, &info); err != nil {
		return nil, err
	}
	defer windows.NetApiBufferFree(info)
	computer, err := windows.ComputerName()
	if err != nil {
		return nil, err
	}
	sid, domain, kind, err := windows.LookupSID("", computer+"\\"+account)
	if err != nil || kind != windows.SidTypeUser || !strings.EqualFold(domain, computer) {
		return nil, errors.New("service account must be a dedicated local user")
	}
	// The built-in Administrator and Guest remain special even when renamed.
	if rid := sid.SubAuthority(uint32(sid.SubAuthorityCount()) - 1); rid < 1000 {
		return nil, errors.New("service account must be a dedicated local user")
	}
	return sid, nil
}

func restrictedAccountGroups(account string) (bool, bool, error) {
	name, _ := windows.UTF16PtrFromString(account)
	var groups **uint16
	var count, total uint32
	// LG_INCLUDE_INDIRECT asks for nested membership as well.
	status, _, _ := netUserGetLocalGroups.Call(0, uintptr(unsafe.Pointer(name)), 0, 1,
		uintptr(unsafe.Pointer(&groups)), 0xffffffff, uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&total)))
	if groups != nil {
		defer windows.NetApiBufferFree((*byte)(unsafe.Pointer(groups)))
	}
	if status != 0 || count != total {
		return false, false, errors.New("cannot enumerate local group membership")
	}
	for _, group := range unsafe.Slice(groups, count) {
		sid, _, _, err := windows.LookupSID("", windows.UTF16PtrToString(group))
		if err != nil {
			return false, false, err
		}
		switch sid.String() {
		// SPEC §3.6's refusal list. internal/runner/jobtoken.go holds the same
		// SIDs as privilegedGroups, for the job token: change both together.
		case "S-1-5-32-544":
			return true, false, nil
		case "S-1-5-32-555":
			return false, true, nil
		case "S-1-5-32-548", "S-1-5-32-549", "S-1-5-32-550", "S-1-5-32-551", "S-1-5-32-556", "S-1-5-32-578", "S-1-5-32-580":
			return false, false, errors.New("the service account belongs to a privileged local group")
		}
	}
	return false, false, nil
}

type lsaObjectAttributes struct {
	length            uint32
	root, name        uintptr
	attributes        uint32
	security, quality uintptr
}

type lsaUnicodeString struct {
	length, capacity uint16
	buffer           *uint16
}

func accountLogonRights(sid *windows.SID, remove bool) error {
	attrs := lsaObjectAttributes{length: uint32(unsafe.Sizeof(lsaObjectAttributes{}))}
	const policyAccess = 0x0800 | 0x0010 // POLICY_LOOKUP_NAMES | POLICY_CREATE_ACCOUNT
	var policy windows.Handle
	status, _, _ := lsaOpenPolicy.Call(0, uintptr(unsafe.Pointer(&attrs)), policyAccess, uintptr(unsafe.Pointer(&policy)))
	if status != 0 {
		return lsaError(status)
	}
	defer lsaClose.Call(uintptr(policy))
	var rights []lsaUnicodeString
	for _, right := range []string{"SeServiceLogonRight", "SeDenyInteractiveLogonRight", "SeDenyRemoteInteractiveLogonRight", "SeDenyNetworkLogonRight"} {
		text, _ := windows.UTF16FromString(right)
		rights = append(rights, lsaUnicodeString{uint16((len(text) - 1) * 2), uint16(len(text) * 2), &text[0]})
	}
	if remove {
		status, _, _ = lsaRemoveAccountRights.Call(uintptr(policy), uintptr(unsafe.Pointer(sid)), 0, uintptr(unsafe.Pointer(&rights[0])), uintptr(len(rights)))
	} else {
		status, _, _ = lsaAddAccountRights.Call(uintptr(policy), uintptr(unsafe.Pointer(sid)), uintptr(unsafe.Pointer(&rights[0])), uintptr(len(rights)))
	}
	if status != 0 {
		return lsaError(status)
	}
	return nil
}

func lsaError(status uintptr) error {
	code, _, _ := lsaNtStatusToWinError.Call(status)
	return windows.Errno(code)
}

// verifySCMAccount fails closed if either SCM or the installer cannot
// determine which account owns an existing runner.
func verifySCMAccount(manager *mgr.Mgr, account string, sid *windows.SID) error {
	return checkSCMAccount(sid.String(), func() (bool, bool, error) {
		return restrictedAccountGroups(account)
	}, func() ([]string, error) { return observedRunnerAccounts(manager) })
}

// observedRunnerAccounts returns the SIDs that observed runners run as: the
// logon account of every actions.runner.* service that is not LocalSystem,
// and the owner of every live Runner.Listener.exe.
func observedRunnerAccounts(manager *mgr.Mgr) ([]string, error) {
	names, err := manager.ListServices()
	if err != nil {
		return nil, err
	}
	var accounts []string
	for _, name := range names {
		if !strings.HasPrefix(strings.ToLower(name), "actions.runner.") {
			continue
		}
		service, err := openSCMService(manager, name, windows.SERVICE_QUERY_CONFIG)
		if err != nil {
			return nil, runnerServiceError(name, "cannot be opened", err)
		}
		cfg, err := service.Config()
		service.Close()
		if err != nil {
			return nil, runnerServiceError(name, "has no readable configuration", err)
		}
		if strings.EqualFold(cfg.ServiceStartName, "LocalSystem") {
			continue
		}
		principal := cfg.ServiceStartName
		if local, ok := strings.CutPrefix(principal, `.\`); ok {
			computer, err := windows.ComputerName()
			if err != nil {
				return nil, fmt.Errorf("the computer name: %w", err)
			}
			principal = computer + `\` + local
		}
		owner, _, _, err := windows.LookupSID("", principal)
		if err != nil {
			return nil, runnerServiceError(name, "logs on as an account that does not resolve (deleted?)", err)
		}
		accounts = append(accounts, owner.String())
	}
	return observedListenerAccounts(accounts)
}

func observedListenerAccounts(accounts []string) ([]string, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if !strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), "Runner.Listener.exe") {
			continue
		}
		sid, err := listenerOwner(entry.ProcessID)
		if err != nil {
			return nil, fmt.Errorf("Runner.Listener.exe (pid %d) has no readable owner: %w", entry.ProcessID, err)
		}
		if sid != nil {
			accounts = append(accounts, sid.String())
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, err
	}
	return accounts, nil
}

func listenerOwner(pid uint32) (*windows.SID, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil, nil // the listener has exited
	}
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return nil, err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid, nil
}
