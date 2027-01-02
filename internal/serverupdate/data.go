package serverupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The server's data folder belongs to the server's account, and the updater
// runs as root. So the updater never opens anything there itself. It asks Data,
// with a request and a reply that are plain data: the real one is a child
// process with the rights of the server's account (child.go). A link that this account
// planted then leads only to what the account can reach anyway.
//
// LocalData is the work of that child. It refuses links as well, so that a
// planted one is an error and not a surprise. What comes back is the word of
// the server's account: the updater takes it for decisions about that server,
// and never runs or trusts a file because of it.

// The operations, and how each one refuses a link. "Folder" means: the data
// folder is opened without following a link and everything is named relative to
// that handle, each part is looked at first and must be a real folder or file.
const (
	OpHold      = "hold"       // is there a hold file? Lstat through the handle; a link counts as a hold
	OpSpace     = "space"      // free bytes, asked of the handle; size of the database by Lstat, a link is refused
	OpAddress   = "address"    // server.json, opened with O_NOFOLLOW
	OpInspect   = "inspect"    // the database or a copy: Lstat of the file, its -wal and -shm before SQLite opens them; with Power also the .handsoff file, opened with O_NOFOLLOW
	OpCopy      = "copy"       // as inspect; the copy is a new file (O_EXCL) in our own folder
	OpDropCopy  = "drop-copy"  // removes a name, never what a link leads to
	OpStageDist = "stage-dist" // source opened with O_NOFOLLOW and hashed while copied; new files (O_EXCL) in a new folder
	OpDistIn    = "dist-in"    // renames folders; a link in the place of one is refused
	OpDistBack  = "dist-back"  // the same
	OpReady     = "ready"      // the copy opened with O_NOFOLLOW; the new file O_EXCL
	OpSaved     = "saved"      // as aside, and writes nothing
	OpAside     = "aside"      // database, -wal and -journal opened with O_NOFOLLOW; new files (O_EXCL) in a new folder
	OpBack      = "back"       // Lstat of each, then remove and rename, which act on a name
	OpTidy      = "tidy"       // removes names in our own folder, never what a link leads to
)

// FileID names a file by its disk and inode.
type FileID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

// Request is one operation.
type Request struct {
	Op    string `json:"op"`
	Round string `json:"round,omitempty"`
	// OpInspect
	Copy      bool  `json:"copy,omitempty"` // the round's copy, not the live database
	Power     bool  `json:"power,omitempty"`
	Sound     bool  `json:"sound,omitempty"`
	Untouched bool  `json:"untouched,omitempty"`
	Now       int64 `json:"now,omitempty"`
	// OpStageDist: the folder of the verified files, and the digest of each.
	From  string            `json:"from,omitempty"`
	Files map[string]string `json:"files,omitempty"`
	// OpDistBack: there was a dist/ before the round.
	HadDist bool `json:"had_dist,omitempty"`
	// OpAside, OpBack: the file that OpReady made.
	File FileID `json:"file,omitzero"`
	// OpTidy: remove the other dist/ only when the live one names Digest as its
	// file Program. Both empty: always.
	Program string `json:"program,omitempty"`
	Digest  string `json:"digest,omitempty"`
}

// Reply is its answer.
type Reply struct {
	Hold    bool              `json:"hold,omitempty"`
	Free    uint64            `json:"free,omitempty"`
	Dev     uint64            `json:"dev,omitempty"`
	Size    int64             `json:"size,omitempty"` // the database with its -wal
	WAL     int64             `json:"wal,omitempty"`  // the -wal alone
	Copy    int64             `json:"copy,omitempty"` // the round's copy, when a round was named
	Address string            `json:"address,omitempty"`
	Facts   store.UpdateFacts `json:"facts,omitzero"`
	HadDist bool              `json:"had_dist,omitempty"`
	File    FileID            `json:"file,omitzero"`   // OpReady: what it made. OpInspect: the live database
	Saved   bool              `json:"saved,omitempty"` // OpAside made a copy, OpSaved found one of what is there now
	// OpTidy kept the other dist/, because the live one is not of that program.
	KeptDist bool `json:"kept_dist,omitempty"`
}

