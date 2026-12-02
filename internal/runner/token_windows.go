package runner

import (
	"errors"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var createRestricted = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")

// Filter a broker-supplied account token, never a copy of the agent token.
// The returned primary token belongs to the caller.
func restrictedAccount(root string) (windows.Token, error) {
	account, err := accountToken(root)
	if err != nil {
		return 0, err
	}
	defer account.Close()
	return reduceAccount(account)
}
func reduceAccount(account windows.Token) (windows.Token, error) {
	self := windows.GetCurrentProcessToken()
	caller, err := self.GetTokenUser()
	if err != nil {
		return 0, err
	}
	user, err := account.GetTokenUser()
	if err != nil {
		return 0, err
	}
	if caller.User.Sid.Equals(user.User.Sid) || tokenEUID(account) == 0 {
		return 0, errors.New("runner needs a distinct non-admin account")
	}
	groups, err := account.GetTokenGroups()
	if err != nil {
		return 0, err
	}
	var deny []windows.SIDAndAttributes
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID || g.Sid.IsWellKnown(windows.WinServiceSid) || strings.HasPrefix(g.Sid.String(), "S-1-5-80-") {
			deny = append(deny, windows.SIDAndAttributes{Sid: g.Sid})
		}
	}
	restricting := []windows.SIDAndAttributes{{Sid: user.User.Sid}}
	for _, kind := range []windows.WELL_KNOWN_SID_TYPE{windows.WinWorldSid, windows.WinBuiltinUsersSid, windows.WinAuthenticatedUserSid} {
		sid, err := windows.CreateWellKnownSid(kind)
		if err != nil {
			return 0, err
		}
		restricting = append(restricting, windows.SIDAndAttributes{Sid: sid})
	}
	var token windows.Token
	ok, _, err := createRestricted.Call(uintptr(account), 1, uintptr(len(deny)), uintptr(unsafe.Pointer(unsafe.SliceData(deny))), 0, 0, uintptr(len(restricting)), uintptr(unsafe.Pointer(&restricting[0])), uintptr(unsafe.Pointer(&token)))
	if ok == 0 {
		return 0, err
	}
	if err := lowerIntegrity(token, self); err != nil {
		token.Close()
		return 0, err
	}
	if err := validateRunnerToken(token); err != nil {
		token.Close()
		return 0, err
	}
	return token, nil
}
func lowerIntegrity(token, agent windows.Token) error {
	agentIL, err := integrity(agent)
	if err != nil {
		return err
	}
	current, err := integrity(token)
	if err != nil {
		return err
	}
	if current < agentIL {
		return nil
	}
	label := windows.WELL_KNOWN_SID_TYPE(windows.WinLowLabelSid)
	if agentIL > 0x2000 {
		label = windows.WinMediumLabelSid
	}
	sid, err := windows.CreateWellKnownSid(label)
	if err != nil {
		return err
	}
	level := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: sid, Attributes: windows.SE_GROUP_INTEGRITY}}
	return windows.SetTokenInformation(token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&level)), level.Size())
}
