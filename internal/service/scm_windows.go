package service

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"
	"unsafe"
)

func lockSCMInstaller() (func(), error) {
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;BA)(A;;GA;;;SY)")
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	name, _ := windows.UTF16PtrFromString(`Global\AgentSmithServiceInstall`)
	handle, err := windows.CreateMutex(&sa, false, name)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, err
	}
	runtime.LockOSThread()
	result, err := windows.WaitForSingleObject(handle, 10000)
	if err != nil || (result != windows.WAIT_OBJECT_0 && result != windows.WAIT_ABANDONED) {
		runtime.UnlockOSThread()
		windows.CloseHandle(handle)
		return nil, errors.New("another Agent Smith service operation is in progress")
	}
	return func() {
		windows.ReleaseMutex(handle)
		windows.CloseHandle(handle)
		runtime.UnlockOSThread()
	}, nil
}

func scmMachinePath() (string, error) {
	root, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "agentsmith"), nil
}

func installedSCMBinary() (string, error) {
	expected, err := scmBinaryPath()
	if err != nil {
		return "", err
	}
	binary, err := os.Executable()
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(binary, expected) {
		return "", errors.New("install the verified agentsmith.exe under Program Files before registering the service")
	}
	real, err := filepath.EvalSymlinks(binary)
	if err != nil || !strings.EqualFold(real, binary) {
		return "", errors.New("the installed agent executable must not resolve through a symlink or junction")
	}
	if err := checkSCMBinaryACL(binary); err != nil {
		return "", fmt.Errorf("check installed executable security: %w", err)
	}
	return binary, nil
}

func scmBinaryPath() (string, error) {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "agentsmith", "agentsmith.exe"), nil
}

func openSCMService(manager *mgr.Mgr, name string, access uint32) (*mgr.Service, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.OpenService(manager.Handle, p, access)
	if err != nil {
		return nil, err
	}
	return &mgr.Service{Name: name, Handle: handle}, nil
}

// Windows assigns S-1-5-80 service SIDs from the upper-case UTF-16LE
// service name. This also works on an observe-only installation, before
// SCM has a runner service for LookupAccountName to resolve.
func RunnerHostSID() string {
	name := utf16.Encode([]rune(strings.ToUpper(runnerUnit)))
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

type scmDirOptions struct {
	reader *windows.SID
	high   bool
}

// Both stages use create-only, handle-relative directory creation. At
// initial agent install, reserve directory read/traverse for the future
// runner service SID. First enable never edits existing directory ACLs.
func createSCMDirectoryAt(parent windows.Handle, name, access string, sid *windows.SID, extra ...scmDirOptions) (windows.Handle, error) {
	sddl := "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	flags := ""
	switch access {
	case "FA":
		flags = "OICI"
	case "GRGX":
		if strings.EqualFold(name, "agentsmith") {
			sddl += "(A;;FRFX;;;" + RunnerHostSID() + ")"
		}
	default:
		return 0, errors.New("unexpected installer directory access")
	}
	sddl += "(A;" + flags + ";" + access + ";;;" + sid.String() + ")"
	if len(extra) != 0 {
		if extra[0].reader != nil {
			sddl += "(A;OICI;FRFX;;;" + extra[0].reader.String() + ")"
		}
		if extra[0].high {
			sddl += "S:(ML;OICI;NWNR;;;HI)"
		}
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return 0, err
	}
	return scopedSCMEntry(parent, name, windows.FILE_LIST_DIRECTORY|windows.FILE_WRITE_DATA|windows.FILE_APPEND_DATA|windows.DELETE, windows.FILE_CREATE, true, sd)
}
