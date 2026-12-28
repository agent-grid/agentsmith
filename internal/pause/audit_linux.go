package pause

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/service"
)

// This file reads the machine for the audit. It changes nothing.

const maxText = 32 << 20 // more than any file of a distribution's /etc

func (linux) Lstat(name string) (node, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return node{}, err
	}
	uid, gid, _ := platform.FileOwner(info)
	n := node{Mode: info.Mode(), UID: int(uid), GID: int(gid)}
	perm := n.Mode.Perm()
	// Most files need no second look: an ACL can allow no more than the bits of
	// the group say, and only what others can't do anyway matters.
	if n.Mode&fs.ModeSymlink == 0 && perm>>3&^perm&0o3 != 0 {
		acl, err := attribute(name, "system.posix_acl_access")
		if err != nil {
			return node{}, err
		}
		n.ACL = len(acl) > 0
	}
	if n.Mode.IsRegular() && perm&0o111 != 0 {
		caps, err := attribute(name, "security.capability")
		if err != nil {
			return node{}, err
		}
		n.Caps = countsHere(caps)
	}
	return n, nil
}

// attribute reads an extended attribute, and nothing if there is none.
func attribute(name, attr string) ([]byte, error) {
	data := make([]byte, 64<<10) // the most that the kernel keeps in one
	n, err := syscall.Getxattr(name, attr, data)
	if errors.Is(err, syscall.ENODATA) || errors.Is(err, syscall.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", attr, err)
	}
	return data[:n], nil
}

func (linux) Readlink(name string) (string, error) { return os.Readlink(name) }

func (linux) List(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, err
}

func (linux) Text(name string) ([]byte, error) {
	f, err := platform.OpenNoFollow(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(errors.New("not a plain file"), err)
	}
	start := make([]byte, 4)
	n, err := io.ReadFull(f, start)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	if string(start) == "\x7fELF" {
		return nil, nil
	}
	rest, err := io.ReadAll(io.LimitReader(f, maxText))
	if len(rest) == maxText {
		err = errors.New("too large")
	}
	return append(start[:n], rest...), err
}

const (
	systemdName = "org.freedesktop.systemd1"
	systemdPath = "/org/freedesktop/systemd1"
)

func (linux) Systemd() ([]sysUnit, error) {
	ask := func(object string, args ...string) ([]byte, error) {
		out, err := run(busctl, append([]string{"--json=short", "call", systemdName, object}, args...)...)
		return []byte(out), err
	}
	loaded, err1 := ask(systemdPath, systemdName+".Manager", "ListUnits")
	files, err2 := ask(systemdPath, systemdName+".Manager", "ListUnitFiles")
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	names, unused, err := parseUnitNames(loaded, files)
	if err != nil {
		return nil, err
	}
	var units []sysUnit
	var failed error
	for _, name := range names {
		// All interfaces in one call, as systemctl show does it.
		out, err := ask(unitObject(name), "org.freedesktop.DBus.Properties", "GetAll", "s", "")
		if err == nil {
			var u sysUnit
			if u, err = parseSysUnit(out); u.Name != "" {
				u.Unused = unused[name]
				units = append(units, u)
			}
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", name, err))
		}
	}
	return units, failed
}

func (linux) Sockets() ([]string, error) {
	unix, err := os.ReadFile("/proc/net/unix")
	if err != nil {
		return nil, err
	}
	var tcp []byte
	for _, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) { // a kernel without IPv6 has no tcp6
			return nil, err
		}
		tcp = append(tcp, data...)
	}
	return parseSockets(string(unix), string(tcp)), nil
}

func (linux) Agent(name string) (program, home string, err error) {
	account, err := user.Lookup(name)
	if err != nil {
		return "", "", errors.New("there is no such account")
	}
	u, err := service.FindAgent(service.FindOptions{Caller: account})
	switch {
	case err != nil:
		return "", "", err
	case u == nil:
		return "", "", errors.New("no service of the agent was found")
	case u.Account != name:
		return "", "", errors.New("the agent's service runs as another account")
	}
	return u.Binary, u.Home, nil
}
