package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// Limits of one search for service definitions.
const (
	maxJobEntries  = 4000     // directory entries, all directories together
	maxJobFile     = 64 << 10 // bytes of one file
	maxJobBytes    = 8 << 20  // bytes of all files together
	maxJobArgs     = 256      // program arguments of one job
	maxJobDictKeys = 512      // keys of one property list
	maxJobPaths    = 512      // paths one job names
	maxJobsKept    = 4 << 20  // bytes kept of all jobs together
)

// folderJob is one launchd job or systemd unit as its file describes it.
type folderJob struct {
	name   string // label or unit name, "" when its service manager can't be asked
	domain string // launchd domain
	paths  []jobPath
	texts  []string // arguments that are no plain absolute path, such as a shell line
	// starts: it starts a runner script, so it must name a known runner's
	// folder, or it could start any runner by a path this can't follow.
	starts bool
}

type jobPath struct {
	path string
	dir  bool // the working directory, not an argument
}

// jobDir is a directory of service definitions. Jobs in one without a domain
// can't be asked about: they only show that a folder has another job.
type jobDir struct{ path, domain string }

type jobSearch struct {
	dirs  []jobDir
	links []string // more directories a link may point into, see readJobs
	ext   string
	fold  bool // compare paths without regard to case, as macOS volumes do
	parse func([]byte) (folderJob, error)
}

// runnerJobs reads this machine's service definitions. Read-only, no command.
func runnerJobs(ctx context.Context) ([]folderJob, error) {
	var s jobSearch
	switch runtime.GOOS {
	case "darwin":
		s = jobSearch{ext: ".plist", parse: parseLaunchdJob, fold: true, dirs: []jobDir{
			{"/Library/LaunchDaemons", "system"},
			{"/Library/LaunchAgents", ""}, // loaded once per user: which list is not known
		}}
		if home, err := os.UserHomeDir(); err == nil {
			s.dirs = append(s.dirs, jobDir{filepath.Join(home, "Library", "LaunchAgents"), "user/" + strconv.Itoa(os.Geteuid())})
		}
	case "linux":
		s = jobSearch{ext: ".service", parse: parseSystemdJob, links: []string{"/usr/lib/systemd/user", "/lib/systemd/user"}}
		for _, dir := range systemdSystemDirs {
			s.dirs = append(s.dirs, jobDir{dir, "system"})
		}
		if config, err := os.UserConfigDir(); err == nil {
			s.dirs = append(s.dirs, jobDir{filepath.Join(config, "systemd", "user"), ""})
		}
	default:
		return nil, nil
	}
	return s.read(ctx)
}

