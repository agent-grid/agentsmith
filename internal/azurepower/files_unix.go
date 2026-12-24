//go:build !windows

package azurepower

import (
	"os"
	"path/filepath"
	"syscall"
)

// nonBlock keeps the open of a pipe from waiting for its other end.
const nonBlock = syscall.O_NONBLOCK

// ownerOf is the user id that owns a file. Only tests change it.
var ownerOf = func(fi os.FileInfo) (uint32, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// openKey opens the key file at the absolute path abs, or says in fixed
// words why it can't be trusted: only the user this process runs as may be
// able to read it or to put another file in its place.
func openKey(abs string) (*os.File, string) {
	self := uint32(os.Geteuid())
	// The directory first: who owns it or can write there can swap the file.
	dir, err := os.Stat(filepath.Dir(abs))
	if err != nil || !dir.IsDir() {
		return nil, "can't be opened"
	}
	if owner, ok := ownerOf(dir); !ok || (owner != self && owner != 0) {
		return nil, "its directory is not owned by the user this runs as, or root"
	}
	if dir.Mode().Perm()&0o022 != 0 {
		return nil, "its directory is writable by group or others"
	}
	// O_NOFOLLOW refuses a symbolic link.
	f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_NOFOLLOW|nonBlock, 0)
	if err != nil {
		if fi, statErr := os.Lstat(abs); statErr == nil && !fi.Mode().IsRegular() {
			return nil, "is not a regular file"
		}
		return nil, "can't be opened"
	}
	// The open file is what is checked, not the name again.
	reason := ""
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		reason = "is not a regular file"
	} else if owner, ok := ownerOf(fi); !ok || owner != self {
		reason = "is not owned by the user this runs as"
	} else if fi.Mode().Perm()&0o077 != 0 {
		reason = "is open to group or others (want mode 0600)"
	}
	if reason != "" {
		f.Close()
		return nil, reason
	}
	return f, ""
}
