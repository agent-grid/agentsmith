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

// Elevated metadata checks compare owners against the SCM-configured agent account.
func stateWindowsIdentity() (windowsStateIdentity, error) {
	user, err := windowsAgentSID()
	if err != nil {
		return windowsStateIdentity{}, err
	}
	identity := windowsStateIdentity{agent: user, owner: user}
	elevated, err := windowsElevated(user)
	if err != nil {
		return windowsStateIdentity{}, err
	}
	if !elevated {
		return identity, nil
	}
	agent, err := installedWindowsAgentSID()
	if err != nil {
		return windowsStateIdentity{}, fmt.Errorf("read installed agent account: %w", err)
	}
	identity.agent = agent
	if user != agent && user != windowsSystemSID {
		identity.owner = windowsAdministratorsSID
	}
	return identity, nil
}

// ElevatedWindows reports whether the process is elevated or runs as SYSTEM.
func ElevatedWindows() (bool, error) {
	user, err := windowsAgentSID()
	if err != nil {
		return false, err
	}
	return windowsElevated(user)
}

func windowsElevated(user string) (bool, error) {
	if user == windowsSystemSID {
		return true, nil
	}
	var elevated, size uint32
	err := windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenElevation,
		(*byte)(unsafe.Pointer(&elevated)), uint32(unsafe.Sizeof(elevated)), &size)
	if err != nil {
		return false, fmt.Errorf("read agent token elevation: %w", err)
	}
	return elevated != 0, nil
}

// InstalledWindowsAgentSID is the SID of the agent service's logon account,
// which an elevated admin-pipe client requires of the pipe's server.
func InstalledWindowsAgentSID() (string, error) { return installedWindowsAgentSID() }

// TODO: Read the recorded agent SID from install.json once service install writes it (§3.6).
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
