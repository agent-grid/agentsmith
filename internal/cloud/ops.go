package cloud

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
)

const (
	backupUsage  = "agentsmith cloud backup (--data-dir DIR --out FILE | --verify FILE) --key-file FILE [--storage-budget-bytes N]"
	restoreUsage = "agentsmith cloud restore --in FILE --data-dir EMPTY_DIR --current-dir DIR --key-file FILE [--storage-budget-bytes N]"
)

var (
	errOpsUsage    = cliutil.Usagef("usage: %s | %s", backupUsage, restoreUsage)
	errOpsFile     = errors.New("use private regular files in private directories and a 32-byte hex backup key")
	errDataLock    = errors.New("cloud data directory is busy, unsafe or has an interrupted restore")
	errDestination = errors.New("restore needs a fresh empty private directory")
	errSnapshot    = errors.New("cannot snapshot or validate the offline cloud databases")
	errRecovery    = errors.New("cannot reconcile the backup with current cloud authorization state")
	errOutput      = errors.New("cannot publish cloud backup or restore, check free space and use a fresh destination")
)

const (
	restorePrefix = ".cloud-restore-"
	verifyPrefix  = ".cloud-verify-"
)

// Use the directory itself: no lock file to remove or replace, including on
// an empty restore target or when two containers mount it at different paths.
func lockData(dir string) (func(), error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || filepath.Dir(dir) == dir || runtime.GOOS == "windows" {
		return nil, errDataLock
	}
	if strings.HasPrefix(filepath.Base(dir), restorePrefix) || strings.HasPrefix(filepath.Base(dir), verifyPrefix) {
		return nil, errDataLock
	}
	if !trustedParent(dir) {
		return nil, errDataLock
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, errDataLock
	}
	f, err := platform.OpenDirNoFollow(dir)
	if err != nil {
		return nil, errDataLock
	}
	unlock := func() { _ = f.Close() }
	st, err := f.Stat()
	if err != nil || !privateObject(dir, st) || platform.Lock(f, false, true) != nil {
		unlock()
		return nil, errDataLock
	}
	// Never start a new control DB over a partially published restore.
	entries, err := f.ReadDir(-1)
	if err != nil {
		unlock()
		return nil, errDataLock
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), restorePrefix) {
			unlock()
			return nil, errDataLock
		}
	}
	return unlock, nil
}

func opsPrivateDir(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.IsDir() && trustedParent(path) && privateObject(path, st)
}

func opsInput(path string) (*os.File, error) {
	if !opsPrivateDir(filepath.Dir(path)) {
		return nil, errOpsFile
	}
	f, err := platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errOpsFile
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !privateObject(path, st) {
		_ = f.Close()
		return nil, errOpsFile
	}
	return f, nil
}

func readBackupKey(path string) ([]byte, error) {
	f, err := opsInput(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 67))
	if err != nil || len(raw) > 66 {
		return nil, errOpsFile
	}
	raw = bytes.TrimSuffix(bytes.TrimSuffix(raw, []byte("\n")), []byte("\r"))
	key := make([]byte, 32)
	if len(raw) != 64 {
		return nil, errOpsFile
	}
	if _, err := hex.Decode(key, raw); err != nil {
		return nil, errOpsFile
	}
	return key, nil
}

// Keep flag parser diagnostics, filesystem paths, SQL and input out of CLI
// errors. Offline operations never need the service's provider credentials.
func operations(args []string) error {
	if len(args) == 0 {
		return errOpsUsage
	}
	fs := flag.NewFlagSet("cloud", flag.ContinueOnError)
	budget := fs.Int64("storage-budget-bytes", 0, "")
	keyFile := fs.String("key-file", "", "")
	data := fs.String("data-dir", "", "")
	var usage, out, verify, in, current string
	switch args[0] {
	case "backup":
		usage = backupUsage
		fs.StringVar(&out, "out", "", "")
		fs.StringVar(&verify, "verify", "", "")
	case "restore":
		usage = restoreUsage
		fs.StringVar(&in, "in", "", "")
		fs.StringVar(&current, "current-dir", "", "")
	default:
		return errOpsUsage
	}
	if err := cliutil.ParseOptions(fs, args[1:], os.Stdout, os.Stderr, usage); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errOpsUsage
	}
	if *keyFile == "" || *budget < 0 {
		return errOpsUsage
	}
	for _, path := range []string{*keyFile, *data, out, verify, in, current} {
		if path != "" && (!filepath.IsAbs(path) || filepath.Clean(path) != path) {
			return errOpsUsage
		}
	}
	if args[0] == "restore" {
		if *data == "" || in == "" || current == "" {
			return errOpsUsage
		}
	} else if verify != "" {
		if *data != "" || out != "" {
			return errOpsUsage
		}
	} else if *data == "" || out == "" {
		return errOpsUsage
	}
	if runtime.GOOS == "windows" {
		return errors.New("cloud operations require Linux or macOS")
	}
	key, err := readBackupKey(*keyFile)
	if err != nil {
		return err
	}
	if verify != "" {
		if err := checkOfflineBudget(*budget, "", verify); err != nil {
			return err
		}
		return verifyBackup(verify, key)
	}
	if in != "" {
		return restoreBackup(in, *data, current, key, *budget)
	}
	if !opsPrivateDir(*data) {
		return errDataLock
	}
	unlock, err := lockData(*data)
	if err != nil {
		return err
	}
	defer unlock()
	if err := checkOfflineBudget(*budget, *data, ""); err != nil {
		return err
	}
	return writeBackup(*data, out, key)
}

