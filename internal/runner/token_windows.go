package runner

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

var createRestricted = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")

// Open the runner host's own primary token before locking down its DACL.
// The agent service never opens or receives this token.
var hostPrimary windows.Token

func restrictedAccount() (windows.Token, error) {
	if !insideHost() || hostPrimary == 0 {
		return 0, errors.New("runner host token unavailable")
	}
	return reduceAccount(hostPrimary)
}
func reduceAccount(account windows.Token) (windows.Token, error) {
	self := windows.GetCurrentProcessToken()
	agent, err := scmIdentity(agentService)
	if err != nil {
		return 0, err
	}
	user, err := account.GetTokenUser()
	if err != nil {
		return 0, err
	}
	if agent.sid.Equals(user.User.Sid) || tokenEUID(account) == 0 {
		return 0, errors.New("runner needs a distinct non-admin account")
	}
	groups, err := account.GetTokenGroups()
	if err != nil {
		return 0, err
	}
	var deny []windows.SIDAndAttributes
	for _, g := range groups.AllGroups() {
		if denyJobGroup(g) {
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
	// DISABLE_MAX_PRIVILEGE leaves SeChangeNotifyPrivilege in the token.
	// Supply the complete deletion list, including disabled privileges.
	info, err := tokenInfo(account, windows.TokenPrivileges)
	if err != nil {
		return 0, err
	}
	privileges := (*windows.Tokenprivileges)(unsafe.Pointer(&info[0])).AllPrivileges()
	var token windows.Token
	ok, _, err := createRestricted.Call(uintptr(account), 0, uintptr(len(deny)), uintptr(unsafe.Pointer(unsafe.SliceData(deny))), uintptr(len(privileges)), uintptr(unsafe.Pointer(unsafe.SliceData(privileges))), uintptr(len(restricting)), uintptr(unsafe.Pointer(&restricting[0])), uintptr(unsafe.Pointer(&token)))
	if ok == 0 {
		return 0, err
	}
	if err := lowerIntegrity(token, self); err != nil {
		token.Close()
		return 0, err
	}
	if err := setObjectDefaults(token, "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;"+user.User.Sid.String()+")"); err != nil {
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
	if agentIL <= 0x2000 {
		return errors.New("runner host must run above Medium integrity")
	}
	sid, err := windows.CreateWellKnownSid(windows.WinMediumLabelSid)
	if err != nil {
		return err
	}
	level := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: sid, Attributes: windows.SE_GROUP_INTEGRITY}}
	return windows.SetTokenInformation(token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&level)), level.Size())
}

func setObjectDefaults(t windows.Token, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetTokenInformation(t, windows.TokenDefaultDacl, (*byte)(unsafe.Pointer(&acl)), uint32(unsafe.Sizeof(acl)))
}

func denyJobGroup(g windows.SIDAndAttributes) bool {
	return g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID || g.Sid.IsWellKnown(windows.WinServiceSid) || strings.HasPrefix(g.Sid.String(), "S-1-5-80-")
}

// runnerEUID maps any privileged or indeterminate token to the keeper's root
// refusal. Group enumeration includes UAC's deny-only Administrators SID.
func runnerEUID() int {
	return tokenEUID(windows.GetCurrentProcessToken())
}
func tokenEUID(t windows.Token) int {
	user, err := t.GetTokenUser()
	if err != nil || user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return 0
	}
	var elevated, n uint32
	if windows.GetTokenInformation(t, windows.TokenElevation, (*byte)(unsafe.Pointer(&elevated)), 4, &n) != nil || elevated != 0 {
		return 0
	}
	groups, err := t.GetTokenGroups()
	if err != nil {
		return 0
	}
	for _, g := range groups.AllGroups() {
		if g.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			return 0
		}
	}
	// A privilege counts even when disabled: its holder can enable it.
	var size uint32
	if windows.GetTokenInformation(t, windows.TokenPrivileges, nil, 0, &size) != windows.ERROR_INSUFFICIENT_BUFFER || size < 4 {
		return 0
	}
	data := make([]byte, size)
	if windows.GetTokenInformation(t, windows.TokenPrivileges, &data[0], size, &size) != nil {
		return 0
	}
	held := (*windows.Tokenprivileges)(unsafe.Pointer(&data[0])).AllPrivileges()
	for _, name := range []string{"SeDebugPrivilege", "SeTcbPrivilege", "SeBackupPrivilege", "SeRestorePrivilege", "SeTakeOwnershipPrivilege", "SeLoadDriverPrivilege", "SeCreateTokenPrivilege", "SeAssignPrimaryTokenPrivilege"} {
		ptr, _ := windows.UTF16PtrFromString(name)
		var luid windows.LUID
		if windows.LookupPrivilegeValue(nil, ptr, &luid) != nil {
			return 0
		}
		for _, p := range held {
			if p.Luid == luid {
				return 0
			}
		}
	}
	return -1
}