// Data does one operation in the server's data folder.
type Data interface {
	Do(ctx context.Context, r Request) (Reply, error)
}

const (
	databaseName = "agentsmith.db"
	distName     = "dist"
	// HoldFile keeps every update back while it is in the data folder.
	HoldFile = "server-update.hold"
	workName = ".server-update"
	keepDBs  = 3
	lockWait = 20 * time.Second
)

var roundText = regexp.MustCompile(`^[0-9a-f]{16}$`)

// LocalData does the operations in this process, in the folder Dir.
type LocalData struct {
	Dir  string
	hook func(step string)      // tests stop it there
	sync func(f *os.File) error // tests set it to do less; nil: fsync
}

type dataFolder struct {
	path string
	root *os.Root // Dir
	work *os.Root // Dir/.server-update, nil when not asked for
	lock *os.File // in work, held while work is open
	dev  uint64
	hook func(string)
	sync func(*os.File) error
}

// realDir opens the folder name in root, and refuses a link.
func realDir(root *os.Root, name string) (*os.Root, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", name)
	}
	sub, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := sub.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		sub.Close()
		return nil, fmt.Errorf("%s changed while it was opened", name)
	}
	return sub, nil
}

func makeDir(root *os.Root, name string) (*os.Root, error) {
	if err := root.Mkdir(name, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return realDir(root, name)
}

func (l LocalData) open(ctx context.Context, work bool) (*dataFolder, error) {
	before, err := os.Lstat(l.Dir)
	if err != nil {
		return nil, err
	}
	dev, _, ok := platform.FileID(before)
	if !before.IsDir() || !ok {
		return nil, errors.New("the data folder is not a folder")
	}
	root, err := os.OpenRoot(l.Dir)
	if err != nil {
		return nil, err
	}
	d := &dataFolder{path: l.Dir, root: root, dev: dev, hook: l.hook, sync: l.sync}
	if d.sync == nil {
		d.sync = (*os.File).Sync
	}
	if d.hook == nil {
		d.hook = func(string) {}
	}
	if after, err := root.Stat("."); err != nil || !os.SameFile(before, after) {
		d.close()
		return nil, errors.New("the data folder changed while it was opened")
	}
	if work {
		if d.work, err = makeDir(root, workName); err != nil {
			d.close()
			return nil, err
		}
		if err := d.take(ctx); err != nil {
			d.close()
			return nil, err
		}
	}
	return d, nil
}

// take waits until nobody else works in .server-update: a child whose round was
// killed may need a moment to end.
func (d *dataFolder) take(ctx context.Context) (err error) {
	if d.lock, err = platform.RootOpenNoFollow(d.work, "lock", os.O_CREATE|os.O_RDWR|syscall.O_NONBLOCK, 0600); err != nil {
		return errors.New("the lock can't be opened safely")
	}
	if info, err := d.lock.Stat(); err != nil || !info.Mode().IsRegular() {
		return errors.New("the lock is not a regular file")
	}
	for began := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if platform.Lock(d.lock, false, true) == nil {
			return nil
		}
		if ctx.Err() != nil || time.Since(began) > lockWait {
			return errors.New("an earlier step still works in the data folder")
		}
	}
}

func (d *dataFolder) close() {
	if d.lock != nil {
		d.lock.Close()
	}
	if d.work != nil {
		d.work.Close()
	}
	d.root.Close()
}

func copyName(round string) string    { return filepath.Join("copies", round+".db") }
func partName(round string) string    { return "part-" + round + ".db" }
func restoreName(round string) string { return "restore-" + round + ".db" }
func newDist(round string) string     { return filepath.Join(workName, "dist-new-"+round) }
func oldDist(round string) string     { return filepath.Join(workName, "dist-old-"+round) }

