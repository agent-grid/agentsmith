package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const installRecordName = "install.json"

type installRecord struct {
	Agent   installAccount `json:"agent"`
	Machine installFileID  `json:"machine_id"`
	Home    string         `json:"home"`
	HomeID  installFileID  `json:"home_id"`
	BinDir  installFileID  `json:"bin_dir_id"`
}

type installFileID struct {
	Volume uint32 `json:"volume"`
	High   uint32 `json:"high"`
	Low    uint32 `json:"low"`
}

func scopedSCMEntry(parent windows.Handle, name string, access, disposition uint32, dir bool, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
	return openSCMEntry(parent, name, access, disposition, dir, sd, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
}

func openSCMEntry(parent windows.Handle, name string, access, disposition uint32, dir bool, sd *windows.SECURITY_DESCRIPTOR, share uint32) (windows.Handle, error) {
	return openSCMEntryOptions(parent, name, access, disposition, dir, sd, share, 0)
}

// openSCMEntryBackup opens an existing entry with backup and restore
// semantics: the access asked for is granted to a holder of those two
// privileges whatever the entry's DACL says, and nothing on disk changes.
// Uninstall starts with both disabled (startDisabled). They are enabled for
// this one handle-relative open and disabled again before it returns: left
// enabled, they would widen every other open in the process that asks for
// backup semantics, which is how Windows opens any directory.
//
// The privileges are enabled in the process token, not a thread's. That is
// safe here: uninstall is one goroutine on the OS thread lockSCMInstaller
// has locked, and the Go runtime's other threads open no files, so between
// enabling and disabling them the process makes exactly one open, the one
// below. If both cannot be shown disabled again, that no longer holds for
// what follows: the handle is closed and uninstall stops
// (errSCMStopUninstall).
func openSCMEntryBackup(parent windows.Handle, name string, access uint32, dir bool) (windows.Handle, error) {
	var h windows.Handle
	err := scmProcessPrivileges.withEnabled(scmBackupPrivileges, func() (err error) {
		const backupIntent = 0x4000 // FILE_OPEN_FOR_BACKUP_INTENT
		h, err = openSCMEntryOptions(parent, name, access, windows.FILE_OPEN, dir, nil, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, backupIntent)
		return err
	})
	if err != nil {
		if h != 0 {
			windows.CloseHandle(h)
		}
		return 0, err
	}
	return h, nil
}

// scmProcessPrivileges is this process's token.
var scmProcessPrivileges = scmPrivilegeToken{enabled: scmPrivilegeEnabled, set: setSCMPrivilege}

// setSCMPrivilege enables or disables the named privilege in the process
// token. For a privilege the token does not hold, Windows changes nothing
// and reports success.
func setSCMPrivilege(name string, on bool) error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	privilege, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	change := windows.Tokenprivileges{PrivilegeCount: 1}
	if err := windows.LookupPrivilegeValue(nil, privilege, &change.Privileges[0].Luid); err != nil {
		return err
	}
	if on {
		change.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	}
	return windows.AdjustTokenPrivileges(token, false, &change, 0, nil, nil)
}

// scmPrivilegeEnabled reports whether the named privilege is enabled in the
// process token; a privilege the token does not hold is not.
func scmPrivilegeEnabled(name string) (bool, error) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		return false, err
	}
	defer token.Close()
	privilege, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false, err
	}
	var luid windows.LUID
	if err := windows.LookupPrivilegeValue(nil, privilege, &luid); err != nil {
		return false, err
	}
	var size uint32
	_ = windows.GetTokenInformation(token, windows.TokenPrivileges, nil, 0, &size)
	if size < uint32(unsafe.Sizeof(windows.Tokenprivileges{})) {
		return false, errors.New("cannot read the token's privileges")
	}
	buf := make([]byte, size)
	if err := windows.GetTokenInformation(token, windows.TokenPrivileges, &buf[0], size, &size); err != nil {
		return false, err
	}
	held := (*windows.Tokenprivileges)(unsafe.Pointer(&buf[0]))
	for _, p := range unsafe.Slice(&held.Privileges[0], held.PrivilegeCount) {
		if p.Luid == luid {
			return p.Attributes&windows.SE_PRIVILEGE_ENABLED != 0, nil
		}
	}
	return false, nil
}

