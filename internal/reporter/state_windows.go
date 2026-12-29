package reporter

import (
	"os"
	"path/filepath"

	account "github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/cloudpath"
	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/windows"
)

func stateDirectory() (string, error) {
	elevated, err := account.ElevatedWindows()
	if err != nil || elevated {
		return "", errAccount
	}
	base, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return "", errState
	}
	return filepath.Join(base, "AgentSmithReport"), nil
}

// platform walks local fixed drives by handle, rejecting reparse points
// in every component, foreign owners, extra grants and linked files.
func privateDir(path string, create bool) (*os.File, error) {
	if !cloudpath.Parents(path) {
		return nil, errState
	}
	if create {
		if err := platform.CreateWindowsPrivateDir(path); err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	h, err := platform.OpenWindowsPrivateObject(path, true)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func (s *store) open(name string) (*os.File, error) {
	path := filepath.Join(s.path, name)
	h, err := platform.OpenWindowsPrivateObject(path, false)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func (s *store) create(name string) (*os.File, error) {
	path := filepath.Join(s.path, name)
	h, err := platform.CreateWindowsPrivateFile(path, windows.GENERIC_WRITE)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func (s *store) removeCredential() error {
	// The verified directory handle disallows delete sharing while in use.
	return os.Remove(filepath.Join(s.path, credentialFile))
}

func (s *store) unlinkBound(name string) error { return os.Remove(filepath.Join(s.path, name)) }
func (s *store) replaceBound() error {
	source, err := windows.UTF16PtrFromString(filepath.Join(s.path, pendingFile))
	if err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(filepath.Join(s.path, deliveryFile))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(source, target, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