// read returns every job. With an unreadJobs error the jobs are only those it
// could read: a file it could not may be one more job of the folder asked
// about, so they can show that a runner is not disabled, never that it is. On Linux a unit's drop-in files
// (<unit>.d/*.conf) are read into its job. No link is followed. One that points
// at a file of a searched directory is an alias, and one to /dev/null a masked
// unit; any other counts as not read. Only what finish keeps of a file stays
// in memory, never the file, and that is bounded for all files together.
func (s jobSearch) read(ctx context.Context) ([]folderJob, error) {
	var jobs []folderJob
	seen := map[string]bool{} // a name in an earlier directory shadows later ones
	index := map[string]int{} // where a unit's job is, for its drop-in files
	type dropIn struct {
		key, domain, unit string
		job               folderJob
	}
	var dropIns []dropIn
	entriesLeft, bytesLeft, unread := maxJobEntries, maxJobBytes, 0
	load := func(path string) (folderJob, bool) {
		data, err := readJobFile(path, bytesLeft)
		if err == nil {
			bytesLeft -= len(data)
			var job folderJob
			if job, err = s.parse(data); err == nil {
				return job, true
			}
		}
		unread++
		return folderJob{}, false
	}
	list := func(path string) []os.DirEntry {
		entries, err := readDirMax(path, entriesLeft)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			unread++
		}
		entriesLeft -= len(entries)
		return entries
	}
	for _, dir := range s.dirs {
		for _, entry := range list(dir.path) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			name := entry.Name()
			path := filepath.Join(dir.path, name)
			link := entry.Type()&fs.ModeSymlink != 0
			if unit, ok := strings.CutSuffix(name, ".d"); ok && s.ext == ".service" && (strings.HasSuffix(unit, s.ext) || unit == "service") {
				// Drop-in files add to a unit; those in service.d to every one.
				if link {
					unread++
				}
				if !entry.IsDir() {
					continue
				}
				for _, conf := range list(path) {
					confPath := filepath.Join(path, conf.Name())
					switch {
					case !strings.HasSuffix(conf.Name(), ".conf") || conf.IsDir():
					case conf.Type()&fs.ModeSymlink != 0:
						if target, _ := os.Readlink(confPath); target != "/dev/null" {
							unread++
						}
					default:
						if job, ok := load(confPath); ok {
							dropIns = append(dropIns, dropIn{dir.domain + " " + unit, dir.domain, unit, job})
						}
					}
				}
				continue
			}
			key := dir.domain + " " + name
			if !strings.HasSuffix(name, s.ext) || entry.IsDir() || seen[key] {
				continue
			}
			seen[key] = true
			if link {
				if !s.alias(path) {
					unread++
				}
				continue
			}
			job, ok := load(path)
			if !ok {
				continue
			}
			if job.domain = dir.domain; s.ext == ".service" {
				job.name = name
			}
			index[key] = len(jobs)
			jobs = append(jobs, job)
		}
	}
	for _, d := range dropIns {
		n, ok := index[d.key]
		if !ok {
			// The unit's own file is somewhere else, or there is none.
			n, index[d.key] = len(jobs), len(jobs)
			jobs = append(jobs, folderJob{name: d.unit, domain: d.domain})
		}
		jobs[n].paths = append(jobs[n].paths, d.job.paths...)
		jobs[n].texts = append(jobs[n].texts, d.job.texts...)
	}
	kept := maxJobsKept
	for i := range jobs {
		job := &jobs[i]
		// A template's state says nothing about its instances, and a
		// drop-in for many units has no unit to ask about.
		if job.domain == "" || s.ext == ".service" && (!strings.HasSuffix(job.name, s.ext) || strings.Contains(job.name, "@") || strings.HasSuffix(job.name, "-.service")) {
			job.name = ""
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if job.finish(s.fold) != nil {
			return nil, errJobLimit
		}
		if kept -= job.size(); kept < 0 {
			return nil, errJobLimit
		}
	}
	if unread > 0 {
		return jobs, unreadJobs(unread)
	}
	return jobs, nil
}

// unreadJobs is how many service files or folders could not be read. Neither
// error of a search holds a path: a path names an account and a job.
type unreadJobs int

func (n unreadJobs) Error() string {
	return strconv.Itoa(int(n)) + " of the service files can't be read"
}

var errJobLimit = errors.New("the service files name more than is kept")

func (s jobSearch) alias(path string) bool {
	target, err := os.Readlink(path)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	target = filepath.Clean(target)
	dir := filepath.Dir(target)
	return target == "/dev/null" || slices.Contains(s.links, dir) ||
		slices.ContainsFunc(s.dirs, func(d jobDir) bool { return d.path == dir })
}

