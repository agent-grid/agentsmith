package upgrade

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/service"
)

// Names in the binary's directory.
// On Windows `service uninstall agent` removes these too (see service).
const (
	tempPrefix  = service.UpgradeTempPrefix  // staged downloads and swap links
	journalName = service.UpgradeJournalName // durable swap phases (F4)
	journalTemp = service.UpgradeJournalPrefix
)

// protectedDir is the binary's directory, checked once and then used only
// through one handle (design review F2): every ancestor of its physical path
// belongs to a trusted owner and is closed to group and other write and to
// ACL grants (config.Trust), the
// directory is held open by os.Root, and its identity (device and inode) is
// checked again before every link, rename and exec.
type protectedDir struct {
	path  string // physical path
	root  *os.Root
	lock  *os.File
	dev   uint64
	ino   uint64
	trust config.Trust
	hook  func(step string) error
}

// checkAncestry requires the path to be trusted by trust (config.Trust, the
// agent's ACL-aware rule): every directory from / down, including those
// reached through a symlink, and the directory itself owned by the trusted
// uid or root, closed to group and other write, and without an ACL entry that
// lets another account change it. A sticky world-writable directory such as
// /tmp fails. It then resolves the physical path and returns its identity.
func checkAncestry(path string, trust config.Trust) (string, dirID, error) {
	if err := trust.CheckPath(path); err != nil {
		return "", dirID{}, fmt.Errorf("%v; another account could swap the binary", err)
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", dirID{}, fmt.Errorf("cannot resolve %s", path)
	}
	physical = filepath.Clean(physical)
	if !filepath.IsAbs(physical) {
		return "", dirID{}, errors.New("binary directory must be absolute")
	}
	info, err := os.Lstat(physical)
	if err != nil {
		return "", dirID{}, fmt.Errorf("cannot inspect %s", physical)
	}
	dev, ino, ok := platform.FileID(info)
	if !ok {
		return "", dirID{}, fmt.Errorf("cannot inspect %s", physical)
	}
	if !info.Mode().IsDir() {
		return "", dirID{}, fmt.Errorf("%s is not a directory", physical)
	}
	return physical, dirID{dev: dev, ino: ino}, nil
}

// dirID is a directory's device and inode.
type dirID struct{ dev, ino uint64 }

func openProtected(dir string, trust config.Trust, hook func(string) error) (*protectedDir, error) {
	physical, st, err := checkAncestry(dir, trust)
	if err != nil {
		return nil, err
	}
	lock, err := platform.OpenDirNoFollow(physical)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s", physical)
	}
	d := &protectedDir{path: physical, lock: lock, dev: st.dev, ino: st.ino, trust: trust, hook: hook}
	if err := d.sameFile(lock.Stat()); err != nil {
		lock.Close()
		return nil, err
	}
	if err := platform.Lock(lock, false, true); err != nil {
		lock.Close()
		return nil, errors.New("another agentsmith upgrade or rollback is running on this binary")
	}
	root, err := os.OpenRoot(physical)
	if err != nil {
		lock.Close()
		return nil, fmt.Errorf("cannot open %s", physical)
	}
	d.root = root
	if err := d.sameFile(root.Stat(".")); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *protectedDir) sameFile(info os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	dev, ino, ok := platform.FileID(info)
	if !ok || dev != d.dev || ino != d.ino {
		return fmt.Errorf("%s changed while it was being checked", d.path)
	}
	return nil
}

// recheck confirms the path still names the directory the handle holds and
// that its ancestry is still protected. It runs before every link, rename and
// exec.
func (d *protectedDir) recheck() error {
	physical, st, err := checkAncestry(d.path, d.trust)
	if err != nil {
		return err
	}
	if physical != d.path || st.dev != d.dev || st.ino != d.ino {
		return fmt.Errorf("%s changed during the upgrade", d.path)
	}
	return d.sameFile(d.root.Stat("."))
}

func (d *protectedDir) Close() {
	if d.root != nil {
		d.root.Close()
	}
	if d.lock != nil {
		d.lock.Close()
	}
}

func (d *protectedDir) step(name string) error {
	if err := d.syncDir(); err != nil {
		return err
	}
	if d.hook != nil {
		return d.hook(name)
	}
	return nil
}

func (d *protectedDir) syncDir() error {
	f, err := d.root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// entry is one file in the directory, opened without following links.
type entry struct {
	name   string
	sha256 string
	info   os.FileInfo
	uid    uint32
}

// hashEntry opens name in the directory without following a link and without
// blocking, requires a regular file and hashes it from that one descriptor.
func (d *protectedDir) hashEntry(name string) (*entry, error) {
	f, err := platform.RootOpenNoFollow(d.root, name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, fmt.Errorf("%s cannot be opened safely", name)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	uid, ok := platform.FileUID(info)
	if !info.Mode().IsRegular() || !ok {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return &entry{name: name, sha256: hex.EncodeToString(h.Sum(nil)), info: info, uid: uid}, nil
}

// trustedEntry is hashEntry plus the rule that no other account can write
// the bytes (F2): owned by owner, without group or other write, and without
// an ACL entry granting another account write (config.Trust). A file that
// fails is never run, kept as a rollback candidate or normalised into one.
func (d *protectedDir) trustedEntry(name string, owner uint32) (*entry, error) {
	e, err := d.hashEntry(name)
	if err != nil {
		return nil, err
	}
	full := filepath.Join(d.path, name)
	if e.uid == owner && e.info.Mode().Perm()&0o022 == 0 {
		// An ACL can grant another account write access whatever the mode.
		if err := d.trust.CheckInfo(full, e.info); err != nil {
			return nil, fmt.Errorf("%v; it is not trusted as a binary to run or keep", err)
		}
		return e, nil
	}
	return nil, fmt.Errorf("%s is writable by another account (owner uid %d, mode %04o); it is not trusted as a binary to run or keep. Reinstall it with the installer, or make it owned by uid %d with mode 0755 yourself", full, e.uid, e.info.Mode().Perm(), owner)
}

func (d *protectedDir) link(from, to string) error {
	if err := d.recheck(); err != nil {
		return err
	}
	return d.root.Link(from, to)
}

func (d *protectedDir) rename(from, to string) error {
	if err := d.recheck(); err != nil {
		return err
	}
	return d.root.Rename(from, to)
}

func randomName(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// leftovers lists names with a prefix, without following anything.
func (d *protectedDir) leftovers(prefix string) ([]string, error) {
	f, err := d.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	return out, nil
}
