package runner

import (
	"errors"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

const disableMaxPrivilege = 0x1 // DISABLE_MAX_PRIVILEGE

var (
	procCreateRestrictedToken = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")
	procLookupPrivilegeNameW  = windows.NewLazySystemDLL("advapi32.dll").NewProc("LookupPrivilegeNameW")
)

// tokenInformation reads one information class into a buffer large enough
// for the fixed part of any class, so a short answer is still a whole struct.
func tokenInformation(t windows.Token, class uint32) ([]byte, error) {
	var n uint32
	if err := windows.GetTokenInformation(t, class, nil, 0, &n); err != windows.ERROR_INSUFFICIENT_BUFFER {
		return nil, errors.New("job token: token information is unavailable")
	}
	buf := make([]byte, max(n, 64))
	if err := windows.GetTokenInformation(t, class, &buf[0], n, &n); err != nil {
		return nil, err
	}
	return buf, nil
}

// readToken reads what the job token rules look at.
func readToken(t windows.Token) (tokenView, error) {
	var view tokenView
	groups, err := t.GetTokenGroups()
	if err != nil {
		return view, err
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
			return view, err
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

// newJobToken derives the job token from this process's own token: no
// privilege but SeChangeNotifyPrivilege, the service-only groups deny-only,
// and Medium integrity set on the token itself. It returns the token only
// after reading those back from it. The caller closes it.
func newJobToken(hostSID string) (windows.Token, error) {
	// CreateRestrictedToken gives the new handle the access of its source:
	// enough to set the level and to start a process, and no more.
	var source windows.Token
	access := uint32(windows.TOKEN_DUPLICATE | windows.TOKEN_ASSIGN_PRIMARY | windows.TOKEN_QUERY | windows.TOKEN_ADJUST_DEFAULT)
	if err := windows.OpenProcessToken(windows.CurrentProcess(), access, &source); err != nil {
		return 0, err
	}
	defer source.Close()
	view, err := readToken(source)
	if err != nil {
		return 0, err
	}
	deny, err := jobTokenDenyOnly(view, hostSID, jobTokenKeepsLogonSID)
	if err != nil {
		return 0, err
	}
	sids := make([]windows.SIDAndAttributes, len(deny))
	for i, sid := range deny {
		if sids[i].Sid, err = windows.StringToSid(sid); err != nil {
			return 0, err
		}
	}
	var token windows.Token
	ok, _, err := procCreateRestrictedToken.Call(uintptr(source), disableMaxPrivilege, uintptr(len(sids)), uintptr(unsafe.Pointer(unsafe.SliceData(sids))), 0, 0, 0, 0, uintptr(unsafe.Pointer(&token)))
	if ok == 0 {
		return 0, err
	}
	medium, err := windows.CreateWellKnownSid(windows.WinMediumLabelSid)
	if err == nil {
		label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: medium, Attributes: windows.SE_GROUP_INTEGRITY}}
		err = windows.SetTokenInformation(token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), label.Size())
	}
	if err == nil {
		view, err = readToken(token)
	}
	if err == nil {
		err = checkJobToken(view, hostSID, jobTokenKeepsLogonSID)
	}
	if err != nil {
		token.Close()
		return 0, err
	}
	return token, nil
}

// startJobProcess starts exe under the job token with NUL as stdin and the
// log file as stdout and stderr. Those two are the only handles the process
// inherits, whatever else in this process is inheritable. Every return
// closes the two temporary copies it made. The caller closes the returned
// process and thread handles.
func startJobProcess(token windows.Token, exe, commandLine string, env []string, flags uint32, nul, log windows.Handle) (windows.ProcessInformation, error) {
	var started windows.ProcessInformation
	if !filepath.IsAbs(exe) {
		return started, errors.New("job token: the program to start needs an absolute path")
	}
	// A handle list takes inheritable handles, so for the length of this
	// call the process holds two inheritable copies. No other process start
	// can pass them on, and no lock is needed for that:
	//   - Go's StartProcess (os/exec, os.StartProcess) passes its own handle
	//     list on Windows whenever it lets a child inherit anything;
	//   - a second startJobProcess running at the same time passes its own
	//     list, which holds its own copies only;
	//   - nothing else in this module calls CreateProcess* directly, which
	//     TestNoOtherDirectProcessStart checks.
	// syscall.ForkLock would add nothing: Go does not use it on Windows.
	self := windows.CurrentProcess()
	var copies [2]windows.Handle
	for i, h := range [2]windows.Handle{nul, log} {
		if err := windows.DuplicateHandle(self, h, self, &copies[i], 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return started, err
		}
		defer windows.CloseHandle(copies[i])
	}
	stdio, err := jobHandles(uintptr(copies[0]), uintptr(copies[1]))
	if err != nil {
		return started, err
	}
	attributes, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return started, err
	}
	defer attributes.Delete()
	if err := attributes.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&stdio.inherit[0]), uintptr(len(stdio.inherit))*unsafe.Sizeof(stdio.inherit[0])); err != nil {
		return started, err
	}
	startup := windows.StartupInfoEx{ProcThreadAttributeList: attributes.List()}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	startup.Flags = windows.STARTF_USESTDHANDLES
	startup.StdInput, startup.StdOutput, startup.StdErr = windows.Handle(stdio.stdin), windows.Handle(stdio.stdout), windows.Handle(stdio.stderr)
	program, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return started, err
	}
	line, err := windows.UTF16PtrFromString(commandLine)
	if err != nil {
		return started, err
	}
	var block []uint16 // each KEY=value ends in NUL, and one more NUL ends the block
	for _, entry := range env {
		units, err := windows.UTF16FromString(entry)
		if err != nil {
			return started, err
		}
		block = append(block, units...)
	}
	block = append(block, 0, 0)
	flags |= windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT
	err = windows.CreateProcessAsUser(token, program, line, nil, nil, true, flags, &block[0], nil, &startup.StartupInfo, &started)
	return started, err
}
