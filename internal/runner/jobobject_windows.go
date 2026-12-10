package runner

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procCreateJobObjectW = windows.NewLazySystemDLL("kernel32.dll").NewProc("CreateJobObjectW")
	procOpenJobObjectW   = windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenJobObjectW")
	procNtQueryObject    = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtQueryObject")
)

func jobObjectNamePtr(rootHash string) (*uint16, error) {
	name, err := jobObjectName(rootHash)
	if err != nil {
		return nil, err
	}
	return windows.UTF16PtrFromString(name)
}

// createJobObject creates the runner's job object as a new object, with its
// security set in the same call. A name that is already taken is refused
// with errJobObjectTaken, whoever holds it. The caller closes the handle.
func createJobObject(rootHash string, trust jobTrust) (windows.Handle, error) {
	name, err := jobObjectNamePtr(rootHash)
	if err != nil {
		return 0, err
	}
	sd, err := windows.SecurityDescriptorFromString(trust.sddl())
	if err != nil {
		return 0, err
	}
	attributes := windows.SecurityAttributes{SecurityDescriptor: sd}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	// For a taken name Windows applies none of the security above. It opens
	// the existing object with every right and returns that handle with
	// ERROR_ALREADY_EXISTS, or, where the object does not grant every right
	// (ours grants that to nobody), fails with ERROR_ACCESS_DENIED. jobCreated
	// refuses both. Call returns the handle and the error of that same call.
	h, _, last := procCreateJobObjectW.Call(uintptr(unsafe.Pointer(&attributes)), uintptr(unsafe.Pointer(name)))
	job := windows.Handle(h)
	code, _ := last.(syscall.Errno)
	if err := jobCreated(h, uint32(code)); err != nil {
		if job != 0 {
			windows.CloseHandle(job)
		}
		return 0, fmt.Errorf("%w: %w", err, last)
	}
	if err := verifyJobObject(job, rootHash, trust); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// openJobObject opens a runner's existing job object for its member list. It
// is trusted only after its name, owner, DACL and label are read through the
// handle now held, so nothing can swap the object between the check and its
// use. OpenJobObjectW itself fails for a name that is not a job object. The
// caller closes the handle.
func openJobObject(rootHash string, trust jobTrust) (windows.Handle, error) {
	name, err := jobObjectNamePtr(rootHash)
	if err != nil {
		return 0, err
	}
	h, _, last := procOpenJobObjectW.Call(jobObjectInspect, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return 0, last
	}
	job := windows.Handle(h)
	if err := verifyJobObject(job, rootHash, trust); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func verifyJobObject(job windows.Handle, rootHash string, trust jobTrust) error {
	// ObjectNameInformation: a UNICODE_STRING whose buffer follows it.
	buf := make([]uint64, 128)
	if status, _, _ := procNtQueryObject.Call(uintptr(job), 1, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))*8, 0); status != 0 {
		return fmt.Errorf("job object: reading its name: %w", windows.NTStatus(status))
	}
	kernelName := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])).String()
	sd, err := windows.GetSecurityInfo(job, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	return checkJobObject(kernelName, owner.String(), sd.String(), rootHash, trust)
}

// jobObjectMembers lists every process in the job, or fails.
func jobObjectMembers(job windows.Handle) ([]uintptr, error) {
	// JOBOBJECT_BASIC_PROCESS_ID_LIST: two DWORD counts, then the pids.
	const header = 8 / unsafe.Sizeof(uintptr(0))
	return completeJobList(func(capacity int) (uint32, []uintptr, error) {
		buf := make([]uintptr, int(header)+capacity)
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&buf[0])), uint32(uintptr(len(buf))*unsafe.Sizeof(buf[0])), nil)
		if err != nil && err != windows.ERROR_MORE_DATA {
			return 0, nil, err
		}
		counts := (*[2]uint32)(unsafe.Pointer(&buf[0]))
		if int64(counts[1]) > int64(capacity) {
			return 0, nil, errors.New("job object: the member list overran its buffer")
		}
		return counts[0], buf[header : int(header)+int(counts[1])], nil
	})
}
