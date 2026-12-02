package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/service"
	"golang.org/x/sys/windows"
)

func jobName(root string) *uint16 {
	hash := sha256.Sum256([]byte(strings.ToLower(physicalRoot(root))))
	p, _ := windows.UTF16PtrFromString(fmt.Sprintf(`Global\agentsmith-%x`, hash[:6]))
	return p
}

func newJob(root string) (windows.Handle, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	level, err := integrity(windows.GetCurrentProcessToken())
	if err != nil {
		return 0, err
	}
	sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf("D:P(D;;WDWO;;;OW)(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;%s)(A;;0x20004;;;%s)S:(ML;;NW;;;S-1-16-%d)", service.RunnerHostSID(), user.User.Sid.String(), level))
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
	h, _, err := openJob.Call(4|windows.READ_CONTROL, 0, uintptr(unsafe.Pointer(jobName(root)))) // JOB_OBJECT_QUERY | READ_CONTROL
	if h == 0 {
		if err == windows.ERROR_FILE_NOT_FOUND {
			return nil, nil
		}
		return nil, err
	}
	defer windows.CloseHandle(windows.Handle(h))
	// A lower-integrity process can reserve a vacant name but cannot put
	// a High mandatory label on its object. Refuse it even for idle checks.
	sd, err := windows.GetSecurityInfo(windows.Handle(h), windows.SE_KERNEL_OBJECT, windows.LABEL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return nil, err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return nil, errors.New("missing managed job owner")
	}
	self, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	if !owner.Equals(self.User.Sid) {
		return nil, errors.New("unexpected managed job owner")
	}
	labels, _, err := sd.SACL()
	if err != nil || labels == nil || labels.AceCount != 1 {
		return nil, errors.New("missing managed job integrity label")
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(labels, 0, &ace); err != nil {
		return nil, err
	}
	if ace.Header.AceSize < 16 || ace.Header.AceType != 0x11 || ace.Mask&1 == 0 || !privateIntegrity((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
		return nil, errors.New("unexpected managed job integrity label")
	}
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
