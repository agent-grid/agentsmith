package service

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"

	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const installRecordName = "install.json"

type installRecord struct {
	Agent     installAccount  `json:"agent"`
	Machine   installFileID   `json:"machine_id"`
	Home      string          `json:"home"`
	HomeID    installFileID   `json:"home_id"`
	BinDir    installFileID   `json:"bin_dir_id"`
	Runner    *installAccount `json:"runner,omitempty"`
	HostID    *installFileID  `json:"runner_host_id,omitempty"`
	RunnersID *installFileID  `json:"runners_id,omitempty"`
	WorkID    *installFileID  `json:"work_id,omitempty"`
}

type installFileID struct {
	Volume uint32 `json:"volume"`
	High   uint32 `json:"high"`
	Low    uint32 `json:"low"`
}

func scopedSCMEntry(parent windows.Handle, name string, access, disposition uint32, dir bool, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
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
		ObjectName: ntName, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE, SecurityDescriptor: sd,
	}
	opts := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if dir {
		opts |= windows.FILE_DIRECTORY_FILE
	} else {
		opts |= windows.FILE_NON_DIRECTORY_FILE
	}
	var handle windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, access|windows.SYNCHRONIZE|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		&attrs, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, disposition, opts, 0, 0)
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
		return installFileID{}, errors.New("reparse points and multiply linked files are forbidden")
	}
	return installFileID{Volume: info.VolumeSerialNumber, High: info.FileIndexHigh, Low: info.FileIndexLow}, nil
}

// openSCMDirectory walks from the drive root, opening one component relative
// to the pinned parent at a time. Only add-file and add-directory rights are
// accepted from other accounts on ancestors.
func openSCMDirectory(path string, access uint32, owner func(string) bool) (windows.Handle, error) {
	return walkSCMDirectory(path, access, func(h windows.Handle, final bool) error {
		allowed := adminOwnsSCMFile
		if final {
			allowed = owner
		}
		above := uint32(fileMutation) &^ (windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA)
		return inspectSCMFileACL(h, allowed, allowed, above)
	})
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
	if err := inspectSCMFileACL(handle, installOwnsSCMFile, installOwnsSCMFile, fileMutation); err != nil {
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
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if len(body) > 4096 || dec.Decode(&record) != nil || dec.Decode(new(any)) != io.EOF || !accountName.MatchString(record.Agent.Name) || record.Agent.Role != "agent" {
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
	sddl := "O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)"
	if record.Runner != nil {
		for _, id := range []string{record.Agent.SID, record.Runner.SID} {
			sid, err := windows.StringToSid(id)
			if err != nil {
				return err
			}
			sddl += "(A;;FR;;;" + sid.String() + ")"
		}
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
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
	if err := renameSCMRecord(handle, machine, record.Runner != nil); err != nil {
		return err
	}
	complete = true
	return nil
}

func renameSCMRecord(handle, parent windows.Handle, replace bool) error {
	type renameInfo struct {
		replace uint32
		root    windows.Handle
		length  uint32
		name    uint16
	}
	u16, err := windows.UTF16FromString(installRecordName)
	if err != nil {
		return err
	}
	u16 = u16[:len(u16)-1]
	info := renameInfo{}
	size := unsafe.Sizeof(info) + uintptr(len(u16)*2)
	buf := make([]byte, size)
	data := (*renameInfo)(unsafe.Pointer(&buf[0]))
	data.root = parent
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
