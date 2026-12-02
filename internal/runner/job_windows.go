package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func jobName(root string) *uint16 {
	hash := sha256.Sum256([]byte(strings.ToLower(physicalRoot(root))))
	p, _ := windows.UTF16PtrFromString(fmt.Sprintf(`Global\agentsmith-%x`, hash[:6]))
	return p
}

func newJob(root string) (windows.Handle, error) {
	groups, err := windows.GetCurrentProcessToken().GetTokenGroups()
	if err != nil {
		return 0, err
	}
	var logon string
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
			logon = g.Sid.String()
			break
		}
	}
	if logon == "" {
		return 0, errors.New("runner host has no logon SID")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	level, err := integrity(windows.GetCurrentProcessToken())
	if err != nil {
		return 0, err
	}
	sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf("D:P(D;;WDWO;;;OW)(A;;GA;;;SY)(A;;GA;;;%s)(A;;0x4;;;%s)S:(ML;;NW;;;S-1-16-%d)", logon, user.User.Sid.String(), level))
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	// Capture ERROR_ALREADY_EXISTS: an existing object might be owned by
	// somebody else or contain a listener from an earlier agent.
	h, _, last := createJob.Call(uintptr(unsafe.Pointer(&sa)), uintptr(unsafe.Pointer(jobName(root))))
	if h == 0 {
		return 0, last
	}
	if last == windows.ERROR_ALREADY_EXISTS {
		windows.CloseHandle(windows.Handle(h))
		return 0, last
	}
	return windows.Handle(h), nil
}

func jobMembers(root string) ([]uintptr, error) {
	h, _, err := openJob.Call(4, 0, uintptr(unsafe.Pointer(jobName(root)))) // JOB_OBJECT_QUERY
	if h == 0 {
		if err == windows.ERROR_FILE_NOT_FOUND {
			return nil, nil
		}
		return nil, err
	}
	defer windows.CloseHandle(windows.Handle(h))
	return membersOfJob(windows.Handle(h))
}

func membersOfJob(h windows.Handle) ([]uintptr, error) {
	// JOBOBJECT_BASIC_PROCESS_ID_LIST begins with two DWORDs.
	var buf struct {
		Assigned, Count uint32
		PIDs            [1024]uintptr
	}
	e := windows.QueryInformationJobObject(windows.Handle(h), 3, uintptr(unsafe.Pointer(&buf)), uint32(unsafe.Sizeof(buf)), nil)
	if e != nil {
		return nil, e
	}
	if buf.Count != buf.Assigned || buf.Count > uint32(len(buf.PIDs)) {
		return nil, errors.New("incomplete runner job process list")
	}
	return buf.PIDs[:buf.Count], nil
}

func wrapperInProcessList(_ context.Context, root string) (bool, error) {
	members, err := jobMembers(root)
	return len(members) > 0, err
}
