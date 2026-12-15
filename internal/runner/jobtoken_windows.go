package runner

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/windows"
)

const disableMaxPrivilege = 0x1 // DISABLE_MAX_PRIVILEGE

var (
	procCreateRestrictedToken = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")
	procLookupPrivilegeNameW  = windows.NewLazySystemDLL("advapi32.dll").NewProc("LookupPrivilegeNameW")
)

// jobtoken.go restates these Windows values so that Linux CI can test the
// rules. One that differs from x/sys's fails the Windows build here.
var _ = [1]struct{}{}[(groupEnabled^windows.SE_GROUP_ENABLED)|(groupDenyOnly^windows.SE_GROUP_USE_FOR_DENY_ONLY)|(groupLogonID^windows.SE_GROUP_LOGON_ID)|(fileTypeDisk^windows.FILE_TYPE_DISK)|(fileTypeChar^windows.FILE_TYPE_CHAR)]

// during names the step a Windows call failed in. errors.Is still finds the
// Windows error.
func during(step string, err error) error { return fmt.Errorf("job token: %s: %w", step, err) }

// tokenInformation reads one information class into a buffer large enough
// for the fixed part of any class, so a short answer is still a whole struct.
func tokenInformation(t windows.Token, class uint32) ([]byte, error) {
	var n uint32
	if err := windows.GetTokenInformation(t, class, nil, 0, &n); err != windows.ERROR_INSUFFICIENT_BUFFER {
		return nil, errors.New("job token: token information is unavailable")
	}
	buf := make([]byte, max(n, 64))
	if err := windows.GetTokenInformation(t, class, &buf[0], n, &n); err != nil {
		return nil, during("read token information", err)
	}
	return buf, nil
}

// readToken reads what the job token rules look at.
func readToken(t windows.Token) (tokenView, error) {
	var view tokenView
	groups, err := t.GetTokenGroups()
	if err != nil {
		return view, during("read the token's groups", err)
	}
	for _, g := range groups.AllGroups() {
		sid := g.Sid.String()
		if sid == "" {
			return view, errors.New("job token: a group SID is unreadable")
		}
		view.groups = append(view.groups, tokenGroup{sid: sid, attributes: g.Attributes})
	}
	held, err := tokenInformation(t, windows.TokenPrivileges)
	if err != nil {
		return view, err
	}
	for _, p := range (*windows.Tokenprivileges)(unsafe.Pointer(&held[0])).AllPrivileges() {
		name := make([]uint16, 64)
		n := uint32(len(name))
		if ok, _, err := procLookupPrivilegeNameW.Call(0, uintptr(unsafe.Pointer(&p.Luid)), uintptr(unsafe.Pointer(&name[0])), uintptr(unsafe.Pointer(&n))); ok == 0 {
			return view, during("name a privilege of the token", err)
		}
		view.privileges = append(view.privileges, windows.UTF16ToString(name))
	}
	label, err := tokenInformation(t, windows.TokenIntegrityLevel)
	if err != nil {
		return view, err
	}
	// The level comes from the SID's string form, which Windows copies out.
	// (*SID).SubAuthorityCount and SubAuthority instead turn an address the
	// system returns into a Go pointer. This SID sits in a Go buffer, so that
	// address points into the Go heap with nothing to vouch for it, and the
	// pointer checks that -race turns on stop the program there (#237).
	view.integrity, err = integrityRID((*windows.Tokenmandatorylabel)(unsafe.Pointer(&label[0])).Label.Sid.String())
	return view, err
}

// TOKEN_DEFAULT_DACL contains one pointer, including on Windows/arm64.
type jobTokenDefaultDACL struct{ DACL *windows.ACL }

// A restricted token copies the source's default DACL unchanged. The host's
// DACL grants service-only SIDs, which a job holds deny-only: carrying that
// DACL into the job prevents it from opening its own process and token.
// Change only the derived token's defaults, never the host's object DACLs.
func setJobDefaultDACL(token windows.Token) error {
	sd, err := jobTokenSecurity(token)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return during("read the job default DACL", err)
	}
	info := jobTokenDefaultDACL{acl}
	err = windows.SetTokenInformation(token, windows.TokenDefaultDacl, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	runtime.KeepAlive(sd)
	if err != nil {
		return during("set the job default DACL", err)
	}
	return checkJobDefaultDACL(token)
}

func jobTokenSecurity(token windows.Token) (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, during("read the job token user", err)
	}
	sddl := "D:(A;;GA;;;SY)"
	if !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		sddl += "(A;;GA;;;" + user.User.Sid.String() + ")"
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, during("build the job token DACL", err)
	}
	return sd, nil
}

