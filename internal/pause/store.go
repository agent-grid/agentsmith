//go:build unix

package pause

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
)

// store is the state folder, which only root can enter, with the state and the
// audit file. The lock is on the folder itself. The installer makes it and a
// first state. The hold is in a folder of its own.
type store struct {
	dir   string
	run   string // of the hold
	trust config.Trust
	wait  time.Duration // for the lock
}

const (
	stateName = "state.json"
	maxState  = 1 << 20
)

// folder opens the state folder, if it is root's alone. Nothing is read from
// another one or written to it.
func (s store) folder() (*os.File, error) {
	d, err := platform.OpenDirNoFollow(s.dir)
	if err != nil {
		return nil, err
	}
	info, err := d.Stat()
	if err != nil || info.Mode().Perm()&0o077 != 0 || s.trust.CheckPath(s.dir) != nil {
		d.Close()
		return nil, errors.New("the state folder is not root's alone")
	}
	return d, nil
}

func (s store) Lock() (func(), error) {
	d, err := s.folder()
	if err != nil {
		return nil, refuse(codeState).because(err)
	}
	for end := time.Now().Add(s.wait); ; time.Sleep(pollEvery) {
		err := platform.Lock(d, false, true)
		if err == nil {
			return func() { d.Close() }, nil
		}
		if busy := errors.Is(err, syscall.EWOULDBLOCK); !busy || time.Now().After(end) {
			d.Close()
			if busy {
				return nil, refuse(codeBusy)
			}
			return nil, refuse(codeState).because(err)
		}
	}
}

func (s store) Load() ([]byte, error) {
	d, err := s.folder()
	if err != nil {
		return nil, err
	}
	defer d.Close()
	f, err := openOwned(s.trust, filepath.Join(s.dir, stateName), maxState)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("the state is not root's alone")
	}
	return io.ReadAll(f)
}

func (s store) Save(data []byte) error {
	d, err := s.folder()
	if err != nil {
		return err
	}
	defer d.Close()
	return write(d, stateName, data, 0o600, nil)
}

// Hold makes the folder too, as a restart of the machine has taken it away. The
// start condition runs as the runner's account, so everybody must be able to
// enter, and nobody but root to change what is there.
func (s store) Hold(id string) error {
	if err := os.Mkdir(s.run, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	d, err := platform.OpenDirNoFollow(s.run)
	if err != nil {
		return err
	}
	defer d.Close()
	if s.trust.CheckPath(s.run) != nil {
		return errors.New("the folder of the hold is not root's alone")
	}
	if err := d.Chmod(0o755); err != nil { // whatever the umask made of it
		return err
	}
	return write(d, holdName, []byte(id+"\n"), 0o600, nil)
}

// Held goes by the name alone, as the folder has it. Whatever has become of the
// file itself, damaged, empty or with other rights, it still says sealed. It is
// an error besides if the start condition would not see it.
func (s store) Held() (bool, error) {
	d, err := platform.OpenDirNoFollow(s.run)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if !slices.Contains(names, holdName) {
		return false, err
	}
	if info, err := d.Stat(); err != nil || info.Mode().Perm()&0o001 == 0 {
		return true, errors.New("the runners' accounts can't enter the folder of the hold")
	}
	_, err = os.Stat(filepath.Join(s.run, holdName)) // the condition follows a link too
	return true, err
}

func (s store) Unhold() error {
	if held, err := s.Held(); !held {
		return err
	}
	return os.Remove(filepath.Join(s.run, holdName))
}

// write puts a file into the folder d in one step: whenever the machine stops,
// the old one is there or the new one, and after a return without error the new
// one. With good, it takes that place only if good has nothing against it.
func write(d *os.File, name string, data []byte, mode fs.FileMode, good func(path string) error) error {
	path := filepath.Join(d.Name(), name)
	f, err := platform.OpenNoFollow(path+".new", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close())
	if err == nil && good != nil {
		if err = good(path + ".new"); err != nil {
			err = errors.Join(err, os.Remove(path+".new"))
		}
	}
	if err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	return d.Sync()
}

// place is write for a file outside of the state folder. Its folder must be
// root's alone too, or somebody else could put another file there.
func place(trust config.Trust, path string, data []byte, mode fs.FileMode, good func(path string) error) error {
	d, err := owned(trust, filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return write(d, filepath.Base(path), data, mode, good)
}

func owned(trust config.Trust, dir string) (*os.File, error) {
	if err := trust.CheckPath(dir); err != nil {
		return nil, fmt.Errorf("%s is missing or not root's alone", dir)
	}
	return os.Open(dir)
}

// makeFolder makes a folder of root's, unless there is one.
func makeFolder(trust config.Trust, dir string, mode fs.FileMode) error {
	d, err := owned(trust, filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer d.Close()
	if err := os.Mkdir(dir, mode); errors.Is(err, fs.ErrExist) {
		return nil // whether it is as it should be is seen when it is used
	} else if err != nil {
		return err
	}
	return errors.Join(os.Chmod(dir, mode), d.Sync()) // whatever the umask is
}

// remove takes a file away for good. If it is gone already, that is fine.
func remove(path string) error {
	if err := os.Remove(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Audit adds a line and reads it back. What an earlier try left unfinished, as
// on a full disk, stays on a line of its own.
func (s store) Audit(line []byte) error {
	d, err := s.folder()
	if err != nil {
		return err
	}
	defer d.Close()
	f, err := platform.OpenNoFollow(filepath.Join(s.dir, "audit.log"), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	size := func() int64 {
		info, err := f.Stat()
		if err != nil {
			return 0 // endsWith fails then
		}
		return info.Size()
	}
	line = append(line, '\n')
	if n := size(); n > 0 && endsWith(f, n, []byte("\n")) != nil {
		line = append([]byte("\n"), line...)
	}
	if _, err := f.Write(line); err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), d.Sync()); err != nil {
		return err
	}
	return endsWith(f, size(), line)
}

func endsWith(f io.ReaderAt, size int64, line []byte) error {
	back := make([]byte, len(line))
	if _, err := f.ReadAt(back, size-int64(len(line))); err != nil || !bytes.Equal(back, line) {
		return errors.New("the audit line can't be read back")
	}
	return nil
}

// openOwned opens a file that root alone can have written: it and every
// folder above it are root's, and nobody else can write to them. The file is
// opened once, is no link, and what is checked is what was opened.
func openOwned(trust config.Trust, name string, max int64) (*os.File, error) {
	if err := trust.CheckPath(filepath.Dir(name)); err != nil {
		return nil, err
	}
	f, err := platform.OpenNoFollow(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Size() > max) {
		err = fmt.Errorf("%s is not a file of at most %d bytes", name, max)
	}
	if err == nil {
		err = trust.CheckInfo(name, info)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func readOwned(trust config.Trust, name string, max int64) ([]byte, error) {
	f, err := openOwned(trust, name, max)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}