// Do does one operation.
func (l LocalData) Do(ctx context.Context, r Request) (out Reply, err error) {
	needRound := r.Op != OpHold && !(r.Op == OpSpace && r.Round == "") && r.Op != OpAddress && !(r.Op == OpInspect && !r.Copy)
	if needRound && !roundText.MatchString(r.Round) {
		return out, errors.New("no round was named")
	}
	d, err := l.open(ctx, needRound)
	if err != nil {
		return out, fmt.Errorf("the data folder can't be opened safely: %w", err)
	}
	defer d.close()
	switch r.Op {
	case OpHold:
		_, err := d.root.Lstat(HoldFile)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return out, err
		}
		out.Hold = err == nil
		return out, nil
	case OpSpace:
		return d.space(r.Round)
	case OpAddress:
		out.Address, err = d.address()
		return out, err
	case OpInspect:
		path := filepath.Join(d.path, databaseName)
		if r.Copy {
			copies, err := realDir(d.work, "copies")
			if err != nil {
				return out, err
			}
			copies.Close()
			path = filepath.Join(d.path, workName, copyName(r.Round))
		}
		if !r.Copy {
			if _, info, err := kind(d.root, databaseName); err == nil && info != nil {
				out.File, _ = fileID(info)
			}
		}
		out.Facts, err = store.InspectForUpdate(ctx, path, store.UpdateInspect{
			Now: time.Unix(r.Now, 0), Power: r.Power, Sound: r.Sound, Untouched: r.Untouched || r.Copy})
		return out, err
	case OpCopy:
		return out, d.copyDatabase(ctx, r.Round)
	case OpDropCopy:
		copies, err := makeDir(d.work, "copies")
		if err != nil {
			return out, err
		}
		defer copies.Close()
		if err := d.dropPart(r.Round); err != nil {
			return out, err
		}
		for _, more := range []string{"", "-journal", "-wal", "-shm"} {
			if err := remove(copies, r.Round+".db"+more); err != nil {
				return out, err
			}
		}
		return out, nil
	case OpStageDist:
		return d.stageDist(r)
	case OpDistIn:
		return out, d.distIn(r.Round)
	case OpDistBack:
		return out, d.distBack(r.Round, r.HadDist)
	case OpReady:
		out.File, err = d.ready(r.Round)
		return out, err
	case OpSaved:
		out.Saved, err = d.saved(r.Round)
		return out, err
	case OpAside:
		out.Saved, err = d.aside(r.Round, r.File)
		return out, err
	case OpBack:
		return out, d.back(ctx, r.Round, r.File)
	case OpTidy:
		out.KeptDist, err = d.tidy(r)
		return out, err
	}
	return out, errors.New("unknown operation")
}