// Read back the actual default DACL. Reject null, extra, duplicate, deny,
// inherited or partial-access entries rather than trusting the set call.
func checkJobDefaultDACL(token windows.Token) error {
	buf, err := tokenInformation(token, windows.TokenDefaultDacl)
	if err != nil {
		return err
	}
	acl := (*jobTokenDefaultDACL)(unsafe.Pointer(&buf[0])).DACL
	err = checkJobDACL(token, acl, windows.GENERIC_ALL)
	runtime.KeepAlive(buf)
	return err
}

func checkJobDACL(token windows.Token, acl *windows.ACL, fullAccess uint32) error {
	user, err := token.GetTokenUser()
	if err != nil {
		return during("read the job token user", err)
	}
	want := map[string]bool{"S-1-5-18": true, user.User.Sid.String(): true}
	bad := errors.New("job token: unexpected job DACL")
	if acl == nil || int(acl.AceCount) != len(want) {
		return bad
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		sid, kind, flags, mask, err := platform.WindowsBasicACE(acl, i)
		if err != nil {
			return during("read a job default DACL entry", err)
		}
		if !want[sid] || kind != windows.ACCESS_ALLOWED_ACE_TYPE || flags != 0 || mask != fullAccess {
			return bad
		}
		delete(want, sid)
	}
	return nil
}

// newJobToken derives the job token from the runner host's own token: no
// privilege but SeChangeNotifyPrivilege, the service-only groups deny-only,
// and Medium integrity set on the token itself. It returns the token only
// after reading those back from it. The caller closes it.
//
// The token is only as good as the host's lockdown (SPEC §3.6, Service
// identity and lockdown). A job runs as the host's own account, so the
// DACLs and labels on the host's process and token are what keep it out, and
// this refuses a process that is not the runner host service or whose token
// does not carry the lockdown label. The rest of lockdown is the host's.
func newJobToken() (windows.Token, error) {
	hostSID := serviceSID(runnerHostService)
	return deriveJobToken(func(source tokenView, label string) error { return checkRunnerHost(source, label, hostSID) })
}

// deriveJobToken is newJobToken with the test of the source token as a
// parameter. Tests on a machine without the service pass their own.
func deriveJobToken(checkSource func(source tokenView, label string) error) (windows.Token, error) {
	// CreateRestrictedToken gives the new handle the access of its source:
	// enough to set the level and to start a process, and no more.
	var source windows.Token
	access := uint32(windows.TOKEN_DUPLICATE | windows.TOKEN_ASSIGN_PRIMARY | windows.TOKEN_QUERY | windows.TOKEN_ADJUST_DEFAULT | windows.READ_CONTROL)
	if err := windows.OpenProcessToken(windows.CurrentProcess(), access, &source); err != nil {
		return 0, during("open own token", err)
	}
	defer source.Close()
	view, err := readToken(source)
	if err != nil {
		return 0, err
	}
	label, err := windows.GetSecurityInfo(windows.Handle(source), windows.SE_KERNEL_OBJECT, windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return 0, during("read the label of own token", err)
	}
	if err := checkSource(view, label.String()); err != nil {
		return 0, err
	}
	deny, err := jobTokenDenyOnly(view, jobTokenKeepsLogonSID)
	if err != nil {
		return 0, err
	}
	sids := make([]windows.SIDAndAttributes, len(deny))
	for i, sid := range deny {
		if sids[i].Sid, err = windows.StringToSid(sid); err != nil {
			return 0, during("convert the SID "+sid, err)
		}
	}
	var restricted windows.Token
	ok, _, err := procCreateRestrictedToken.Call(uintptr(source), disableMaxPrivilege, uintptr(len(sids)), uintptr(unsafe.Pointer(unsafe.SliceData(sids))), 0, 0, 0, 0, uintptr(unsafe.Pointer(&restricted)))
	if ok == 0 {
		return 0, during("CreateRestrictedToken", err)
	}
	defer restricted.Close()
	// The token object's DACL and its default DACL are different things.
	// Make the final token object with job permissions too, without asking
	// for WRITE_DAC on the locked-down host token or changing that object.
	sd, err := jobTokenSecurity(restricted)
	if err != nil {
		return 0, err
	}
	attributes := windows.SecurityAttributes{SecurityDescriptor: sd}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	var token windows.Token
	err = windows.DuplicateTokenEx(restricted, access, &attributes, windows.SecurityImpersonation, windows.TokenPrimary, &token)
	runtime.KeepAlive(sd)
	if err != nil {
		return 0, during("duplicate the job token with its own DACL", err)
	}
	medium, err := windows.CreateWellKnownSid(windows.WinMediumLabelSid)
	if err == nil {
		label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: medium, Attributes: windows.SE_GROUP_INTEGRITY}}
		if err = windows.SetTokenInformation(token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), label.Size()); err != nil {
			err = during("set Medium integrity on the token", err)
		}
	}
	if err == nil {
		err = setJobDefaultDACL(token)
	}
	if err == nil {
		var security *windows.SECURITY_DESCRIPTOR
		security, err = windows.GetSecurityInfo(windows.Handle(token), windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err == nil {
			var acl *windows.ACL
			acl, _, err = security.DACL()
			if err == nil {
				err = checkJobDACL(token, acl, windows.TOKEN_ALL_ACCESS)
			}
		}
	}
	if err == nil {
		view, err = readToken(token)
	}
	if err == nil {
		err = checkJobToken(view, jobTokenKeepsLogonSID)
	}
	if err != nil {
		token.Close()
		return 0, err
	}
	return token, nil
}

