package reporter

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/agent-grid/agentsmith/internal/platform"
)

const (
	credentialFile = "device.json"
	lockFile       = "report.lock"
	maxConfig      = 1 << 20
)

var (
	errAccount  = errors.New("run report as a regular user in a non-elevated session")
	errState    = errors.New("cannot access private reporter state safely; check ownership, permissions and file type")
	errInvalid  = errors.New("invalid reporter state; revoke the device, forget locally and pair again")
	errUnpaired = errors.New("no local pairing; run agentsmith report pair first")
	errLocked   = errors.New("reporter state is busy; stop the active reporter or pairing first")
)

type store struct {
	path string
	dir  *os.File
}

func openStore(dir string, create bool) (*store, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || filepath.Dir(dir) == dir {
		return nil, errState
	}
	f, err := privateDir(dir, create)
	if errors.Is(err, os.ErrNotExist) && !create {
		return nil, errUnpaired
	}
	if err != nil {
		return nil, errState
	}
	return &store{dir: f, path: dir}, nil
}

func (s *store) close() { s.dir.Close() }

// One pair, run or forget at a time. Keep a stable lock inode even after
// forget, so another process cannot obtain a lock on a replacement.
func (s *store) lock() (*os.File, error) {
	f, err := s.open(lockFile)
	if errors.Is(err, os.ErrNotExist) {
		created, e := s.create(lockFile)
		if e == nil {
			created.Close()
		} else if !errors.Is(e, os.ErrExist) {
			return nil, errState
		}
		f, err = s.open(lockFile)
	}
	if err != nil {
		return nil, errState
	}
	if platform.Lock(f, false, true) != nil {
		f.Close()
		return nil, errLocked
	}
	return f, nil
}

func (s *store) available() error {
	f, err := s.open(credentialFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errState
	}
	f.Close()
	return errors.New("already paired locally; revoke and forget before pairing again")
}

func (s *store) load() (config, error) {
	f, err := s.open(credentialFile)
	if errors.Is(err, os.ErrNotExist) {
		return config{}, errUnpaired
	}
	if err != nil {
		return config{}, errState
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxConfig+1))
	if err != nil {
		return config{}, errState
	}
	var cfg config
	if len(b) > maxConfig || !strictObject(b, &cfg) || cfg.validateOptions() != nil || !idPattern.MatchString(cfg.DeviceID) ||
		!idPattern.MatchString(cfg.WorkspaceID) || !validSecret(cfg.Token) {
		return config{}, errInvalid
	}
	return cfg, nil
}

func (s *store) save(cfg config) error {
	b, err := json.Marshal(cfg)
	if err != nil || len(b) > maxConfig {
		return errState
	}
	// No replacement or update path. The file is private at creation, and
	// a crash leaving an incomplete write cannot yield usable credentials.
	f, err := s.create(credentialFile)
	if err != nil {
		return errState
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		_ = s.removeCredential()
		return errState
	}
	return nil
}

func (s *store) forget() error {
	// Also allow forgetting a damaged file after an interrupted write.
	f, err := s.open(credentialFile)
	if err == nil {
		if f.Close() != nil || s.removeCredential() != nil {
			return errState
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errState
	}
	// Never forget a live pairing's delivery bound before its credential.
	if err := s.discardBound(pendingFile); err != nil {
		return err
	}
	return s.discardBound(deliveryFile)
}
