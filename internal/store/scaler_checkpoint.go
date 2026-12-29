package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// A database restore can rewind both the inventory and its audit. Keep a
// generation outside SQLite. It detects a rewind, it cannot undo one.
var ErrRollback = fmt.Errorf("%w: inventory checkpoint mismatch, verify records before recovery", ErrHandsOffRead)

type checkpoint struct {
	version    int64
	generation string
}

var generationPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func checkpointPath(ctx context.Context, q queryer) (string, error) {
	var path string
	err := q.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path)
	if err != nil || path == "" {
		return "", err
	} // private in-memory stores
	return path + ".handsoff", nil
}

func (p checkpoint) String() string {
	return strconv.FormatInt(p.version, 10) + " " + p.generation + "\n"
}

func readCheckpoint(path string) (checkpoint, error) {
	f, err := platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return checkpoint{}, nil
	}
	if err != nil {
		return checkpoint{}, ErrRollback
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return checkpoint{}, ErrRollback
	}
	data, err := io.ReadAll(io.LimitReader(f, 128))
	if err != nil {
		return checkpoint{}, ErrRollback
	}
	version, generation, _ := strings.Cut(strings.TrimSuffix(string(data), "\n"), " ")
	v, err := strconv.ParseInt(version, 10, 64)
	p := checkpoint{v, generation}
	if err != nil || v <= 0 || !generationPattern.MatchString(generation) || string(data) != p.String() {
		return checkpoint{}, ErrRollback
	}
	return p, nil
}

// All comparisons are made while holding the same immediate transaction
// as the receipt or admission they protect. An empty pair is normal until
// the first inventory write on this schema.
func checkpoints(ctx context.Context, q queryer) (db, file checkpoint, err error) {
	path, err := checkpointPath(ctx, q)
	if err != nil || path == "" {
		return db, file, err
	}
	err = q.QueryRowContext(ctx, "SELECT version,generation FROM scaler_checkpoint WHERE singleton=1").Scan(&db.version, &db.generation)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	} else if err == nil && (db.version <= 0 || !generationPattern.MatchString(db.generation)) {
		err = ErrRollback
	}
	if err == nil {
		file, err = readCheckpoint(path)
	}
	return db, file, err
}

func recoveryVersion(ctx context.Context, tx *sql.Tx, current int64) (int64, error) {
	db, file, err := checkpoints(ctx, tx)
	if err != nil {
		return 0, err
	}
	return max(current, db.version, file.version), nil
}

func handsOff(ctx context.Context, q queryer) (HandsOffRecord, error) {
	db, file, err := checkpoints(ctx, q)
	if err != nil {
		return HandsOffRecord{}, err
	}
	if db != file {
		return HandsOffRecord{}, ErrRollback
	}
	r, err := storedRules(ctx, q)
	if err != nil {
		return HandsOffRecord{}, err
	}
	if db.version != 0 && db.version != r.Version {
		return HandsOffRecord{}, ErrRollback
	}
	active, err := activeBindings(ctx, q)
	if err != nil {
		return HandsOffRecord{}, err
	}
	for _, m := range r.Machines {
		if !m.HandsOff {
			continue
		}
		b, ok := active[m.MachineID]
		if !ok || b.ExclusionID == "" || b.AzureID != m.AzureID || b.since != r.Since[m.MachineID] || b.acquired > r.Version ||
			(len(b.digest) != 0 && (len(b.digest) != 32 || len(b.request) != 32)) {
			return HandsOffRecord{}, ErrHandsOffRead
		}
		if r.ActiveIDs == nil {
			r.ActiveIDs = make(map[string]string, len(active))
		}
		r.ActiveIDs[m.MachineID] = b.ExclusionID
		delete(active, m.MachineID)
	}
	if len(active) != 0 {
		return HandsOffRecord{}, ErrHandsOffRead
	}
	return r, nil
}

// database/sql rolls a transaction back when the context passed to
// BeginTx is cancelled. Follow the caller until the final rename, then
// finish the matching commit even if the request goes away during sync.
// Queries and lock acquisition remain subject to the original deadline.
type checkpointWrite struct {
	tx               *sql.Tx
	openDir          func(string) (*os.File, error)
	stop             func() bool
	cancel           context.CancelFunc
	version          int64 // zero unless the inventory changed
	manualSettlement bool  // commit errors are uncertain even without a new checkpoint
}

func (s *Store) beginCheckpoint(ctx context.Context) (*checkpointWrite, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	tx, err := s.DB.BeginTx(lifetime, nil)
	if err != nil {
		stop()
		cancel()
		return nil, err
	}
	return &checkpointWrite{tx: tx, stop: stop, cancel: cancel, openDir: os.Open}, nil
}

func (w *checkpointWrite) close() {
	w.stop()
	_ = w.tx.Rollback()
	w.cancel()
}

// Finish every SQL change, including the audit, before publishing. Only
// a failed sync, a failed commit or a crash can now leave the file ahead.
func (w *checkpointWrite) commit(ctx context.Context) error {
	if err := w.publish(ctx); err != nil {
		return err
	}
	err := w.tx.Commit()
	if err != nil && (w.version != 0 || w.manualSettlement) {
		return ErrUncertain
	}
	return err
}

func (w *checkpointWrite) publish(ctx context.Context) error {
	if err := ctx.Err(); err != nil || w.version == 0 {
		return err
	}
	tx, v := w.tx, w.version
	path, err := checkpointPath(ctx, tx)
	if err != nil || path == "" {
		return err
	}
	generation, err := powerRequestID()
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO scaler_checkpoint(singleton,version,generation) VALUES(1,?,?)", v, generation); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".handsoff-*")
	if err != nil {
		return errors.New("cannot create inventory checkpoint")
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(checkpoint{v, generation}.String())
	if err == nil {
		err = f.Sync()
	}
	if errors.Join(err, f.Close()) != nil {
		return errors.New("cannot write inventory checkpoint")
	}
	// Acquire the handle while a refusal can still leave both versions intact.
	var d *os.File
	if runtime.GOOS != "windows" {
		d, err = w.openDir(dir)
		if err != nil {
			return errors.New("cannot open inventory checkpoint directory")
		}
		defer d.Close()
	}
	// Disarm automatic rollback before the last cancellation check. If
	// the callback already started we must not publish under any condition.
	if !w.stop() {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if os.Rename(f.Name(), path) != nil {
		return errors.New("cannot write inventory checkpoint")
	}
	if d != nil && d.Sync() != nil {
		return ErrUncertain
	}
	return nil
}