func syncOpsDir(path string) error {
	d, err := platform.OpenDirNoFollow(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func writeBackup(dir, out string, key []byte) error {
	parent := filepath.Dir(out)
	if !opsPrivateDir(parent) {
		return errOpsFile
	}
	f, err := os.CreateTemp(parent, ".cloud-backup-")
	if err != nil {
		return errOutput
	}
	defer os.Remove(f.Name())
	a, err := newArchive(f, key, true)
	if err == nil {
		err = a.snapshot(dir)
	}
	if err != nil {
		_ = f.Close()
		return errSnapshot
	}
	if errors.Join(f.Sync(), f.Close()) != nil {
		return errOutput
	}
	if err := verifyBackup(f.Name(), key); err != nil {
		return err
	}
	// Link is atomic and cannot replace an old backup or follow a symlink.
	if os.Link(f.Name(), out) != nil || syncOpsDir(parent) != nil {
		return errOutput
	}
	return nil
}

func verifyBackup(in string, key []byte) error {
	f, err := opsInput(in)
	if err != nil {
		return err
	}
	defer f.Close()
	// Do not decrypt onto backup storage, which may be replicated offsite.
	stage, err := os.MkdirTemp("", verifyPrefix)
	if err != nil {
		return errOutput
	}
	if opsPrivateDir(stage) {
		err = unpackBackup(f, key, stage)
	} else {
		err = errOpsFile
	}
	if os.RemoveAll(stage) != nil {
		return errors.New("cannot clean up private cloud verification files")
	}
	if err != nil {
		return errArchive
	}
	return nil
}

func restoreBackup(in, dir, current string, key []byte, budget int64) error {
	if !opsPrivateDir(current) {
		return errRecovery
	}
	release, err := lockData(current)
	if err != nil {
		return err
	}
	defer release()
	if err := checkOfflineBudget(budget, current, in); err != nil {
		return err
	}
	unlock, err := lockData(dir)
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		return errDestination
	}
	f, err := opsInput(in)
	if err != nil {
		return err
	}
	defer f.Close()
	stage, err := os.MkdirTemp(dir, restorePrefix)
	if err != nil {
		return errOutput
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stage)
		}
	}()
	if !opsPrivateDir(stage) || unpackBackup(f, key, stage) != nil {
		return errArchive
	}
	if reconcileBackup(stage, current) != nil {
		return errRecovery
	}
	// Publish only a fully validated set. Keep the marker if interrupted
	// between renames so serve cannot mistake a partial target for a new site.
	if syncOpsDir(filepath.Join(stage, "fleets")) != nil || syncOpsDir(stage) != nil || syncOpsDir(dir) != nil {
		return errOutput
	}
	cleanup = false
	for _, name := range []string{"fleets", "control.db"} {
		if os.Rename(filepath.Join(stage, name), filepath.Join(dir, name)) != nil {
			return errOutput
		}
	}
	if syncOpsDir(dir) != nil || os.Remove(stage) != nil || syncOpsDir(dir) != nil {
		return errOutput
	}
	return nil
}

var errOfflineCapacity = errors.New("insufficient cloud maintenance budget or unavailable usage estimate")

// Conservatively budget the source, an independent snapshot and an encrypted
// or decrypted copy, plus journal headroom. Count input archives separately.
// Operators also check actual free space and unrelated volume usage.
func checkOfflineBudget(budget int64, source, archive string) error {
	if budget == 0 {
		return nil
	}
	var used int64
	if source != "" {
		n, err := dataBytes(context.Background(), source)
		if err != nil {
			return errOfflineCapacity
		}
		used = n
	}
	if archive != "" {
		info, err := os.Lstat(archive)
		if err != nil || !info.Mode().IsRegular() || info.Size() > budget-used {
			return errOfflineCapacity
		}
		used += info.Size()
	}
	if budget < 16<<20 || used > (budget-(16<<20))/3 {
		return errOfflineCapacity
	}
	return nil
}
