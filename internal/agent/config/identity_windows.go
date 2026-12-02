//go:build windows

package config

import (
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

type windowsStateIdentity struct {
	agent string
	owner string
}

// Elevated writers use the account configured in SCM for the agent ACE.
// They create state as Administrators (or SYSTEM) without impersonating it.
func stateWindowsIdentity() (windowsStateIdentity, error) {
	user, err := windowsAgentSID()
	if err != nil {
		return windowsStateIdentity{}, err
	}
	identity := windowsStateIdentity{agent: user, owner: user}
	var elevated, size uint32
	err = windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenElevation,
		(*byte)(unsafe.Pointer(&elevated)), uint32(unsafe.Sizeof(elevated)), &size)
	if err != nil {
		return windowsStateIdentity{}, fmt.Errorf("read agent token elevation: %w", err)
	}
	if elevated == 0 && user != windowsSystemSID {
		return identity, nil
	}
	agent, err := installedWindowsAgentSID()
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return identity, nil
	}
	if err != nil {
		return windowsStateIdentity{}, fmt.Errorf("read installed agent account: %w", err)
	}
	identity.agent = agent
	if user != agent && user != windowsSystemSID {
		identity.owner = windowsAdministratorsSID
	}
	return identity, nil
}

func installedWindowsAgentSID() (string, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return "", err
	}
	defer windows.CloseServiceHandle(scm)
	handle, err := windows.OpenService(scm, windows.StringToUTF16Ptr("agentsmith-agent"), windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		return "", err
	}
	service := &mgr.Service{Handle: handle}
	defer service.Close()
	cfg, err := service.Config()
	if err != nil {
		return "", err
	}
	account := cfg.ServiceStartName
	if account == "" {
		return "", errors.New("installed service has no logon account")
	}
	if local, ok := strings.CutPrefix(account, `.\`); ok {
		// SCM accepts .\user. LookupAccountName needs a qualified
		// name to avoid resolving a same-named domain account.
		var computer [256]uint16
		n := uint32(len(computer))
		if err := windows.GetComputerName(&computer[0], &n); err != nil {
			return "", err
		}
		account = windows.UTF16ToString(computer[:n]) + `\` + local
	}
	sid, _, accountType, err := windows.LookupSID("", account)
	if err != nil {
		return "", err
	}
	if accountType != windows.SidTypeUser || sid == nil || !sid.IsValid() {
		return "", errors.New("installed service logon account has no valid user SID")
	}
	value := sid.String()
	if value == "" {
		return "", errors.New("could not read installed service logon SID")
	}
	return value, nil
}