// startJobProcess starts exe under the job token with NUL as stdin and the
// log file as stdout and stderr. Those two are the only handles the process
// inherits, whatever else in this process is inheritable, and it gets them
// with the least access: read for NUL, append for the log. env is the whole
// environment: nil gives the process an empty one, not this process's.
// Every return closes the two temporary copies it made. The caller closes
// the returned process and thread handles.
func startJobProcess(token windows.Token, exe, commandLine string, env []string, flags uint32, nul, log windows.Handle) (windows.ProcessInformation, error) {
	var started windows.ProcessInformation
	if !filepath.IsAbs(exe) {
		return started, errors.New("job token: the program to start needs an absolute path")
	}
	// Before anything is duplicated: DuplicateHandle turns a pseudo-handle
	// into a real handle to this process or thread.
	if err := jobHandles(uintptr(nul), uintptr(log)); err != nil {
		return started, err
	}
	// A handle list takes inheritable handles, so from the type check below
	// to the return the process holds two inheritable copies. No other
	// process start can pass them on, and no lock is needed for that:
	//   - Go's StartProcess (os/exec, os.StartProcess) passes its own handle
	//     list on Windows whenever it lets a child inherit anything;
	//   - a second startJobProcess running at the same time passes its own
	//     list, which holds its own copies only;
	//   - nothing else in this module starts a process through the Windows
	//     API directly, which TestNoOtherDirectProcessStart checks. It reads
	//     this module only, not its dependencies.
	// syscall.ForkLock would add nothing: Go does not use it on Windows.
	self := windows.CurrentProcess()
	var copies [2]windows.Handle
	var types [2]uint32
	for i, source := range [2]struct {
		name   string
		handle windows.Handle
		access uint32
	}{
		{"NUL", nul, windows.FILE_READ_DATA | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE},
		{"the log file", log, windows.FILE_APPEND_DATA | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE},
	} {
		// Not inheritable yet: what this is a copy of is not known.
		if err := windows.DuplicateHandle(self, source.handle, self, &copies[i], source.access, false, 0); err != nil {
			return started, during("duplicate the handle of "+source.name, err)
		}
		defer windows.CloseHandle(copies[i])
		types[i], _ = windows.GetFileType(copies[i]) // 0, unknown, for anything that is not a file
	}
	stdio, err := jobStdioFor(uintptr(copies[0]), uintptr(copies[1]), types[0], types[1])
	if err != nil {
		return started, err
	}
	// Only a read handle on a character device and an append handle on a
	// disk file are ever inheritable here.
	for _, h := range copies {
		if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			return started, during("make a handle copy inheritable", err)
		}
	}
	attributes, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return started, during("allocate the attribute list", err)
	}
	defer attributes.Delete()
	if err := attributes.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&stdio.inherit[0]), uintptr(len(stdio.inherit))*unsafe.Sizeof(stdio.inherit[0])); err != nil {
		return started, during("set the handle list", err)
	}
	startup := windows.StartupInfoEx{ProcThreadAttributeList: attributes.List()}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	startup.Flags = windows.STARTF_USESTDHANDLES
	startup.StdInput, startup.StdOutput, startup.StdErr = windows.Handle(stdio.stdin), windows.Handle(stdio.stdout), windows.Handle(stdio.stderr)
	program, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return started, during("convert the program path", err)
	}
	line, err := windows.UTF16PtrFromString(commandLine)
	if err != nil {
		return started, during("convert the command line", err)
	}
	block, err := jobEnvironment(env)
	if err != nil {
		return started, err
	}
	flags |= windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT
	if err := windows.CreateProcessAsUser(token, program, line, nil, nil, true, flags, &block[0], nil, &startup.StartupInfo, &started); err != nil {
		return windows.ProcessInformation{}, during("CreateProcessAsUser", err)
	}
	return started, nil
}