func readDirMax(path string, limit int) ([]os.DirEntry, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > limit {
		return nil, fmt.Errorf("%s: too many files", path)
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

func readJobFile(path string, left int) ([]byte, error) {
	f, err := platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	limit := min(maxJobFile, left)
	if !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, fmt.Errorf("%s: not a regular file or too large", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err == nil && len(data) > limit {
		err = fmt.Errorf("%s: too large", path)
	}
	return data, err
}

// runnerScripts are the runner's own files that a service starts.
var runnerScripts = []string{"runsvc.sh", "run.sh", "run-helper.sh", "Runner.Listener", "RunnerService.js"}

// add takes one argument, or the working directory. An absolute argument with
// a blank in it is a path or a shell line: it is kept as both.
func (j *folderJob) add(value string, dir bool) {
	value = strings.Clone(value) // not the file it was cut from
	if filepath.IsAbs(value) {
		j.paths = append(j.paths, jobPath{filepath.Clean(value), dir})
		if dir || pathWord(value) {
			return
		}
	}
	if value != "" && !dir {
		j.texts = append(j.texts, value)
	}
}

// finish works out what the job names, however it spells it. A relative
// argument is a path from the working directory. A shell line gives the
// absolute paths in it. Every path is kept a second time without its symbolic
// links, and with fold all in lower case. The job starts a runner script when
// an argument names one; in a shell line, or without a working directory, the
// name alone is enough.
func (j *folderJob) finish(fold bool) error {
	workDir := ""
	for _, p := range j.paths {
		if p.dir {
			workDir = p.path
		}
	}
	script := func(name string) bool {
		return slices.ContainsFunc(runnerScripts, func(s string) bool { return s == name || fold && strings.EqualFold(s, name) })
	}
	for _, text := range j.texts {
		if workDir != "" && pathWord(text) && !filepath.IsAbs(text) && !strings.HasPrefix(text, "-") {
			j.paths = append(j.paths, jobPath{path: filepath.Join(workDir, text)})
			continue
		}
		shellWords(text, func(word string, whole bool) {
			if whole && len(j.paths) <= maxJobPaths {
				j.paths = append(j.paths, jobPath{path: filepath.Clean(word)})
			} else if !whole && script(filepath.Base(word)) {
				j.starts = true
			}
		})
	}
	if len(j.paths) > maxJobPaths {
		return errors.New("too many paths")
	}
	for _, p := range slices.Clone(j.paths) {
		if base := filepath.Base(p.path); !p.dir && script(base) && !notARunnerScript(p.path, strings.EqualFold(base, "run.sh")) {
			j.starts = true
		}
		if physical := physicalRoot(p.path); physical != p.path {
			j.paths = append(j.paths, jobPath{physical, p.dir})
		}
	}
	if fold {
		for i := range j.paths {
			j.paths[i].path = strings.ToLower(j.paths[i].path)
		}
		for i := range j.texts {
			j.texts[i] = strings.ToLower(j.texts[i])
		}
	}
	return nil
}

// notARunnerScript: nothing is at path, so it starts nothing; or, for a name
// as common as run.sh, its folder is shown to hold no bin/Runner.Listener (as
// FindLaunchers takes it). A path that can't be followed is not shown.
func notARunnerScript(path string, common bool) bool {
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || !common {
		return errors.Is(err, fs.ErrNotExist)
	}
	_, err = os.Lstat(filepath.Join(filepath.Dir(physical), "bin", "Runner.Listener"))
	return errors.Is(err, fs.ErrNotExist)
}

// size is what the job holds in memory, about.
func (j folderJob) size() int {
	n := len(j.name) + 64
	for _, p := range j.paths {
		n += len(p.path) + 24
	}
	for _, text := range j.texts {
		n += len(text) + 16
	}
	return n
}

// pathWord reports whether s is made of path characters only.
func pathWord(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < 0x80 && !pathByte(byte(r)) })
}

// shellWords gives the runs of path characters in a shell line. whole is set
// for an absolute path that starts its argument, after quotes or an = at
// most. The /run.sh of "$DIR"/run.sh or ${DIR}/run.sh is only a path's end.
func shellWords(text string, fn func(word string, whole bool)) {
	for i := 0; i < len(text); {
		if !pathByte(text[i]) {
			i++
			continue
		}
		end := i
		for end < len(text) && pathByte(text[end]) {
			end++
		}
		before := strings.TrimRight(text[:i], `"'`)
		starts := before == "" || strings.IndexByte(" \t\n=", before[len(before)-1]) >= 0
		fn(text[i:end], starts && text[i] == '/')
		i = end
	}
}

// touches reports whether the job names root or anything in it.
func (j folderJob) touches(roots []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		return slices.ContainsFunc(j.paths, func(p jobPath) bool { return within(root, p.path) }) ||
			slices.ContainsFunc(j.texts, func(text string) bool { return namesPath(text, root) })
	})
}

