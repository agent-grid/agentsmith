//go:build !windows

package cloud

import (
	"os"
	"path/filepath"
)

func writeHistory(path, page string) bool {
	dir := filepath.Dir(path)
	parent, err := os.Lstat(dir)
	if err != nil || !parent.IsDir() || parent.Mode().Perm() != 0700 ||
		!trustedParent(path) || !privateObject(dir, parent) {
		return false
	}

	// Stage in the checked directory. A hard link publishes the complete
	// report without ever opening or replacing an existing destination.
	f, err := os.CreateTemp(dir, ".cloud-history-")
	if err != nil {
		return false
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return false
	}
	defer removeHistoryStage(f.Name(), st)
	if !writeHistoryStage(f, st, page) {
		f.Close()
		return false
	}
	if f.Close() != nil || !privateHistoryStage(f.Name(), st) {
		return false
	}
	return os.Link(f.Name(), path) == nil
}

// Never clean up a replacement if the staging name changed hands.
func removeHistoryStage(path string, opened os.FileInfo) {
	if st, err := os.Lstat(path); err == nil && os.SameFile(st, opened) {
		os.Remove(path)
	}
}

func writeHistoryStage(f *os.File, st os.FileInfo, page string) bool {
	// Restore bits removed by umask on our own descriptor. On macOS even
	// 0600 can carry an inherited ACL, so check before the first byte.
	if f.Chmod(0600) != nil || !privateHistoryStage(f.Name(), st) {
		return false
	}
	if _, err := f.WriteString(page); err != nil {
		return false
	}
	_, err := f.WriteString("\n")
	return err == nil && f.Sync() == nil
}

func privateHistoryStage(path string, opened os.FileInfo) bool {
	st, err := os.Lstat(path)
	return err == nil && os.SameFile(st, opened) && st.Mode().IsRegular() &&
		st.Mode().Perm() == 0600 && privateObject(path, st)
}
