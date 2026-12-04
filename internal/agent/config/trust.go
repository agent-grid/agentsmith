package config

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// FileOwner is the part of a file's metadata that the trust check reads.
type FileOwner struct {
	UID  uint32
	Mode fs.FileMode
	// ACLWrite names an ACL entry that lets an account other than the owner
	// (or root) write or change the file, such as "group:staff allow
	// add_file". Empty when there is none.
	ACLWrite string
}

// Trust decides whether this process may act on agent state at a path.
//
// CheckPath walks the path the way the kernel resolves it, one component at a
// time from /. Every directory it passes through, including those reached only
// by following a symlink, and the final file must be owned by EUID or root,
// must not be writable by group or others (sticky directories such as /tmp
// get no exemption), and must carry no ACL entry granting another account
// write access. A symlink must itself be owned by EUID or root; the walk then
// continues on its target. When the check passes, no other account can
// rename, replace or redirect anything along the path, so opening or
// executing it by path afterwards reaches the object that was checked.
//
// The fields are a seam so tests can simulate other owners and root.
type Trust struct {
	EUID     int
	Lstat    func(string) (FileOwner, error)
	Readlink func(string) (string, error)
}

// SystemTrust checks real files for the process's effective UID.
func SystemTrust() Trust {
	return Trust{EUID: os.Geteuid(), Lstat: lstatOwner, Readlink: os.Readlink}
}

// maxSymlinks matches the Linux kernel's limit before ELOOP.
const maxSymlinks = 40

// CheckPath returns a one-line, actionable error when path is not trusted.
// A missing component yields an error wrapping fs.ErrNotExist.
func (t Trust) CheckPath(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s: agent state paths must be absolute", path)
	}
	if err := t.checkEntry("/"); err != nil {
		return err
	}
	// dir never contains a symlink, so ".." is simply its parent, as for the
	// kernel.
	dir, pending, links := "/", components(path), 0
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case ".":
			continue
		case "..":
			dir = filepath.Dir(dir)
			continue
		}
		next := filepath.Join(dir, name)
		owner, err := t.Lstat(next)
		if err != nil {
			return fmt.Errorf("%s: could not inspect: %w", next, unwrapPathError(err))
		}
		if owner.Mode&fs.ModeSymlink != 0 {
			// Its directory is already trusted, so only its owner, who could
			// delete it in a sticky directory, and (on macOS) its own ACL
			// matter; its mode bits mean nothing.
			if err := t.checkUID(next, owner); err != nil {
				return err
			}
			if err := checkACL(next, owner); err != nil {
				return err
			}
			if links++; links > maxSymlinks {
				return fmt.Errorf("%s: too many levels of symbolic links", path)
			}
			target, err := t.Readlink(next)
			if err != nil {
				return fmt.Errorf("%s: could not read link: %w", next, unwrapPathError(err))
			}
			if filepath.IsAbs(target) {
				dir = "/"
			}
			pending = append(components(target), pending...)
			continue
		}
		if err := t.checkOwner(next, owner); err != nil {
			return err
		}
		if len(pending) > 0 && !owner.Mode.IsDir() {
			return fmt.Errorf("%s: not a directory", next)
		}
		dir = next
	}
	return nil
}

func components(path string) []string {
	var parts []string
	for _, part := range strings.Split(path, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

func (t Trust) checkEntry(path string) error {
	owner, err := t.Lstat(path)
	if err != nil {
		return fmt.Errorf("%s: could not inspect: %w", path, unwrapPathError(err))
	}
	return t.checkOwner(path, owner)
}

func (t Trust) checkUID(path string, owner FileOwner) error {
	if owner.UID != 0 && int64(owner.UID) != int64(t.EUID) {
		return fmt.Errorf("%s is owned by uid %d; agent state and every directory on its path must be owned by uid %d or root (fix the owner or move AGENTSMITH_HOME)",
			path, owner.UID, t.EUID)
	}
	return nil
}

func (t Trust) checkOwner(path string, owner FileOwner) error {
	if err := t.checkUID(path, owner); err != nil {
		return err
	}
	if owner.Mode.Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by group or others (mode %s); agent state and every directory on its path must not be (remove that write access or move AGENTSMITH_HOME)",
			path, owner.Mode)
	}
	return checkACL(path, owner)
}

func checkACL(path string, owner FileOwner) error {
	if owner.ACLWrite != "" {
		return fmt.Errorf("%s has an ACL entry that lets another account change it (%s); remove it (chmod -a on macOS, setfacl -x on Linux) or move AGENTSMITH_HOME",
			path, owner.ACLWrite)
	}
	return nil
}

