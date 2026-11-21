package config

import (
	"errors"
	"syscall"
)

// symlinkACLs: Linux symlinks carry no POSIX ACL, and getxattr would follow
// the link, so links are judged by owner only.
const symlinkACLs = false

// aclWrite reports a named POSIX ACL entry on path that grants write. path is
// never a symlink here (the caller has just lstat'ed it in a trusted
// directory), so getxattr following links reads the same file.
func aclWrite(path string, owner uint32) (string, error) {
	const name = "system.posix_acl_access"
	size, err := syscall.Getxattr(path, name, nil)
	if errors.Is(err, syscall.ENODATA) || errors.Is(err, syscall.ENOTSUP) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	data := make([]byte, size)
	if size, err = syscall.Getxattr(path, name, data); err != nil {
		return "", err
	}
	return parsePosixACL(data[:size], owner)
}
