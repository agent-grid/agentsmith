//go:build windows

package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/api"
	"golang.org/x/sys/windows"
)

var observedRunnerACLCheck = inspectObservedRunner

func inspectObservedRunner(root string) []string {
	// SCM and native image discovery both yield local drive paths.
	// Apply the same restriction to explicitly configured observe entries.
	root = windowsDrivePath(root, nil)
	volume := filepath.VolumeName(root)
	if len(volume) != 2 || volume[1] != ':' {
		return []string{api.ExposedUnknown} // the root cannot be checked
	}
	var sid string
	if user, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil {
		sid = user.User.Sid.String()
	}
	probe := observedACLProbe{
		children: observedRunnerChildren,
		walk:     walkObservedRunnerTree,
		read:     readObservedRunnerACL,
	}
	return probe.exposed(root, sid)
}

func observedRunnerChildren(root string) ([]string, error) {
	entries, err := os.ReadDir(root) // directory names only, for wildcard targets
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, err
}

func walkObservedRunnerTree(root string, found func(string) bool) error {
	// WalkDir enumerates metadata without opening any file for contents
	// and does not follow directory symlinks or junctions; the read of
	// each one reports it as a reparse point.
	var walkErr error
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			walkErr = err
			return nil
		}
		if path != root && found(path) {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return err
	}
	return walkErr
}

func readObservedRunnerACL(path string) (runnerACL, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return runnerACL{}, err
	}
	handle, err := windows.CreateFile(name, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return runnerACL{}, err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return runnerACL{}, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return runnerACL{}, errObservedReparsePoint
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return runnerACL{}, err
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && dacl == nil) {
		return runnerACL{unrestricted: true}, nil
	}
	if err != nil {
		return runnerACL{}, err
	}
	var acl runnerACL
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return runnerACL{}, err
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		switch ace.Header.AceType {
		case windows.ACCESS_ALLOWED_ACE_TYPE, windows.ACCESS_DENIED_ACE_TYPE:
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			acl.entries = append(acl.entries, runnerACE{
				sid: sid.String(), access: windowsRunnerACLAccess(ace.Mask),
				deny: ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE,
			})
		default:
			// Object, callback and other ACE types may grant access in
			// ways this check does not evaluate.
			return runnerACL{}, fmt.Errorf("unsupported ACE type %d", ace.Header.AceType)
		}
	}
	return acl, nil
}

func windowsRunnerACLAccess(mask windows.ACCESS_MASK) runnerACLAccess {
	access := runnerACLAccess(mask) & (runnerACLRead | runnerACLWrite)
	if mask&(windows.GENERIC_READ|windows.GENERIC_ALL) != 0 {
		access |= runnerACLRead
	}
	if mask&windows.GENERIC_WRITE != 0 {
		access |= runnerACLAccess(windows.FILE_GENERIC_WRITE) & runnerACLWrite
	}
	if mask&windows.GENERIC_ALL != 0 {
		access |= runnerACLWrite
	}
	return access
}