// CheckInfo applies the owner, mode and ACL rule to one opened file. Its
// directory must already be trusted, so path still names that file.
func (t Trust) CheckInfo(path string, info fs.FileInfo) error {
	owner, ok := ownerOf(info)
	if !ok {
		return fmt.Errorf("%s: could not read file owner", path)
	}
	acl, err := aclWrite(path, owner.UID)
	if err != nil {
		return fmt.Errorf("%s: could not read ACL: %w", path, err)
	}
	owner.ACLWrite = acl
	return t.checkOwner(path, owner)
}

func lstatOwner(path string) (FileOwner, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return FileOwner{}, err
	}
	owner, ok := ownerOf(info)
	if !ok {
		return FileOwner{}, errOwnerUnavailable
	}
	if owner.Mode&fs.ModeSymlink == 0 || symlinkACLs {
		if owner.ACLWrite, err = aclWrite(path, owner.UID); err != nil {
			return FileOwner{}, fmt.Errorf("read ACL: %w", err)
		}
	}
	return owner, nil
}

// ownerOf reads the owner's uid (syscall.Stat_t on darwin and linux; none
// on Windows, so every check there fails).
func ownerOf(info fs.FileInfo) (FileOwner, bool) {
	uid, ok := platform.FileUID(info)
	if !ok {
		return FileOwner{}, false
	}
	return FileOwner{UID: uid, Mode: info.Mode()}, true
}

func unwrapPathError(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// darwinWriteRights are the macOS ACL rights that let a holder change a file
// or a directory's entries, delete it, or take it over. "delete" on the item
// itself authorizes removing it regardless of its parent's permissions.
var darwinWriteRights = map[string]bool{
	"write": true, "append": true, "add_file": true, "add_subdirectory": true, "delete_child": true,
	"delete": true, "writeattr": true, "writeextattr": true, "writesecurity": true, "chown": true,
}

// aclEntry matches one ACL line of `ls -lde`, e.g.
// " 0: group:everyone deny delete" or " 1: user:alice inherited allow add_file,search".
var aclEntry = regexp.MustCompile(`^ *[0-9]+: (.+?)( inherited)? (allow|deny) ([a-z_,]+)$`)

// parseDarwinACL reads `ls -lde PATH` output: the long listing line, then one
// line per ACL entry. Deny entries and grants to the owner or root are
// harmless. Any line it cannot read is an error, so the check fails closed.
func parseDarwinACL(out string) (string, error) {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	fields := strings.Fields(lines[0])
	if len(fields) < 3 {
		return "", errors.New("unrecognised ls output")
	}
	owner := fields[2]
	for _, line := range lines[1:] {
		m := aclEntry.FindStringSubmatch(line)
		if m == nil {
			return "", fmt.Errorf("unrecognised ACL entry %q", line)
		}
		who, kind := m[1], m[3]
		if kind != "allow" || who == "user:"+owner || who == "user:root" {
			continue
		}
		for _, right := range strings.Split(m[4], ",") {
			if darwinWriteRights[right] {
				return who + " allow " + right, nil
			}
		}
	}
	return "", nil
}

// POSIX ACL xattr layout (linux/posix_acl_xattr.h): a little-endian uint32
// version 2, then 8-byte entries {uint16 tag, uint16 perm, uint32 id}.
const (
	posixACLVersion = 2
	posixACLUser    = 0x02
	posixACLGroup   = 0x08
	posixACLWrite   = 0x02
)

// parsePosixACL reports a named user or group entry with write permission in
// a system.posix_acl_access value. Named entries for the owner or root are
// harmless. The owning group and others are covered by the mode bits.
func parsePosixACL(data []byte, owner uint32) (string, error) {
	if len(data) < 4 || binary.LittleEndian.Uint32(data) != posixACLVersion || (len(data)-4)%8 != 0 {
		return "", errors.New("unrecognised POSIX ACL")
	}
	for entry := data[4:]; len(entry) > 0; entry = entry[8:] {
		tag := binary.LittleEndian.Uint16(entry)
		perm := binary.LittleEndian.Uint16(entry[2:])
		id := binary.LittleEndian.Uint32(entry[4:])
		if perm&posixACLWrite == 0 {
			continue
		}
		switch {
		case tag == posixACLUser && id != owner && id != 0:
			return fmt.Sprintf("user:%d allow write", id), nil
		case tag == posixACLGroup:
			return fmt.Sprintf("group:%d allow write", id), nil
		}
	}
	return "", nil
}