func openSCMEntryOptions(parent windows.Handle, name string, access, disposition uint32, dir bool, sd *windows.SECURITY_DESCRIPTOR, share, options uint32) (windows.Handle, error) {
	if !filepath.IsLocal(name) || name == "." || name == ".." || strings.ContainsAny(name, `\/:*?"<>|`) ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return 0, errors.New("invalid Windows service directory entry")
	}
	ntName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		Length: uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})), RootDirectory: parent,
		ObjectName: ntName, Attributes: windows.OBJ_CASE_INSENSITIVE, SecurityDescriptor: sd,
	}
	opts := options | windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT
	if dir {
		opts |= windows.FILE_DIRECTORY_FILE
	} else {
		opts |= windows.FILE_NON_DIRECTORY_FILE
	}
	var handle windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, access|windows.SYNCHRONIZE|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		&attrs, &status, nil, 0,
		share, disposition, opts, 0, 0)
	if err != nil {
		if nt, ok := err.(windows.NTStatus); ok {
			return 0, nt.Errno()
		}
		return 0, err
	}
	if _, err := scmEntryID(handle, dir); err != nil {
		windows.CloseHandle(handle)
		return 0, err
	}
	return handle, nil
}

func scmEntryID(handle windows.Handle, dir bool) (installFileID, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return installFileID{}, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != dir ||
		(!dir && info.NumberOfLinks != 1) {
		return installFileID{}, errSCMReparseOrLinked
	}
	return installFileID{Volume: info.VolumeSerialNumber, High: info.FileIndexHigh, Low: info.FileIndexLow}, nil
}

// openSCMDirectory walks from the drive root through pinned parent handles.
// The final directory is strict unless the caller is creating a child in it.
func openSCMDirectory(path string, access uint32, owner func(string) bool) (windows.Handle, error) {
	return openSCMDirectoryFor(path, access, owner, false)
}

func openSCMDirectoryFor(path string, access uint32, owner func(string) bool, creatingChild bool) (windows.Handle, error) {
	return walkSCMDirectory(path, access, func(h windows.Handle, final bool) error {
		allowed := adminOwnsSCMFile
		if final {
			allowed = owner
		}
		return inspectSCMFileACL(h, allowed, allowed, scmDirectoryMutationMask(!final || creatingChild))
	})
}

func scmDirectoryMutationMask(ancestor bool) uint32 {
	if ancestor {
		// Match the state trust walk. Stock ProgramData gives Users these
		// rights on the parent itself without letting them remove or
		// replace an existing child or change its security descriptor.
		const stockAncestorWrites = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA |
			windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES
		return uint32(fileMutation) &^ stockAncestorWrites
	}
	return fileMutation
}

