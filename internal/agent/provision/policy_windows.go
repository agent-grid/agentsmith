package provision

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/service"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

var enableRunnerHost = service.EnableRunnerHost

const privilegeHint = "changing the provisioning allowlist requires an elevated Administrator prompt"

func policyEUID() int {
	if windows.GetCurrentProcessToken().IsElevated() {
		return 0
	}
	return -1
}
func defaultPath() string {
	d, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return ""
	}
	return filepath.Join(d, "agentsmith", "provision.json")
}

const policyRead = windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.SYNCHRONIZE

func verifyPolicyHandle(h windows.Handle, protected, directory bool) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || directory != (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) || (!directory && info.NumberOfLinks != 1) {
		return errors.New("invalid provisioning policy object")
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return errors.New("invalid provisioning policy owner")
	}

	if !adminSID(owner) && (protected || owner.String() != "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464") {
		return errors.New("untrusted provisioning policy owner")
	}
	ctrl, _, err := sd.Control()
	if err != nil || (protected && ctrl&windows.SE_DACL_PROTECTED == 0) {
		return errors.New("unprotected provisioning policy DACL")
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return errors.New("missing provisioning policy DACL")
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			return err
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return errors.New("unknown provisioning policy ACE")
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		trusted := adminSID(sid) || (!protected && sid.Equals(owner))
		if !policyGrantOK(protected, trusted, ace.Header.AceFlags, uint32(ace.Mask)) {
			return errors.New("foreign write access to provisioning policy")
		}
	}
	return nil
}
func adminSID(s *windows.SID) bool {
	return s.IsWellKnown(windows.WinBuiltinAdministratorsSid) || s.IsWellKnown(windows.WinLocalSystemSid)
}

