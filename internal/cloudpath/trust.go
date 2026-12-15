//go:build !windows

// Package cloudpath checks filesystem ancestry before creating hosted data or
// reporter state. Callers still verify the opened object and its private mode.
package cloudpath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	account "github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
)

// Parents requires a clean absolute path. Missing trailing directories may
// be created privately under a trusted parent. A sticky system temp directory
// protects an existing child but must not host predictable new paths.
func Parents(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	dir := filepath.Dir(path)
	_, err := os.Lstat(path)
	return ancestor(dir, err == nil)
}

func ancestor(path string, childExists bool) bool {
	parent := filepath.Dir(path)
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && parent != path {
		return ancestor(parent, false)
	}
	if err != nil || !st.IsDir() {
		return false
	}
	uid, ok := platform.FileUID(st)
	if !ok || uid != 0 && uid != uint32(os.Geteuid()) {
		return false
	}
	if st.Mode().Perm()&0022 != 0 {
		if uid != 0 || st.Mode()&os.ModeSticky == 0 || !childExists {
			return false
		}
	} else if runtime.GOOS == "darwin" && account.SystemTrust().CheckInfo(path, st) != nil {
		return false
	}
	return parent == path || ancestor(parent, true)
}
