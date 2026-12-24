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
)

// folderJob is one launchd job or systemd unit as its file describes it.
type folderJob struct {
	name   string // label or unit name, "" when its service manager can't be asked
	domain string // launchd domain
	paths  []jobPath
	texts  []string // arguments that are no absolute path, such as a shell line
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
	parse func([]byte) (folderJob, error)
}

// runnerJobs reads this machine's service definitions. Read-only, no command.
func runnerJobs(ctx context.Context) ([]folderJob, error) {
	var s jobSearch
	switch runtime.GOOS {
	case "darwin":
		s = jobSearch{ext: ".plist", parse: parseLaunchdJob, dirs: []jobDir{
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

// read returns every job, or an error when one could not be read: it could be
// a second job of the folder asked about. No link is followed. One that points
// at a file of a searched directory is an alias, and one to /dev/null a masked
// unit; any other counts as not read.
func (s jobSearch) read(ctx context.Context) ([]folderJob, error) {
	var jobs []folderJob
	seen := map[string]bool{} // a name in an earlier directory shadows later ones
	entriesLeft, bytesLeft := maxJobEntries, maxJobBytes
	for _, dir := range s.dirs {
		entries, err := readDirMax(dir.path, entriesLeft)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		entriesLeft -= len(entries)
		for _, entry := range entries {
			key := dir.domain + " " + entry.Name()
			if !strings.HasSuffix(entry.Name(), s.ext) || entry.IsDir() || seen[key] {
				continue
			}
			seen[key] = true
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			path := filepath.Join(dir.path, entry.Name())
			if entry.Type()&fs.ModeSymlink != 0 {
				if s.alias(path) {
					continue
				}
				return nil, fmt.Errorf("%s is a symbolic link", path)
			}
			data, err := readJobFile(path, bytesLeft)
			if err != nil {
				return nil, err
			}
			bytesLeft -= len(data)
			job, err := s.parse(data)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if job.domain = dir.domain; job.domain == "" {
				job.name = ""
			} else if s.ext == ".service" {
				job.name = entry.Name()
			}
			job.resolve()
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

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

func (j *folderJob) add(value string, dir bool) {
	if filepath.IsAbs(value) {
		j.paths = append(j.paths, jobPath{filepath.Clean(value), dir})
	} else if value != "" && !dir {
		j.texts = append(j.texts, value)
	}
}

// resolve adds the paths without symbolic links, only for a job that starts a
// runner script, so no path of an unrelated job is touched.
func (j *folderJob) resolve() {
	if !slices.ContainsFunc(j.paths, func(p jobPath) bool { return slices.Contains(runnerScripts, filepath.Base(p.path)) }) {
		return
	}
	for _, p := range slices.Clone(j.paths) {
		if physical := physicalRoot(p.path); physical != p.path {
			j.paths = append(j.paths, jobPath{physical, p.dir})
		}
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
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c >= 0x80 || strings.IndexByte("/._-", c) >= 0
}

func jobRoots(root string) []string {
	return slices.Compact([]string{filepath.Clean(root), physicalRoot(root)})
}

// jobsOfFolder finds every job that names local[i]'s root, one per name. The
// runner is disabled only when all of them are: then nothing can start it.
// Without a job whose program or working directory is in the root there is
// none. ok is false when they can't speak for the runner: too many, one whose
// service manager can't be asked, one that names another known runner's root
// too, or one whose name a file elsewhere has as well.
func jobsOfFolder(jobs []folderJob, local []Local, i int) (found []folderJob, ok bool) {
	roots := jobRoots(local[i].Root)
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
		if job.name == "" || namesOtherRunner(job, local, i) ||
			slices.ContainsFunc(others, func(o folderJob) bool { return same(o, job) }) {
			return nil, false
		}
	}
	return found, true
}

func namesOtherRunner(job folderJob, local []Local, i int) bool {
	for k := range local {
		if k != i && KnownRoot(local[k].Root) && job.touches(jobRoots(local[k].Root)) {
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
			// The words are enough for a plain command line. The whole line
			// also finds a root inside quotes, which then only counts as named.
			words := strings.Fields(value)
			if len(words) > maxJobArgs {
				return folderJob{}, errors.New("too many arguments")
			}
			for n, word := range words {
				if n == 0 {
					word = strings.TrimLeft(word, "@-:+!|")
				}
				if word = strings.Trim(word, `"'`); filepath.IsAbs(word) {
					job.add(word, false)
				}
			}
			job.texts = append(job.texts, value)
		}
	}
	return job, nil
}
