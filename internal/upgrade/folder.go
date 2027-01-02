package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
)

// Folder is the protected folder of `agentsmith upgrade` for the server's
// updater (SPEC.md §9.2): checked once, held open and locked, and checked
// again before every rename and exec.
type Folder struct {
	d *protectedDir
	// Sync makes a file or folder durable. Tests that write very often set
	// another one.
	Sync func(*os.File) error
}

// ErrBusy says that another upgrade, rollback or update holds the folder.
var ErrBusy = errors.New("another agentsmith upgrade or rollback is running on this binary")

// writeTemp names a file of WriteFile that is not in place yet.
const writeTemp = ".agentsmith-write-"

// OpenFolder checks, opens and locks path, until Close.
func OpenFolder(path string, trust config.Trust) (*Folder, error) {
	d, err := openProtected(path, trust, nil)
	if err != nil {
		return nil, err
	}
	return &Folder{d: d, Sync: (*os.File).Sync}, nil
}

// Close releases the lock.
func (f *Folder) Close() { f.d.Close() }

// Path is the folder's physical path.
func (f *Folder) Path() string { return f.d.path }

// Recheck confirms that the path still names this folder and is protected.
func (f *Folder) Recheck() error { return f.d.recheck() }

// FinishInterrupted finishes a swap that `agentsmith upgrade` left behind, as
// the next upgrade would, and removes staged leftovers.
func (f *Folder) FinishInterrupted(live string) error {
	_, err := f.d.recoverSwap(live)
	return err
}

// Hash is the SHA-256 of a regular file here. A missing one: fs.ErrNotExist.
func (f *Folder) Hash(name string) (string, error) {
	e, err := f.d.hashEntry(name)
	if err != nil {
		return "", err
	}
	return e.sha256, nil
}

// Trusted is Hash for a file that no other account than owner can write.
func (f *Folder) Trusted(name string, owner uint32) (string, fs.FileInfo, error) {
	e, err := f.d.trustedEntry(name, owner)
	if err != nil {
		return "", nil, err
	}
	return e.sha256, e.info, nil
}

// Stage puts a program with this digest beside the one it will replace, with
// that one's owner and mode 0755, and returns its name.
func (f *Folder) Stage(src io.Reader, digest string, like fs.FileInfo) (name string, err error) {
	name = randomName(tempPrefix)
	w, err := platform.RootOpenNoFollow(f.d.root, name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", fmt.Errorf("could not create a file in %s: %w", f.d.path, err)
	}
	defer func() {
		w.Close()
		if err != nil {
			f.d.root.Remove(name)
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(src, maxBinary+1)); err != nil {
		return "", fmt.Errorf("could not write the program: %w", err)
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return "", errors.New("the program does not have the expected SHA-256")
	}
	if os.Geteuid() == 0 {
		uid, gid, ok := platform.FileOwner(like)
		if !ok {
			return "", errors.New("could not read the owner of the installed program")
		}
		if err := w.Chown(int(uid), int(gid)); err != nil {
			return "", errors.New("could not set the owner of the program")
		}
	}
	if err := w.Chmod(0755); err != nil {
		return "", errors.New("could not make the program executable")
	}
	if err := f.Sync(w); err != nil {
		return "", fmt.Errorf("could not write the program: %w", err)
	}
	return name, nil
}

// Replace renames a staged file over live, and makes that durable.
func (f *Folder) Replace(staged, live string) error {
	if err := f.d.rename(staged, live); err != nil {
		return err
	}
	return f.syncFolder(".")
}

// WriteFile writes a file whole or not at all: temp file, fsync, rename, and
// fsync of its folder. name may be in a subfolder.
func (f *Folder) WriteFile(name string, mode fs.FileMode, write func(io.Writer) error) (err error) {
	temp := filepath.Join(filepath.Dir(name), randomName(writeTemp))
	w, err := platform.RootOpenNoFollow(f.d.root, temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() {
		w.Close()
		if err != nil {
			f.d.root.Remove(temp)
		}
	}()
	if err := write(w); err != nil {
		return err
	}
	if err := w.Chmod(mode); err != nil {
		return err
	}
	if err := f.Sync(w); err != nil {
		return err
	}
	if err := f.d.rename(temp, name); err != nil {
		return err
	}
	return f.syncFolder(filepath.Dir(name))
}

func (f *Folder) syncFolder(name string) error {
	dir, err := f.d.root.Open(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	return f.Sync(dir)
}

// Open opens a regular file here for reading, without following a link.
func (f *Folder) Open(name string) (*os.File, error) {
	file, err := platform.RootOpenNoFollow(f.d.root, name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	return file, nil
}

// Mkdir makes a subfolder that everybody may read, if it is not there.
func (f *Folder) Mkdir(name string) error {
	if err := f.d.root.Mkdir(name, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := f.d.root.Lstat(name)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("%s is not a folder", name)
	}
	return f.d.root.Chmod(name, 0755) // whatever the umask
}

// Remove removes a file or a whole subfolder, if it is there.
func (f *Folder) Remove(name string) error {
	if err := f.d.root.RemoveAll(name); err != nil {
		return err
	}
	return f.syncFolder(".")
}

// RemoveUnfinished removes what a killed WriteFile left behind.
func (f *Folder) RemoveUnfinished() {
	names, _ := f.d.leftovers(writeTemp)
	for _, n := range names {
		_ = f.d.root.Remove(n)
	}
}

// List are the names in the folder that begin with prefix.
func (f *Folder) List(prefix string) ([]string, error) { return f.d.leftovers(prefix) }

// RunProgram runs a program the way an upgrade runs a staged one: as root with
// the rights of nobody, a clean environment and at most 10 seconds.
func RunProgram(ctx context.Context, program string, args ...string) (string, error) {
	return runBinary(ctx, program, args, nil)
}

// ProgramVersion reads what `<program> version` printed.
func ProgramVersion(out string) (string, bool) { return parseVersionOutput(out) }

// PackageOwned reports whether a package manager owns the file at path.
func PackageOwned(path string) bool { return packageOwned(path) }

// ReleaseFile is the name of the program for a platform in a release.
func ReleaseFile(goos, goarch string) string { return manifestName(goos, goarch) }

// IsDigest reports whether s is a SHA-256 in lower-case hex.
func IsDigest(s string) bool { return hexDigest.MatchString(s) }