func walkSCMDirectory(path string, access uint32, inspect func(windows.Handle, bool) error) (windows.Handle, error) {
	path = filepath.Clean(path)
	volume := filepath.VolumeName(path)
	if !filepath.IsAbs(path) || len(volume) != 2 || strings.Contains(path[2:], ":") {
		return 0, errors.New("service data must use a local drive path")
	}
	root := volume + `\`
	rootName, _ := windows.UTF16PtrFromString(root)
	if windows.GetDriveType(rootName) != windows.DRIVE_FIXED {
		return 0, errors.New("service data requires a local fixed drive")
	}
	parts := strings.FieldsFunc(path[len(volume):], func(r rune) bool { return r == '\\' || r == '/' })
	rootAccess := uint32(windows.FILE_TRAVERSE)
	if len(parts) == 0 {
		rootAccess |= access
	}
	current, err := openSCMFile(root, rootAccess, true)
	if err != nil {
		return 0, err
	}
	if inspect != nil {
		if err := inspect(current, len(parts) == 0); err != nil {
			windows.CloseHandle(current)
			return 0, err
		}
	}
	for i, part := range parts {
		final := i == len(parts)-1
		want := uint32(windows.FILE_TRAVERSE)
		if final {
			want |= access
		}
		next, err := scopedSCMEntry(current, part, want, windows.FILE_OPEN, true, nil)
		windows.CloseHandle(current)
		if err != nil {
			return 0, err
		}
		if inspect != nil {
			if err := inspect(next, final); err != nil {
				windows.CloseHandle(next)
				return 0, err
			}
		}
		current = next
	}
	return current, nil
}

func loadInstallRecord(machine windows.Handle) (installRecord, error) {
	if err := requireProtectedSCMDACL(machine); err != nil {
		return installRecord{}, err
	}
	if err := inspectSCMFileACL(machine, installOwnsSCMFile, installOwnsSCMFile, fileMutation); err != nil {
		return installRecord{}, err
	}
	handle, err := scopedSCMEntry(machine, installRecordName, windows.FILE_GENERIC_READ, windows.FILE_OPEN, false, nil)
	if err != nil {
		return installRecord{}, err
	}
	file := os.NewFile(uintptr(handle), installRecordName)
	defer file.Close()
	if err := inspectSCMFileACL(handle, installOwnsSCMFile, installOwnsSCMFile, ^uint32(0)); err != nil {
		return installRecord{}, err
	}
	if err := requireProtectedSCMDACL(handle); err != nil {
		return installRecord{}, err
	}
	info, err := file.Stat()
	if err != nil || info.Size() > 4096 {
		return installRecord{}, errors.New("invalid Agent Smith installation record size")
	}
	body, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil {
		return installRecord{}, err
	}
	var record installRecord
	if len(body) > 4096 || json.Unmarshal(body, &record) != nil || !accountName.MatchString(record.Agent.Name) || record.Agent.Role != "agent" {
		return installRecord{}, errors.New("invalid Agent Smith installation record")
	}
	want, err := scmEntryID(machine, true)
	if err != nil || record.Machine != want {
		return installRecord{}, errors.New("the machine directory does not match the Agent Smith installation record")
	}
	return record, nil
}

func writeInstallRecord(machine windows.Handle, record installRecord) error {
	content, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)")
	if err != nil {
		return err
	}
	handle, err := scopedSCMEntry(machine, ".install-"+rand.Text(), windows.FILE_GENERIC_WRITE|windows.DELETE, windows.FILE_CREATE, false, sd)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(handle), installRecordName)
	defer file.Close()
	complete := false
	defer func() {
		if !complete {
			_ = markSCMDeleted(handle)
		}
	}()
	if _, err := file.Write(content); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := renameSCMEntry(handle, installRecordName); err != nil {
		return err
	}
	complete = true
	return nil
}

func renameSCMEntry(handle windows.Handle, name string) error {
	return renameSCMEntryWith(handle, name, false)
}

// renameSCMEntryWith renames handle within its parent; replace lets it take
// the place of an existing entry of that name.
func renameSCMEntryWith(handle windows.Handle, name string, replace bool) error {
	type renameInfo struct {
		replace uint32 // 0: the destination must not exist
		root    windows.Handle
		length  uint32
		name    uint16
	}
	u16, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	u16 = u16[:len(u16)-1]
	info := renameInfo{}
	size := unsafe.Sizeof(info) + uintptr(len(u16)*2)
	buf := make([]byte, size)
	data := (*renameInfo)(unsafe.Pointer(&buf[0]))
	// A simple name and a null RootDirectory mean the handle's own parent.
	if replace {
		data.replace = 1
	}
	data.length = uint32(len(u16) * 2)
	copy(unsafe.Slice(&data.name, len(u16)), u16)
	return windows.NtSetInformationFile(handle, new(windows.IO_STATUS_BLOCK), &buf[0], uint32(size), windows.FileRenameInformation)
}

func markSCMDeleted(handle windows.Handle) error {
	const flags = 1 | 2 // FILE_DISPOSITION_DELETE | FILE_DISPOSITION_POSIX_SEMANTICS
	value := uint32(flags)
	return windows.SetFileInformationByHandle(handle, windows.FileDispositionInfoEx, (*byte)(unsafe.Pointer(&value)), 4)
}

func checkedServiceDir(path string, want installFileID, sid string) (windows.Handle, error) {
	h, err := openSCMDirectory(path, windows.FILE_LIST_DIRECTORY|windows.DELETE, func(owner string) bool {
		return owner == sid || adminOwnsSCMFile(owner)
	})
	if err != nil {
		return 0, err
	}
	got, err := scmEntryID(h, true)
	if err != nil {
		windows.CloseHandle(h)
		return 0, fmt.Errorf("cannot identify the directory %s: %w", path, err)
	}
	if got != want {
		// Read from the open handle: this is another directory, not one
		// whose identity could not be established.
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: %s", errSCMDirNotRecorded, path)
	}
	return h, nil
}

// removeSCMState removes what the recorded home holds, through open handles
// only (scmTree). A reparse point, hard link, foreign owner or sharing
// violation is left for the operator. Nothing is opened by a resolved path,
// re-ACLed or given a new owner.
func removeSCMState(home *os.File, sid string) error {
	// Who may hold a write grant on an entry: the same accounts that may own
	// one opened the ordinary way.
	trusted := func(account string) bool { return scmHomeEntryOwner(account, sid, false) }
	tree := scmTree[*os.File]{
		read: func(dir *os.File) ([]scmTreeEntry, error) {
			entries, err := dir.ReadDir(128)
			names := make([]scmTreeEntry, len(entries))
			for i, entry := range entries {
				// The attributes come with the listing; the entry is not
				// opened for them. One the listing cannot describe counts
				// as a reparse point and is refused.
				reparse := true
				if info, err := entry.Info(); err == nil {
					if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
						reparse = data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
					}
				}
				names[i] = scmTreeEntry{name: entry.Name(), dir: entry.IsDir(), reparse: reparse}
			}
			return names, err
		},
		open: func(dir *os.File, name string, isDir, backup bool) (*os.File, error) {
			access := uint32(windows.DELETE)
			if isDir {
				access |= windows.FILE_LIST_DIRECTORY
			}
			parent := windows.Handle(dir.Fd())
			var h windows.Handle
			var err error
			if backup {
				h, err = openSCMEntryBackup(parent, name, access, isDir)
			} else {
				h, err = scopedSCMEntry(parent, name, access, windows.FILE_OPEN, isDir, nil)
			}
			if err != nil {
				return nil, err
			}
			return os.NewFile(uintptr(h), name), nil
		},
		check: func(entry *os.File, backup bool) error {
			owner := func(account string) bool { return scmHomeEntryOwner(account, sid, backup) }
			return inspectSCMFileACL(windows.Handle(entry.Fd()), owner, trusted, fileMutation)
		},
		remove: func(entry *os.File) error { return markSCMDeleted(windows.Handle(entry.Fd())) },
		close:  func(entry *os.File) { entry.Close() },
		denied: func(err error) bool { return errors.Is(err, windows.ERROR_ACCESS_DENIED) },
	}
	return tree.removeAll(home, 0)
}

func requireProtectedSCMDACL(handle windows.Handle) error {
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return errors.New("the service directory or installation record requires a protected DACL")
	}
	return nil
}

func installOwnsSCMFile(sid string) bool { return sid == adminSID || sid == systemSID }

func checkRecordedSCMPaths(record installRecord, binary string) error {
	for _, item := range []struct {
		path string
		id   installFileID
		sid  string
	}{{record.Home, record.HomeID, record.Agent.SID}, {filepath.Dir(binary), record.BinDir, ""}} {
		h, err := checkedServiceDir(item.path, item.id, item.sid)
		if err != nil {
			return err
		}
		windows.CloseHandle(h)
	}
	return nil
}

// recordInstalledVersion writes the build service install registers into the
// installation directory's version record, {sha256 → version}, so an elevated
// upgrade knows the installed version without the agent's own state. The
// record is admin-only (owner Administrators, protected DACL for SYSTEM and
// Administrators), written to a new entry and renamed over the old record.
func recordInstalledVersion(binary, ver string) error {
	f, err := os.Open(binary)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(h, io.LimitReader(f, 256<<20))
	f.Close()
	if err != nil {
		return err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	dir, err := openSCMDirectoryFor(filepath.Dir(binary), windows.FILE_LIST_DIRECTORY|0x2 /* FILE_ADD_FILE */, adminOwnsSCMFile, true)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(dir)
	old := map[string]string{}
	if rh, err := scopedSCMEntry(dir, UpgradeVersionsName, windows.FILE_GENERIC_READ, windows.FILE_OPEN, false, nil); err == nil {
		existing := os.NewFile(uintptr(rh), UpgradeVersionsName)
		if inspectSCMFileACL(rh, adminOwnsSCMFile, adminOwnsSCMFile, fileMutation) == nil {
			if data, err := io.ReadAll(io.LimitReader(existing, maxVersionRecord+1)); err == nil {
				if rec, err := ParseVersionRecord(data); err == nil {
					old = rec
				}
			}
		}
		existing.Close()
	}
	keep := map[string]bool{}
	for k := range old {
		if len(keep) < 8 {
			keep[k] = true
		}
	}
	content, err := VersionRecord(old, keep, sum, ver)
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)")
	if err != nil {
		return err
	}
	handle, err := scopedSCMEntry(dir, UpgradeJournalPrefix+rand.Text(), windows.FILE_GENERIC_WRITE|windows.DELETE, windows.FILE_CREATE, false, sd)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(handle), UpgradeVersionsName)
	defer file.Close()
	complete := false
	defer func() {
		if !complete {
			_ = markSCMDeleted(handle)
		}
	}()
	if _, err := file.Write(content); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := renameSCMEntryWith(handle, UpgradeVersionsName, true); err != nil {
		return err
	}
	complete = true
	return nil
}

// InstalledAgentSID reads only the installer's protected, trust-walked record.
func InstalledAgentSID() (string, error) {
	path, err := scmMachinePath()
	if err != nil {
		return "", err
	}
	machine, err := openSCMDirectory(path, windows.FILE_LIST_DIRECTORY, installOwnsSCMFile)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(machine)
	record, err := loadInstallRecord(machine)
	if err != nil {
		return "", err
	}
	sid, err := windows.StringToSid(record.Agent.SID)
	if err != nil || sid == nil || !sid.IsValid() {
		return "", errors.New("invalid installed agent SID")
	}
	return sid.String(), nil
}
