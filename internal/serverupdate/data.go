package serverupdate

import (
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
// process with the rights of the server's account. A link that this account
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
	OpInspect   = "inspect"    // the database or a copy: Lstat of the file, its -wal and -shm before SQLite opens them
	OpCopy      = "copy"       // as inspect; the copy is a new file (O_EXCL) in our own folder
	OpDropCopy  = "drop-copy"  // removes a name, never what a link leads to
	OpStageDist = "stage-dist" // source opened with O_NOFOLLOW and hashed while copied; new files (O_EXCL) in a new folder
	OpDistIn    = "dist-in"    // renames folders; a link in the place of one is refused
	OpDistBack  = "dist-back"  // the same
	OpReady     = "ready"      // the copy opened with O_NOFOLLOW; the new file O_EXCL
	OpBack      = "back"       // Lstat of each, then link and rename, which act on a name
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
	// OpBack: the file that OpReady made.
	File FileID `json:"file,omitzero"`
}

// Reply is its answer.
type Reply struct {
	Hold    bool              `json:"hold,omitempty"`
	Free    uint64            `json:"free,omitempty"`
	Dev     uint64            `json:"dev,omitempty"`
	Size    int64             `json:"size,omitempty"` // the database with its -wal
	Address string            `json:"address,omitempty"`
	Facts   store.UpdateFacts `json:"facts,omitzero"`
	HadDist bool              `json:"had_dist,omitempty"`
	File    FileID            `json:"file,omitzero"`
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

func (l LocalData) open(work bool) (*dataFolder, error) {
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
	}
	return d, nil
}

func (d *dataFolder) close() {
	if d.work != nil {
		d.work.Close()
	}
	d.root.Close()
}

func copyName(round string) string    { return filepath.Join("copies", round+".db") }
func restoreName(round string) string { return "restore-" + round + ".db" }
func newDist(round string) string     { return filepath.Join(workName, "dist-new-"+round) }
func oldDist(round string) string     { return filepath.Join(workName, "dist-old-"+round) }

// Do does one operation.
func (l LocalData) Do(ctx context.Context, r Request) (out Reply, err error) {
	needRound := r.Op != OpHold && r.Op != OpSpace && r.Op != OpAddress && !(r.Op == OpInspect && !r.Copy)
	if needRound && !roundText.MatchString(r.Round) {
		return out, errors.New("no round was named")
	}
	d, err := l.open(needRound)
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
		return d.space()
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
	case OpBack:
		return out, d.back(r.Round, r.File)
	case OpTidy:
		return out, d.tidy(r.Round)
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

func (d *dataFolder) space() (out Reply, err error) {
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
	if err := store.CopyForUpdate(ctx, filepath.Join(d.path, databaseName), filepath.Join(d.path, workName, copyName(round))); err != nil {
		return err
	}
	return d.syncAll(copies, d.work, d.root)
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
		if filepath.Base(file) != file || file == "." {
			return out, errors.New("a file of dist has a bad name")
		}
		if err := d.copyChecked(filepath.Join(r.From, file), to, file, digest); err != nil {
			return out, fmt.Errorf("%s: %w", file, err)
		}
		d.hook("data: staged a file")
	}
	return out, d.syncAll(to, d.work, d.root)
}

func (d *dataFolder) copyChecked(from string, to *os.Root, name, digest string) error {
	src, err := platform.OpenNoFollow(from, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("can't be opened safely")
	}
	defer src.Close()
	if info, err := src.Stat(); err != nil || !info.Mode().IsRegular() {
		return errors.New("is not a regular file")
	}
	dst, err := platform.RootOpenNoFollow(to, name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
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
	if err := d.copyChecked(filepath.Join(d.path, workName, copyName(round)), d.work, name, ""); err != nil {
		return FileID{}, err
	}
	if err := d.work.Chmod(name, 0600); err != nil {
		return FileID{}, err
	}
	info, err := d.work.Lstat(name)
	if err != nil {
		return FileID{}, err
	}
	dev, ino, ok := platform.FileID(info)
	if !ok {
		return FileID{}, errors.New("the restored file has no inode")
	}
	return FileID{Dev: dev, Ino: ino}, d.syncAll(d.work)
}

func isFile(info fs.FileInfo, id FileID) bool {
	dev, ino, ok := platform.FileID(info)
	return ok && id != FileID{} && dev == id.Dev && ino == id.Ino
}

// back puts that file in the place of the database. The newer database is
// kept aside. The path is never empty, or an old server that starts meanwhile
// would make a new database; and an old -wal never meets the restored file.
func (d *dataFolder) back(round string, id FileID) error {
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
	asides, err := makeDir(d.work, "aside")
	if err != nil {
		return err
	}
	defer asides.Close()
	aside, err := makeDir(asides, round)
	if err != nil {
		return err
	}
	defer aside.Close()
	to := filepath.Join(workName, "aside", round)
	if liveKind == "file" {
		if k, _, err := kind(aside, databaseName); err != nil {
			return err
		} else if k == "" {
			if err := d.root.Link(databaseName, filepath.Join(to, databaseName)); err != nil {
				return err
			}
			d.hook("data: linked aside")
		}
	}
	for _, more := range []string{"-wal", "-shm"} {
		k, _, err := kind(d.root, databaseName+more)
		if err != nil {
			return err
		}
		if k == "" {
			continue
		}
		// A server that started between two tries left another one.
		name := databaseName + more
		for n := 2; ; n++ {
			if k, _, err := kind(aside, name); err != nil {
				return err
			} else if k == "" {
				break
			}
			name = fmt.Sprintf("%s%s.%d", databaseName, more, n)
		}
		if err := d.root.Rename(databaseName+more, filepath.Join(to, name)); err != nil {
			return err
		}
		d.hook("data: moved" + more)
	}
	if err := d.syncAll(aside, asides, d.work, d.root); err != nil {
		return err
	}
	return d.move(filepath.Join(workName, restoreName(round)), databaseName)
}

// tidy removes what the round no longer needs, and the oldest copies. A newer
// database that was put aside is never removed.
func (d *dataFolder) tidy(round string) error {
	if k, _, err := kind(d.root, distName); err != nil {
		return err
	} else if k == "dir" {
		for _, name := range []string{newDist(round), oldDist(round)} {
			if err := d.root.RemoveAll(name); err != nil {
				return err
			}
		}
	}
	if err := remove(d.work, restoreName(round)); err != nil {
		return err
	}
	copies, err := makeDir(d.work, "copies")
	if err != nil {
		return err
	}
	defer copies.Close()
	dir, err := copies.Open(".")
	if err != nil {
		return err
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return err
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
			return err
		}
	}
	return d.syncAll(copies, d.work)
}