func remove(root *os.Root, name string) error {
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (d *dataFolder) syncAll(roots ...*os.Root) error {
	for _, root := range roots {
		f, err := root.Open(".")
		if err != nil {
			return err
		}
		err = d.sync(f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// kind is "", "file", "dir" or "other" (a link, a device, a pipe).
func kind(root *os.Root, name string) (string, fs.FileInfo, error) {
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil, nil
	case err != nil:
		return "", nil, err
	case info.IsDir():
		return "dir", info, nil
	case info.Mode().IsRegular():
		return "file", info, nil
	}
	return "other", info, nil
}

func (d *dataFolder) space(round string) (out Reply, err error) {
	dir, err := d.root.Open(".")
	if err != nil {
		return out, err
	}
	defer dir.Close()
	if out.Free, err = freeBytes(dir); err != nil {
		return out, err
	}
	out.Dev = d.dev
	for i, name := range []string{databaseName, databaseName + "-wal"} {
		k, info, err := kind(d.root, name)
		if err != nil {
			return out, err
		}
		if k == "" && i == 1 {
			continue
		}
		if k != "file" {
			return out, fmt.Errorf("%s is not a regular file", name)
		}
		out.Size += info.Size()
		if i == 1 {
			out.WAL = info.Size()
		}
	}
	if round != "" {
		if k, info, err := kind(d.work, copyName(round)); err == nil && k == "file" {
			out.Copy = info.Size()
		}
	}
	return out, nil
}

// address is the server's own address, as `server doctor` asks it.
func (d *dataFolder) address() (string, error) {
	f, err := platform.RootOpenNoFollow(d.root, "server.json", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", errors.New("server.json can't be opened safely")
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", errors.New("server.json is not a regular file")
	}
	var cfg struct {
		PublicURL string `json:"public_url"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&cfg); err != nil {
		return "", errors.New("server.json can't be read")
	}
	u, err := url.Parse(strings.TrimSuffix(cfg.PublicURL, "/"))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("server.json has no usable public_url")
	}
	return u.String(), nil
}

func (d *dataFolder) copyDatabase(ctx context.Context, round string) error {
	copies, err := makeDir(d.work, "copies")
	if err != nil {
		return err
	}
	defer copies.Close()
	// It gets its name when it is whole: this process may be killed meanwhile.
	if err := d.dropPart(round); err != nil {
		return err
	}
	if k, _, err := kind(d.work, copyName(round)); k != "" || err != nil {
		return errors.Join(errors.New("there is a copy of this round already"), err)
	}
	if err := store.CopyForUpdate(ctx, filepath.Join(d.path, databaseName), filepath.Join(d.path, workName, partName(round))); err != nil {
		return err
	}
	if err := d.work.Rename(partName(round), copyName(round)); err != nil {
		return err
	}
	return d.syncAll(copies, d.work, d.root)
}

func (d *dataFolder) dropPart(round string) error {
	return errors.Join(remove(d.work, partName(round)), remove(d.work, partName(round)+"-journal"))
}

func (d *dataFolder) stageDist(r Request) (out Reply, err error) {
	k, _, err := kind(d.root, distName)
	if err != nil {
		return out, err
	}
	if k != "" && k != "dir" {
		return out, errors.New("dist is not a folder")
	}
	out.HadDist = k == "dir"
	// Of a round that was killed before it stopped anything.
	dir, err := d.work.Open(".")
	if err != nil {
		return out, err
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return out, err
	}
	for _, n := range names {
		if strings.HasPrefix(n, "dist-new-") {
			if err := d.work.RemoveAll(n); err != nil {
				return out, err
			}
		}
	}
	name := filepath.Base(newDist(r.Round))
	if err := d.work.Mkdir(name, 0755); err != nil {
		return out, err
	}
	to, err := realDir(d.work, name)
	if err != nil {
		return out, err
	}
	defer to.Close()
	for file, digest := range r.Files {
		if filepath.Base(file) != file || file == "." || file == ".." {
			return out, errors.New("a file of dist has a bad name")
		}
		if err := d.copyChecked(filepath.Join(r.From, file), to, file, 0644, digest); err != nil {
			return out, fmt.Errorf("%s: %w", file, err)
		}
		d.hook("data: staged a file")
	}
	return out, d.syncAll(to, d.work, d.root)
}

func (d *dataFolder) copyChecked(from string, to *os.Root, name string, mode fs.FileMode, digest string) error {
	src, err := platform.OpenNoFollow(from, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("can't be opened safely")
	}
	defer src.Close()
	if info, err := src.Stat(); err != nil || !info.Mode().IsRegular() {
		return errors.New("is not a regular file")
	}
	dst, err := platform.RootOpenNoFollow(to, name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer dst.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(dst, h), src); err != nil {
		return err
	}
	if digest != "" && hex.EncodeToString(h.Sum(nil)) != digest {
		return errors.New("does not have the expected SHA-256")
	}
	return d.sync(dst)
}

// The places of dist/ and how they change, so that each step can be repeated:
//
//	            dist/   dist-old   dist-new
//	before      old     -          new
//	half        -       old        new
//	in          new     old        -
func (d *dataFolder) dists(round string) (live, old, fresh bool, err error) {
	var found [3]bool
	for i, name := range []string{distName, oldDist(round), newDist(round)} {
		k, _, err := kind(d.root, name)
		if err != nil {
			return false, false, false, err
		}
		if k != "" && k != "dir" {
			return false, false, false, fmt.Errorf("%s is not a folder", name)
		}
		found[i] = k == "dir"
	}
	return found[0], found[1], found[2], nil
}

func (d *dataFolder) move(from, to string) error {
	if err := d.root.Rename(from, to); err != nil {
		return err
	}
	d.hook("data: renamed " + filepath.Base(to)[:4])
	return d.syncAll(d.work, d.root)
}

func (d *dataFolder) distIn(round string) error {
	live, old, fresh, err := d.dists(round)
	switch {
	case err != nil:
		return err
	case !fresh && live:
		return nil // done before
	case !fresh:
		return errors.New("the new dist is gone")
	case live && old:
		return errors.New("there are two old dist folders")
	case live:
		if err := d.move(distName, oldDist(round)); err != nil {
			return err
		}
	}
	return d.move(newDist(round), distName)
}

func (d *dataFolder) distBack(round string, had bool) error {
	live, old, fresh, err := d.dists(round)
	switch {
	case err != nil:
		return err
	case fresh && live && !old, !old && had:
		return nil // the new one never came in, or the old one is back
	}
	if live && !fresh { // what is live is the new one
		if err := d.move(distName, newDist(round)); err != nil {
			return err
		}
	}
	if !old {
		return nil
	}
	return d.move(oldDist(round), distName)
}

// ready puts a second copy beside the database, on the same disk. Its inode
// tells later whether it is in place.
func (d *dataFolder) ready(round string) (FileID, error) {
	name := restoreName(round)
	if err := remove(d.work, name); err != nil {
		return FileID{}, err
	}
	copies, err := realDir(d.work, "copies")
	if err != nil {
		return FileID{}, err
	}
	copies.Close()
	if err := d.copyChecked(filepath.Join(d.path, workName, copyName(round)), d.work, name, 0600, ""); err != nil {
		_ = remove(d.work, name) // half a copy must not take the room it lacked
		return FileID{}, err
	}
	info, err := d.work.Lstat(name)
	if err != nil {
		return FileID{}, err
	}
	id, ok := fileID(info)
	if !ok {
		return FileID{}, errors.New("the restored file has no inode")
	}
	return id, d.syncAll(d.work)
}

func fileID(info fs.FileInfo) (FileID, bool) {
	dev, ino, ok := platform.FileID(info)
	return FileID{Dev: dev, Ino: ino}, ok
}

func isFile(info fs.FileInfo, id FileID) bool {
	got, ok := fileID(info)
	return ok && id != FileID{} && got == id
}

// beside are the files that belong to a database that was not closed.
var beside = []string{"-wal", "-journal", "-shm"}

// aside saves the newer database, before an older one takes its place, as a
// whole copy of its own: whatever is done to the live files afterwards, also by
// a server that somebody starts, does not reach it. The server must not run.
// The files are copied as they are, without SQLite, so that a database that is
// damaged is saved as well.
//
// A later try copies again, since a server may have run in between. An earlier
// copy is never replaced: it can have rows of a -wal that the live file never
// got. The new one is put beside it. When the last one is the same as what is
// there now, nothing is copied, so that this needs no room.
func (d *dataFolder) aside(round string, id FileID) (saved bool, err error) {
	k, live, err := kind(d.root, databaseName)
	switch {
	case err != nil:
		return false, err
	case k == "" || k == "file" && isFile(live, id):
		return false, nil // nothing to save, or the older one is in place already
	case k != "file":
		return false, errors.New("the database is not a regular file")
	}
	asides, err := makeDir(d.work, "aside")
	if err != nil {
		return false, err
	}
	defer asides.Close()
	last, name, err := places(asides, round)
	if err != nil {
		return false, err
	}
	if last != "" {
		if same, err := d.sameSaved(asides, last); same || err != nil {
			return same, err
		}
	}
	next := "next-" + round
	if err := asides.RemoveAll(next); err != nil {
		return false, err
	}
	to, err := makeDir(asides, next)
	if err != nil {
		return false, err
	}
	defer to.Close()
	for _, more := range []string{"", "-wal", "-journal"} { // SQLite makes a new -shm
		if k, _, err := kind(d.root, databaseName+more); err != nil {
			return false, err
		} else if k == "" {
			continue
		}
		if err := d.copyTwice(to, databaseName+more); err != nil {
			_ = asides.RemoveAll(next)
			return false, fmt.Errorf("the newer database could not be saved: %s %w", databaseName+more, err)
		}
		d.hook("data: saved a file aside")
	}
	if err := d.syncAll(to); err != nil {
		return false, err
	}
	if err := asides.Rename(next, name); err != nil {
		return false, err
	}
	d.hook("data: renamed aside")
	return true, d.syncAll(asides, d.work)
}

// places are the last copy of this round in aside/, or "", and the name that
// the next one gets.
func places(asides *os.Root, round string) (last, next string, err error) {
	next = round
	for n := 2; ; n++ {
		k, _, err := kind(asides, next)
		if err != nil {
			return "", "", err
		}
		if k == "" {
			return last, next, nil
		}
		if k != "dir" {
			return "", "", errors.New("the place of the newer database is not a folder")
		}
		last, next = next, fmt.Sprintf("%s-%d", round, n)
	}
}

// saved says whether the last copy in aside/ is what is there now.
func (d *dataFolder) saved(round string) (bool, error) {
	if k, _, err := kind(d.work, "aside"); k == "" || err != nil {
		return false, err
	}
	asides, err := realDir(d.work, "aside")
	if err != nil {
		return false, err
	}
	defer asides.Close()
	last, _, err := places(asides, round)
	if last == "" || err != nil {
		return false, err
	}
	return d.sameSaved(asides, last)
}

// sameSaved compares the live files with a copy of aside. An empty -wal is the
// same as none.
func (d *dataFolder) sameSaved(asides *os.Root, name string) (bool, error) {
	sum := func(root *os.Root, name string) (string, error) {
		f, err := platform.RootOpenNoFollow(root, name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		defer f.Close()
		if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
			return "", errors.New("is not a regular file")
		}
		h := sha256.New()
		if n, err := io.Copy(h, f); err != nil || n == 0 {
			return "", err
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	for _, more := range []string{"", "-wal", "-journal"} {
		now, err := sum(d.root, databaseName+more)
		if err != nil {
			return false, fmt.Errorf("%s%s: %w", databaseName, more, err)
		}
		then, err := sum(asides, filepath.Join(name, databaseName+more))
		if err != nil {
			return false, fmt.Errorf("the saved %s%s: %w", databaseName, more, err)
		}
		if now != then {
			return false, nil
		}
	}
	return true, nil
}

// copyTwice copies a file of the data folder and reads both again: they must be
// the same, so nobody wrote to it meanwhile.
func (d *dataFolder) copyTwice(to *os.Root, name string) error {
	src, err := platform.RootOpenNoFollow(d.root, name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("can't be opened safely")
	}
	defer src.Close()
	if info, err := src.Stat(); err != nil || !info.Mode().IsRegular() {
		return errors.New("is not a regular file")
	}
	dst, err := platform.RootOpenNoFollow(to, name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer dst.Close()
	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	if err := d.sync(dst); err != nil {
		return err
	}
	var sums [2][]byte
	for i, f := range []*os.File{src, dst} {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		sums[i] = h.Sum(nil)
	}
	if !bytes.Equal(sums[0], sums[1]) {
		return errors.New("changed while it was copied")
	}
	return nil
}

// back puts that file in the place of the database, which aside has saved. The
// path is never empty, or an old server that starts meanwhile would make a new
// database; and an old -wal never meets the restored file. So the rows of the
// -wal go into the live file first: it is whole without the -wal, should a
// server start on it after a kill between the two.
func (d *dataFolder) back(ctx context.Context, round string, id FileID) error {
	k, ready, err := kind(d.work, restoreName(round))
	if err != nil {
		return err
	}
	liveKind, live, err := kind(d.root, databaseName)
	if err != nil {
		return err
	}
	if k == "" {
		if liveKind == "file" && isFile(live, id) {
			return nil // in place already, and perhaps in use since
		}
		return errors.New("the copy that should go back is gone")
	}
	if k != "file" || !isFile(ready, id) {
		return errors.New("the copy that should go back is another file")
	}
	if liveKind != "" && liveKind != "file" {
		return errors.New("the database is not a regular file")
	}
	if liveKind == "file" {
		asides, err := realDir(d.work, "aside")
		if err != nil {
			return errors.New("the newer database was not saved")
		}
		defer asides.Close()
		saved, err := realDir(asides, round)
		if err != nil {
			return errors.New("the newer database was not saved")
		}
		defer saved.Close()
		// A damaged one can't be settled. It is saved as it was, and goes. Any
		// other error leaves the -wal where it is.
		if err := store.SettleForUpdate(ctx, filepath.Join(d.path, databaseName)); err != nil && !errors.Is(err, store.ErrDamaged) {
			return err
		}
		d.hook("data: settled the database")
	}
	for _, more := range beside {
		k, _, err := kind(d.root, databaseName+more)
		if err != nil {
			return err
		}
		if k == "" {
			continue
		}
		if err := remove(d.root, databaseName+more); err != nil {
			return err
		}
		d.hook("data: removed " + more)
	}
	if err := d.syncAll(d.root); err != nil {
		return err
	}
	return d.move(filepath.Join(workName, restoreName(round)), databaseName)
}

// tidy removes what the round no longer needs, and the oldest copies. A newer
// database that was put aside is never removed.
func (d *dataFolder) tidy(r Request) (keptDist bool, err error) {
	round := r.Round
	live, _, err := kind(d.root, distName)
	if err != nil {
		return false, err
	}
	old, _, _ := kind(d.root, oldDist(round))
	fresh, _, _ := kind(d.root, newDist(round))
	if live == "dir" && old+fresh != "" && r.Digest != "" && !d.distNames(r.Program, r.Digest) {
		keptDist = true
	} else if live == "dir" {
		for _, name := range []string{newDist(round), oldDist(round)} {
			if err := d.root.RemoveAll(name); err != nil {
				return keptDist, err
			}
		}
	}
	if err := errors.Join(remove(d.work, restoreName(round)), d.dropPart(round)); err != nil {
		return keptDist, err
	}
	// Of a try that was cut off. What is in place is never removed.
	if k, _, _ := kind(d.work, "aside"); k == "dir" {
		asides, err := realDir(d.work, "aside")
		if err != nil {
			return keptDist, err
		}
		defer asides.Close()
		if k, _, _ := kind(asides, round); k == "dir" {
			for _, name := range []string{"next-" + round} {
				if err := asides.RemoveAll(name); err != nil {
					return keptDist, err
				}
			}
		}
	}
	copies, err := makeDir(d.work, "copies")
	if err != nil {
		return keptDist, err
	}
	defer copies.Close()
	dir, err := copies.Open(".")
	if err != nil {
		return keptDist, err
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return keptDist, err
	}
	type saved struct {
		name string
		at   time.Time
	}
	var all []saved
	for _, n := range names {
		if r, ok := strings.CutSuffix(n, ".db"); ok && roundText.MatchString(r) && r != round {
			if info, err := copies.Lstat(n); err == nil {
				all = append(all, saved{n, info.ModTime()})
			}
		}
	}
	slices.SortFunc(all, func(a, b saved) int { return b.at.Compare(a.at) })
	keep := keepDBs
	if k, _, _ := kind(copies, round+".db"); k != "" {
		keep--
	}
	for i := keep; i < len(all); i++ {
		if err := remove(copies, all[i].name); err != nil {
			return keptDist, err
		}
	}
	return keptDist, d.syncAll(copies, d.work)
}

// distNames reports whether the list in dist/ names digest for the file name.
func (d *dataFolder) distNames(name, digest string) bool {
	dist, err := realDir(d.root, distName)
	if err != nil {
		return false
	}
	defer dist.Close()
	f, err := platform.RootOpenNoFollow(dist, "checksums.txt", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := readLimited(f, maxChecksums)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == digest && strings.TrimPrefix(fields[1], "*") == name {
			return true
		}
	}
	return false
}