// runsFrom reports whether the job's program or working directory is in root.
// One that only names root, or its _work or _diag, may be a cleanup job.
func (j folderJob) runsFrom(roots []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		return slices.ContainsFunc(j.paths, func(p jobPath) bool {
			if !within(root, p.path) {
				return false
			}
			rel, _ := filepath.Rel(root, p.path)
			first, _, _ := strings.Cut(rel, string(filepath.Separator))
			return first != "_work" && first != "_diag" && (first != "." || p.dir)
		})
	})
}

// namesPath reports whether text holds root as a whole path or the start of
// one: /r/runner-1 is not in "cd /r/runner-10".
func namesPath(text, root string) bool {
	for from := 0; ; {
		i := strings.Index(text[from:], root)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(root)
		if (start == 0 || !pathByte(text[start-1])) && (end == len(text) || text[end] == '/' || !pathByte(text[end])) {
			return true
		}
		from = start + 1
	}
}

func pathByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c >= 0x80 || strings.IndexByte("/._-+@,", c) >= 0
}

func jobRoots(root string, fold bool) []string {
	roots := []string{filepath.Clean(root), physicalRoot(root)}
	if fold {
		roots[0], roots[1] = strings.ToLower(roots[0]), strings.ToLower(roots[1])
	}
	return slices.Compact(roots)
}

// knownRoots is every runner folder of local, as jobs are compared with it.
func knownRoots(local []Local, fold bool) []string {
	var roots []string
	for _, r := range local {
		if KnownRoot(r.Root) {
			roots = append(roots, jobRoots(r.Root, fold)...)
		}
	}
	return roots
}

// jobsOfFolder finds every job that names local[i]'s root, one per name. The
// runner is disabled only when all of them are (what that leaves open: SPEC.md
// §3.2).
// Without a job whose program or working directory is in the root there is
// none. ok is false when they can't speak for the runner: too many, one whose
// service manager can't be asked, one that names another known runner's root
// too, or one whose name a file elsewhere has as well.
func jobsOfFolder(jobs []folderJob, local []Local, i int, fold bool) (found []folderJob, ok bool) {
	roots := jobRoots(local[i].Root, fold)
	same := func(a, b folderJob) bool { return a.name == b.name && a.domain == b.domain }
	runs := false
	var others []folderJob
	for _, job := range jobs {
		if !job.touches(roots) {
			others = append(others, job)
			continue
		}
		runs = runs || job.runsFrom(roots)
		if job.name == "" || !slices.ContainsFunc(found, func(f folderJob) bool { return same(f, job) }) {
			found = append(found, job)
		}
	}
	if !runs {
		return nil, true
	}
	if len(found) > maxRunnerUnits {
		return nil, false
	}
	for _, job := range found {
		if job.name == "" || namesOtherRunner(job, local, i, fold) ||
			slices.ContainsFunc(others, func(o folderJob) bool { return same(o, job) }) {
			return nil, false
		}
	}
	return found, true
}

func namesOtherRunner(job folderJob, local []Local, i int, fold bool) bool {
	for k := range local {
		if k != i && KnownRoot(local[k].Root) && job.touches(jobRoots(local[k].Root, fold)) {
			return true
		}
	}
	return false
}

var anySystemdUnit = regexp.MustCompile(`^[A-Za-z0-9_.@:\\][A-Za-z0-9_.@:\\-]{0,240}\.service$`)

// parseSystemdJob reads ExecStart and WorkingDirectory of a unit file.
func parseSystemdJob(data []byte) (folderJob, error) {
	var job folderJob
	inService := false
	for line := range strings.Lines(strings.ReplaceAll(string(data), "\\\n", " ")) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inService = line == "[Service]"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inService || !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "WorkingDirectory":
			job.add(strings.Trim(strings.TrimPrefix(value, "-"), `"' `), true)
		case "ExecStart":
			value = strings.TrimLeft(value, "@-:+!|")
			words := strings.Fields(value)
			if len(words) > maxJobArgs {
				return folderJob{}, errors.New("too many arguments")
			}
			if strings.ContainsAny(value, "\"'\\") {
				// Where a quoted argument ends is not worked out: the line
				// is read as a shell line is.
				job.texts = append(job.texts, strings.Clone(value))
				continue
			}
			for _, word := range words {
				job.add(word, false)
			}
		}
	}
	return job, nil
}
