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
	"regexp"
	"strconv"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
)

// store is the state folder, which only root can enter: the state, the hold
// and the audit file. The lock is on the folder itself. The installer makes
// the folder; without it nothing works.
type store struct {
	dir   string
	trust config.Trust
	wait  time.Duration // for the lock
}

func (s store) Lock() (func(), error) {
	d, err := platform.OpenDirNoFollow(s.dir)
	if err != nil {
		return nil, refuse(codeState).because(err)
	}
	info, err := d.Stat()
	if err != nil || info.Mode().Perm()&0o077 != 0 || s.trust.CheckPath(s.dir) != nil {
		d.Close()
		return nil, refuse(codeState).because(errors.New("the state folder is not root's alone"))
	}
	for end := time.Now().Add(s.wait); ; time.Sleep(pollEvery) {
		err := platform.Lock(d, false, true)
		if err == nil {
			return func() { d.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(end) {
			d.Close()
			return nil, refuse(codeBusy).because(err)
		}
	}
}

func (s store) Load() ([]byte, error) {
	f, err := platform.OpenNoFollow(filepath.Join(s.dir, "state.json"), os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func (s store) Save(data []byte) error { return s.replace("state.json", data) }

func (s store) Hold(id string) error { return s.replace(holdName, []byte(id+"\n")) }

// Held asks for a plain file: systemd would not see a link that leads nowhere.
func (s store) Held() (bool, error) {
	info, err := os.Lstat(filepath.Join(s.dir, holdName))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("the hold is not a file")
	}
	return err == nil, err
}

func (s store) Unhold() error {
	if err := os.Remove(filepath.Join(s.dir, holdName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.sync()
}

// replace writes a file in one step: whenever the machine stops, the old one
// is there or the new one, and after a return without error the new one.
func (s store) replace(name string, data []byte) error {
	path := filepath.Join(s.dir, name)
	f, err := platform.OpenNoFollow(path+".new", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	return s.sync()
}

func (s store) sync() error {
	d, err := platform.OpenDirNoFollow(s.dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// Audit adds a line and reads it back.
func (s store) Audit(line []byte) error {
	f, err := platform.OpenNoFollow(filepath.Join(s.dir, "audit.log"), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	line = append(line, '\n')
	if _, err := f.Write(line); err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), s.sync()); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return endsWith(f, info.Size(), line)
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

// maxLog is how much of a listener's log is read. The runner begins a new file
// after 8 MB.
const maxLog = 8 << 20

var logRE = regexp.MustCompile(`^(/.+)/_diag/Runner_[0-9]{8}-[0-9]{6}-utc\.log$`)

// readLog reads the end of the log that a listener has open. The runner's
// account owns the file and the folders above it. So the file is found and
// opened through the process itself, in /proc: no name and no link that this
// account can change leads anywhere, and it must be a plain file.
func readLog(procfs string, listener proc) ([]byte, error) {
	exe := listenerRE.FindStringSubmatch(listener.Exe)
	dir := filepath.Join(procfs, strconv.Itoa(listener.PID), "fd")
	open, err := os.ReadDir(dir)
	if exe == nil || err != nil {
		return nil, errors.New("the listener's open files can't be read")
	}
	var logs []string
	for _, o := range open {
		file := filepath.Join(dir, o.Name())
		to, _ := os.Readlink(file)
		if m := logRE.FindStringSubmatch(to); m != nil && m[1] == exe[1] {
			logs = append(logs, file)
		}
	}
	if len(logs) != 1 {
		return nil, fmt.Errorf("the listener has %d logs open", len(logs))
	}
	f, err := os.OpenFile(logs[0], os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, errors.New("the listener's log can't be opened")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("the listener's log is not a file")
	}
	from := max(0, info.Size()-maxLog)
	data, err := io.ReadAll(io.NewSectionReader(f, from, maxLog))
	if err != nil {
		return nil, errors.New("the listener's log can't be read")
	}
	if from > 0 { // that is in the middle of a line
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
	return data, nil
}