func policyRelative(parent windows.Handle, name string, access, disposition, options uint32, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
	if !filepath.IsLocal(name) || filepath.Base(name) != name || strings.ContainsAny(name, `:/\`) {
		return 0, errors.New("invalid policy path component")
	}
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE, SecurityDescriptor: sd}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var h windows.Handle
	err = windows.NtCreateFile(&h, access|policyRead, &oa, new(windows.IO_STATUS_BLOCK), nil, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, disposition, options|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if status, ok := err.(windows.NTStatus); ok {
		return 0, status.Errno()
	}
	return h, err
}

// The root handle anchors every subsequent open, including creation,
// validation, rename and deletion. No elevated operation repairs an ACL.
func policyDirectory(finalAccess uint32) (windows.Handle, error) {
	dir := filepath.Dir(Path)
	v := filepath.VolumeName(dir)
	if len(v) != 2 || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return 0, errors.New("invalid ProgramData path")
	}
	ptr, _ := windows.UTF16PtrFromString(v + `\`)
	h, err := windows.CreateFile(ptr, policyRead|windows.FILE_TRAVERSE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, err
	}
	if err = verifyPolicyHandle(h, false, true); err != nil {
		windows.CloseHandle(h)
		return 0, err
	}
	parts := strings.Split(dir[3:], `\`)
	for i, part := range parts {
		last := i == len(parts)-1
		access := uint32(windows.FILE_TRAVERSE)
		if last {
			access |= finalAccess
		}
		child, e := policyRelative(h, part, access, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE, nil)

		windows.CloseHandle(h)
		if e != nil {
			return 0, e
		}
		if e = verifyPolicyHandle(child, last, true); e != nil {
			windows.CloseHandle(child)
			return 0, e
		}
		h = child
	}
	return h, nil
}

func newPolicyDescriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, err
	}
	defer windows.CloseServiceHandle(scm)

	sddl := "O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)"
	for _, name := range []string{"agentsmith-agent", "agentsmith-runners"} {
		sh, err := windows.OpenService(scm, windows.StringToUTF16Ptr(name), windows.SERVICE_QUERY_CONFIG)
		if err != nil {
			return nil, err
		}
		unit := mgr.Service{Handle: sh}
		cfg, err := unit.Config()
		unit.Close()
		if err != nil {
			return nil, err
		}
		account := cfg.ServiceStartName
		if local, ok := strings.CutPrefix(account, `.\`); ok {
			machine, err := windows.ComputerName()
			if err != nil {
				return nil, err
			}
			account = machine + `\` + local
		}
		sid, _, kind, err := windows.LookupSID("", account)
		if err != nil {
			return nil, err
		}
		if kind != windows.SidTypeUser {
			return nil, errors.New("invalid service account")
		}
		sddl += "(A;;FR;;;" + sid.String() + ")"
	}
	return windows.SecurityDescriptorFromString(sddl)
}
func policyFile(dir windows.Handle, name string, access uint32) (*os.File, error) {
	h, err := policyRelative(dir, name, access, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil)
	if err != nil {
		return nil, err
	}
	if err := verifyPolicyHandle(h, true, false); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return os.NewFile(uintptr(h), Path), nil
}
func openPolicy() (*os.File, error) {
	dir, err := policyDirectory(0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(dir)
	return policyFile(dir, filepath.Base(Path), windows.FILE_READ_DATA)
}
func checkPolicyPath(string) error {
	f, err := openPolicy()
	if err != nil {
		return err
	}
	return f.Close()
}

func disposePolicy(h windows.Handle) error {
	remove := byte(1)
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &remove, 1)
}
func writePolicy(list []string, roles map[string][]string) error {
	dir, err := policyDirectory(windows.FILE_WRITE_DATA)
	if len(list) == 0 && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(dir)
	// An untrusted existing target (including a hard link) is never replaced.
	target, err := policyFile(dir, filepath.Base(Path), windows.DELETE)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if target != nil {
		if len(list) == 0 {
			defer target.Close()
			return disposePolicy(windows.Handle(target.Fd()))
		}
		if err := target.Close(); err != nil {
			return err
		}
	}
	if len(list) == 0 {
		return nil
	}
	sd, err := newPolicyDescriptor()
	if err != nil {
		return err
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	h, err := policyRelative(dir, fmt.Sprintf(".provision-%x", nonce), windows.FILE_WRITE_DATA|windows.DELETE, windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE, sd)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), "provision temp")
	defer f.Close()
	renamed := false
	defer func() {
		if !renamed {
			_ = disposePolicy(h)
		}
	}()
	if err := verifyPolicyHandle(h, true, false); err != nil {
		return err
	}
	if err := json.NewEncoder(f).Encode(file{Allow: list, Roles: roles}); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	// FILE_RENAME_INFORMATION with a directory-relative UTF-16 name.
	name, _ := windows.UTF16FromString(filepath.Base(Path))
	var ri struct {
		Replace uint32
		Root    windows.Handle
		Length  uint32
		Name    [256]uint16
	}
	if len(name) > len(ri.Name) {
		return io.ErrShortBuffer
	}
	ri.Replace = 1
	ri.Root = dir
	ri.Length = uint32(len(name)-1) * 2
	copy(ri.Name[:], name)
	err = windows.NtSetInformationFile(h, new(windows.IO_STATUS_BLOCK), (*byte)(unsafe.Pointer(&ri)), uint32(unsafe.Offsetof(ri.Name))+ri.Length, windows.FileRenameInformation)
	renamed = err == nil
	return err
}

// InstalledWorkRoot identifies the installer-created asw directory. Missing
// identity data never authorizes an existing directory by its name alone.
func InstalledWorkRoot() (uint32, uint64, error) {
	dir, err := policyDirectory(0)
	if err != nil {
		return 0, 0, err
	}
	defer windows.CloseHandle(dir)
	f, err := policyFile(dir, "install.json", windows.FILE_READ_DATA)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return 0, 0, err
	}
	var record struct {
		WorkID struct{ Volume, High, Low uint32 } `json:"work_id"`
	}
	if len(data) > maxFileSize || json.Unmarshal(data, &record) != nil {
		return 0, 0, errors.New("invalid installer record")
	}
	id := uint64(record.WorkID.High)<<32 | uint64(record.WorkID.Low)
	if id == 0 {
		return 0, 0, errors.New("installer record has no work directory identity")
	}
	return record.WorkID.Volume, id, nil
}
