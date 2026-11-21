package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// FileOwner is the part of a file's metadata that the trust check reads.
type FileOwner struct {
	UID  uint32
	Mode fs.FileMode
}

// Trust decides whether this process may act on agent state at a path. A
// path is trusted when it and every ancestor up to / are owned by EUID or
// root and none is writable by group or others. Shared sticky directories
// such as /tmp are writable by others, so they do not qualify. Symlinks along
// the way are judged by the directory that holds them, and the resolved path
// is checked again.
//
// The fields are a seam so tests can simulate other owners and root.
type Trust struct {
	EUID         int
	Lstat        func(string) (FileOwner, error)
	EvalSymlinks func(string) (string, error)
}

// SystemTrust checks real files for the process's effective UID.
func SystemTrust() Trust {
	return Trust{EUID: os.Geteuid(), Lstat: lstatOwner, EvalSymlinks: filepath.EvalSymlinks}
}

// CheckPath returns a one-line, actionable error when path is not trusted.
func (t Trust) CheckPath(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s: agent state paths must be absolute", path)
	}
	path = filepath.Clean(path)
	if err := t.checkChain(path); err != nil {
		return err
	}
	if t.EvalSymlinks == nil {
		return nil
	}
	resolved, err := t.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("%s: could not resolve: %w", path, unwrapPathError(err))
	}
	if resolved = filepath.Clean(resolved); resolved != path {
		return t.checkChain(resolved)
	}
	return nil
}

func (t Trust) checkChain(path string) error {
	for p := path; ; p = filepath.Dir(p) {
		owner, err := t.Lstat(p)
		if err != nil {
			return fmt.Errorf("%s: could not inspect: %w", p, unwrapPathError(err))
		}
		if err := t.checkOwner(p, owner); err != nil {
			return err
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

func (t Trust) checkOwner(path string, owner FileOwner) error {
	if owner.UID != 0 && int64(owner.UID) != int64(t.EUID) {
		return fmt.Errorf("%s is owned by uid %d; agent state and every parent directory must be owned by uid %d or root (fix the owner or move AGENTSMITH_HOME)",
			path, owner.UID, t.EUID)
	}
	// A symlink's own mode bits mean nothing; who may replace it is decided
	// by its directory, which the walk checks next.
	if owner.Mode&fs.ModeSymlink == 0 && owner.Mode.Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by group or others (mode %s); agent state and every parent directory must not be (remove that write access or move AGENTSMITH_HOME)",
			path, owner.Mode)
	}
	return nil
}

// CheckInfo applies the owner and mode rule to one already opened file.
func (t Trust) CheckInfo(path string, info fs.FileInfo) error {
	owner, ok := ownerOf(info)
	if !ok {
		return fmt.Errorf("%s: could not read file owner", path)
	}
	return t.checkOwner(path, owner)
}

func lstatOwner(path string) (FileOwner, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return FileOwner{}, err
	}
	owner, ok := ownerOf(info)
	if !ok {
		return FileOwner{}, errors.New("file owner unavailable")
	}
	return owner, nil
}

// ownerOf reads the owner from syscall.Stat_t, which has a uint32 Uid on
// both darwin and linux.
func ownerOf(info fs.FileInfo) (FileOwner, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileOwner{}, false
	}
	return FileOwner{UID: st.Uid, Mode: info.Mode()}, true
}

func unwrapPathError(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}