func tokenInfo(t windows.Token, class uint32) ([]byte, error) {
	var n uint32
	if err := windows.GetTokenInformation(t, class, nil, 0, &n); err != windows.ERROR_INSUFFICIENT_BUFFER || n == 0 {
		return nil, errors.New("token information unavailable")
	}
	data := make([]byte, n)
	err := windows.GetTokenInformation(t, class, &data[0], n, &n)
	return data, err
}
func integrity(t windows.Token) (uint32, error) {
	b, err := tokenInfo(t, windows.TokenIntegrityLevel)
	if err != nil {
		return 0, err
	}
	sid := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&b[0])).Label.Sid
	if sid == nil || !sid.IsValid() || sid.SubAuthorityCount() != 1 {
		return 0, errors.New("invalid token integrity label")
	}
	return sid.SubAuthority(0), nil
}
func validateRunnerToken(token windows.Token) error {
	agent := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	service, err := scmIdentity(agentService)
	if err != nil {
		return err
	}
	r, err := token.IsRestricted()
	if err != nil {
		return err
	}
	lower, err := integrity(token)
	if err != nil {
		return err
	}
	higher, err := integrity(agent)
	if err != nil {
		return err
	}
	if lower != 0x2000 || !isolatedAccount(user.User.Sid.Equals(service.sid), tokenEUID(token) == 0, r, lower, higher) {
		return errors.New("unsafe runner account token")
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return err
	}
	for _, g := range groups.AllGroups() {
		if denyJobGroup(g) && g.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY == 0 {
			return errors.New("runner token contains an active service or logon SID")
		}
	}
	b, err := tokenInfo(token, windows.TokenPrivileges)
	if err != nil {
		return err
	}
	if (*windows.Tokenprivileges)(unsafe.Pointer(&b[0])).PrivilegeCount != 0 {
		return errors.New("runner token retains privileges")
	}
	return nil
}

// Windows assigns S-1-5-80 service SIDs from the upper-case UTF-16LE
// service name. This also works on an observe-only installation, before
// SCM has a runner service for LookupAccountName to resolve.
func runnerHostServiceSID() string {
	name := utf16.Encode([]rune(strings.ToUpper(runnerService)))
	raw := make([]byte, 2*len(name))
	for i, c := range name {
		binary.LittleEndian.PutUint16(raw[2*i:], c)
	}
	digest := sha1.Sum(raw)
	sid := "S-1-5-80"
	for i := 0; i < len(digest); i += 4 {
		sid += fmt.Sprintf("-%d", binary.LittleEndian.Uint32(digest[i:]))
	}
	return sid
}

func ProtectAgentProcess() error {
	level, err := integrity(windows.GetCurrentProcessToken())
	if err != nil {
		return err
	}
	// Use High on service objects so elevated admin clients can verify
	// peer identity. Medium CI jobs are denied both reads and writes.
	labelLevel := min(level, uint32(0x3000))
	peer := ""
	var token windows.Token
	if err = windows.OpenProcessToken(windows.CurrentProcess(), windows.WRITE_DAC|windows.WRITE_OWNER|windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	// Protect high-integrity descendants (including the registration shell,
	// PowerShell and Listener) from startup. Their inherited token default
	// DACL grants the service logon SID, which is deny-only in every job.
	if insideService, err := svc.IsWindowsService(); err != nil {
		return err
	} else if insideService {
		if level <= 0x2000 {
			return errors.New("service must run above Medium integrity")
		}
		agent, err := scmServiceIdentity(agentService, false)
		if err != nil {
			return err
		}
		self, err := token.GetTokenUser()
		if err != nil {
			return err
		}
		if self.User.Sid.Equals(agent.sid) {
			peer = runnerHostServiceSID()
		} else {
			peer = agent.sid.String()
		}
		groups, err := token.GetTokenGroups()
		if err != nil {
			return err
		}
		var logon string
		for _, g := range groups.AllGroups() {
			if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
				logon = g.Sid.String()
				break
			}
		}
		if logon == "" {
			return errors.New("missing service logon SID")
		}
		if err := setObjectDefaults(token, "D:P(D;;WDWO;;;OW)(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;"+logon+")"); err != nil {
			return err
		}
	}
	for _, object := range []struct {
		handle windows.Handle
		query  uint32
	}{
		{windows.Handle(token), windows.TOKEN_QUERY}, {windows.CurrentProcess(), windows.PROCESS_QUERY_LIMITED_INFORMATION},
	} {
		rights := "D:P(D;;WDWO;;;OW)(A;;GA;;;SY)(A;;GA;;;BA)"
		if peer != "" {
			rights += fmt.Sprintf("(A;;0x%x;;;%s)", object.query, peer)
		}
		sd, err := windows.SecurityDescriptorFromString(rights + fmt.Sprintf("S:(ML;;NRNW;;;S-1-16-%d)", labelLevel))
		if err != nil {
			return err
		}
		dacl, _, err := sd.DACL()
		if err != nil {
			return err
		}
		label, _, err := sd.SACL()
		if err != nil {
			return err
		}
		if err := windows.SetSecurityInfo(object.handle, windows.SE_KERNEL_OBJECT, windows.PROTECTED_DACL_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION, nil, nil, dacl, label); err != nil {
			return err
		}
	}
	return nil
}
