package runner

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/runnername"

	"golang.org/x/sys/windows"
)

// TODO(SPEC §3.6): installation must CREATE_NEW the short work root and
// supply its file identity from administrator-controlled state to the broker.
// A directory that merely has the expected path or ACL proves no provenance.
type workRootID struct {
	Volume uint32
	Index  uint64
}

func installedWorkRootID() (workRootID, error) {
	return workRootID{}, errors.New("installer work root identity unavailable")
}

func pinnedWork(root string, fn func(string) error) error {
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
	if err := config.SystemTrust().CheckPath(parent); err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		return err
	}
	// Omitting delete sharing pins the trusted parent while claiming or
	// removing its child. The runner account has no rights on sibling names.
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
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
	return fn(filepath.Join(parent, name[strings.LastIndexByte(name, '-')+1:]))
}

// Record the newly created directory's identity outside the work tree.
// If a remove is retried after the name was reused, it cannot erase the
// replacement. The parent stays pinned throughout both operations.
const workIdentityName = ".agentsmith-work-id"

func directoryID(path string) (workRootID, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return workRootID{}, err
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return workRootID{}, err
	}
	defer windows.CloseHandle(h)
	var stat windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &stat); err != nil {
		return workRootID{}, err
	}
	if stat.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != windows.FILE_ATTRIBUTE_DIRECTORY {
		return workRootID{}, errors.New("invalid runner work directory")
	}
	return workRootID{stat.VolumeSerialNumber, uint64(stat.FileIndexHigh)<<32 | uint64(stat.FileIndexLow)}, nil
}
func claimWork(root string) error {
	return pinnedWork(root, func(path string) error {
		if err := os.Mkdir(path, 0700); err != nil {
			return err
		}
		id, err := directoryID(path)
		if err != nil {
			return errors.Join(err, os.Remove(path))
		}
		f, err := os.OpenFile(filepath.Join(root, workIdentityName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return errors.Join(err, os.Remove(path))
		}
		err = errors.Join(json.NewEncoder(f).Encode(id), f.Close())
		if err != nil {
			return errors.Join(err, os.Remove(path))
		}
		return nil
	})
}
func releaseWork(root string) error {
	return pinnedWork(root, func(path string) error {
		got, err := directoryID(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		f, err := openRunnerFile(filepath.Join(root, workIdentityName), os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		var expected workRootID
		if err := json.NewDecoder(io.LimitReader(f, 256)).Decode(&expected); err != nil {
			return err
		}
		if expected.Index == 0 || got != expected {
			return errors.New("refusing to remove a replacement work directory")
		}
		return os.RemoveAll(path)
	})
}
