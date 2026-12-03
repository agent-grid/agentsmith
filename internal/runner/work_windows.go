package runner

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/agent/provision"
	"github.com/agent-grid/agentsmith/internal/runnername"

	"golang.org/x/sys/windows"
)

func installedWorkRootID() (workRootID, error) {
	volume, index, err := provision.InstalledWorkRoot()
	return workRootID{volume, index}, err
}

func pinnedWork(root string, fn func(windows.Handle, string, string) error) error {
	name := filepath.Base(root)
	if !runnername.Valid(name) || !strings.HasPrefix(name, "windows-") {
		return errors.New("invalid Windows managed runner name")
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	parent := filepath.Join(filepath.VolumeName(sys)+`\`, "asw")
	expected, err := installedWorkRootID()
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		return err
	}
	// Omitting delete sharing pins the trusted parent while claiming or
	// removing its child. The runner account has no rights on sibling names.
	h, err := windows.CreateFile(p, windows.FILE_TRAVERSE|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	id := workRootID{info.VolumeSerialNumber, uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}
	if id != expected || id.Index == 0 || info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != windows.FILE_ATTRIBUTE_DIRECTORY {
		return errors.New("work root differs from installer-created directory")
	}
	if err := config.SystemTrust().CheckPath(parent); err != nil {
		return err
	}
	index := name[strings.LastIndexByte(name, '-')+1:]
	return fn(h, index, filepath.Join(parent, index))
}

func workIdentityPath(root string) string {
	return configRoot(root) + ".work-id"
}

// Open the child itself without following a reparse point or permitting
// rename. FILE_CREATE both claims a new directory and returns the handle.
func workEntry(parent windows.Handle, name string, access, disposition, options uint32) (*os.File, windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." || strings.ContainsAny(name, `:/\`) {
		return nil, info, errors.New("invalid workspace entry name")
	}
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, info, err
	}
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var h windows.Handle
	err = windows.NtCreateFile(&h, access|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, &oa, new(windows.IO_STATUS_BLOCK), nil, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, disposition, options|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		if status, ok := err.(windows.NTStatus); ok {
			err = status.Errno()
		}
		return nil, info, err
	}
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		windows.CloseHandle(h)
		return nil, info, err
	}
	return os.NewFile(uintptr(h), name), info, nil
}

func workFileID(info windows.ByHandleFileInformation) workRootID {
	return workRootID{info.VolumeSerialNumber, uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}
}

func deleteOpened(f *os.File) error {
	const disposition = 1 // FILE_DISPOSITION_DELETE
	flag := uint32(disposition)
	return windows.SetFileInformationByHandle(windows.Handle(f.Fd()), windows.FileDispositionInfoEx, (*byte)(unsafe.Pointer(&flag)), 4)
}

func claimWork(root string) error {
	return pinnedWork(root, func(parent windows.Handle, index, _ string) error {
		dir, info, err := workEntry(parent, index, windows.DELETE, windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE)
		if err != nil {
			return err
		}
		defer dir.Close()
		record, err := os.OpenFile(workIdentityPath(root), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return errors.Join(err, deleteOpened(dir))
		}
		err = errors.Join(json.NewEncoder(record).Encode(workFileID(info)), record.Sync(), record.Close())
		if err != nil {
			return errors.Join(err, deleteOpened(dir), os.Remove(workIdentityPath(root)))
		}
		return nil
	})
}

func claimedWork(root string, parent windows.Handle, index string, access uint32) (*os.File, error) {
	dir, info, err := workEntry(parent, index, access, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE)
	if err != nil {
		return nil, err
	}
	record, err := openRunnerFile(workIdentityPath(root), os.O_RDONLY, 0)
	if err == nil {
		defer record.Close()
		err = checkWorkIdentity(record, workFileID(info))
	}
	if err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		dir.Close()
		return nil, errors.New("refusing a replacement work directory")
	}
	return dir, nil
}

func pinClaimedWork(root string) (*os.File, error) {
	var dir *os.File
	err := pinnedWork(root, func(parent windows.Handle, index, path string) error {
		var err error
		dir, err = claimedWork(root, parent, index, 0)
		if err != nil {
			return err
		}
		if err := config.SystemTrust().CheckPath(path); err != nil {
			dir.Close()
			return err
		}
		return nil
	})
	return dir, err
}

func clearWorkDirectory(dir *os.File, depth int) error {
	if depth >= 256 {
		return errors.New("workspace exceeds cleanup depth limit")
	}
	for {
		names, err := dir.Readdirnames(128)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			f, info, err := workEntry(windows.Handle(dir.Fd()), name, windows.DELETE|windows.FILE_LIST_DIRECTORY, windows.FILE_OPEN, 0)
			if err != nil {
				return err
			}
			// A reparse point is a leaf. Delete the opened link only.
			if info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) == windows.FILE_ATTRIBUTE_DIRECTORY {
				err = clearWorkDirectory(f, depth+1)
			} else if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 && info.NumberOfLinks != 1 {
				err = errors.New("multiply linked workspace file")
			}
			if err == nil {
				err = deleteOpened(f)
			}
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
		}
	}
	return nil
}

func releaseWork(root string) error {
	return pinnedWork(root, func(parent windows.Handle, index, _ string) error {
		dir, err := claimedWork(root, parent, index, windows.DELETE|windows.FILE_LIST_DIRECTORY)
		if err == nil {
			defer dir.Close()
			if err := clearWorkDirectory(dir, 0); err != nil {
				return err
			}
			if err := deleteOpened(dir); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(workIdentityPath(root)); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}
