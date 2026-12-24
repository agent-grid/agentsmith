package upgrade

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// The Windows flow runs here against a fake directory and a fake SCM, on
// every platform. The real calls are tested by win_windows_test.go.

const (
	fakePF      = `C:\Program Files`
	fakeDir     = `C:\Program Files\agentsmith`
	fakeBin     = `C:\Program Files\agentsmith\agentsmith.exe`
	runnerPID   = 4242 // an observed runner's Runner.Listener.exe
	runnerImage = `C:\actions-runner\bin\Runner.Listener.exe`
)

// winBuild is the content of a fake agentsmith.exe: its version, whether it
// lists drain, and whether it starts as a service.
func winBuild(ver string, drain, broken bool) []byte {
	b := "agentsmith-build " + ver
	if drain {
		b += " drain"
	}
	if broken {
		b += " broken"
	}
	return append(fakePE(0x8664), b...)
}

// fakePE is the smallest header checkPEHeader accepts: MZ, e_lfanew at
// 0x3c, then "PE\0\0", the machine and an executable image.
func fakePE(machine uint16) []byte {
	h := make([]byte, 0x40+24)
	h[0], h[1] = 'M', 'Z'
	binary.LittleEndian.PutUint32(h[0x3c:], 0x40)
	copy(h[0x40:], "PE\x00\x00")
	binary.LittleEndian.PutUint16(h[0x44:], machine)
	binary.LittleEndian.PutUint16(h[0x56:], 0x0002)
	return h
}

// buildFields are the fields of a fake build after its PE header.
func buildFields(data []byte) []string {
	i := bytes.Index(data, []byte("agentsmith-build"))
	if i < 0 {
		return nil
	}
	return strings.Fields(string(data[i:]))
}

type fakeEntry struct {
	data      []byte
	untrusted bool // Check fails (a foreign write ACE, a reparse point)
	protected bool // created by Create, not yet Released
	running   bool // an image a process runs: rename yes, delete no
}

// fakeWinDir is the binary's directory. Renames never replace, as
// MoveFileEx without MOVEFILE_REPLACE_EXISTING; a running image cannot be
// removed.
type fakeWinDir struct {
	mu         sync.Mutex
	files      map[string]*fakeEntry
	log        []string
	renames    int
	failRename int // the n-th rename fails without renaming (crash before it)
	locked     bool
}

func newFakeWinDir() *fakeWinDir { return &fakeWinDir{files: map[string]*fakeEntry{}} }

func (d *fakeWinDir) put(name string, data []byte) *fakeEntry {
	e := &fakeEntry{data: data}
	d.files[name] = e
	return e
}

func (d *fakeWinDir) data(name string) []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.files[name]; e != nil {
		return e.data
	}
	return nil
}

func (d *fakeWinDir) names() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for n := range d.files {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (d *fakeWinDir) Path() string { return fakeDir }

func (d *fakeWinDir) Hash(name string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.files[name]
	if e == nil {
		return "", fs.ErrNotExist
	}
	return sum(e.data), nil
}

func (d *fakeWinDir) Check(name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.files[name]
	switch {
	case e == nil:
		return fs.ErrNotExist
	case e.untrusted:
		return errors.New("lets S-1-5-32-545 change it (access mask 0x2)")
	}
	return nil
}

type fakeWriter struct {
	d    *fakeWinDir
	name string
	buf  bytes.Buffer
}

func (w *fakeWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *fakeWriter) Close() error {
	w.d.mu.Lock()
	defer w.d.mu.Unlock()
	if e := w.d.files[w.name]; e != nil {
		e.data = bytes.Clone(w.buf.Bytes())
	}
	return nil
}

func (d *fakeWinDir) Create(name string) (io.WriteCloser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.files[name] != nil {
		return nil, fs.ErrExist
	}
	d.files[name] = &fakeEntry{protected: true}
	d.log = append(d.log, "create "+short(name))
	return &fakeWriter{d: d, name: name}, nil
}

func (d *fakeWinDir) Release(name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.files[name]
	if e == nil {
		return fs.ErrNotExist
	}
	e.protected = false
	d.log = append(d.log, "release "+short(name))
	return nil
}

func (d *fakeWinDir) move(from, to string, replace bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.files[from]
	if e == nil {
		return fs.ErrNotExist
	}
	if t := d.files[to]; t != nil {
		if !replace {
			return fmt.Errorf("%s exists", to)
		}
		if t.running {
			return fmt.Errorf("%s is in use", to)
		}
	}
	delete(d.files, from)
	d.files[to] = e
	return nil
}

func (d *fakeWinDir) Rename(from, to string) error {
	d.mu.Lock()
	d.renames++
	fail := d.failRename != 0 && d.renames == d.failRename
	d.mu.Unlock()
	if fail {
		return errors.New("injected rename failure")
	}
	if err := d.move(from, to, false); err != nil {
		return err
	}
	d.mu.Lock()
	d.log = append(d.log, "rename "+short(from)+" "+short(to))
	d.mu.Unlock()
	return nil
}

func (d *fakeWinDir) Publish(from, to string) error { return d.move(from, to, true) }

func (d *fakeWinDir) Remove(name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.files[name]
	if e == nil {
		return fs.ErrNotExist
	}
	if e.running {
		return errors.New("in use")
	}
	delete(d.files, name)
	if !strings.HasPrefix(name, journalTemp) && name != journalName {
		d.log = append(d.log, "remove "+short(name))
	}
	return nil
}

func (d *fakeWinDir) Read(name string, max int64) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.files[name]
	if e == nil {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(e.data), nil
}

func (d *fakeWinDir) List(prefix string) ([]string, error) {
	var out []string
	for _, n := range d.names() {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	return out, nil
}

func (d *fakeWinDir) Close() {
	d.mu.Lock()
	d.locked = false
	d.mu.Unlock()
}

// short names temp entries by role in the log.
func short(name string) string {
	if strings.HasPrefix(name, tempPrefix) {
		return "<temp>"
	}
	if strings.HasPrefix(name, journalTemp) {
		return "<journal-temp>"
	}
	return name
}

// fakeSCM is the agentsmith-agent service. Start runs the live binary as a
// new pid unless it is broken; a broken build never reaches running.
type fakeSCM struct {
	mu        sync.Mutex
	cfg       winServiceConfig
	state     winState
	pid       int
	nextPID   int
	ops       []string
	stopHangs bool // the agent ignores the stop until its process is ended
	dir       *fakeWinDir
	now       func() time.Time
	exitAt    time.Time // a "flaky" build's agent exits at this time
	alive     map[int]bool
	exe       map[int]string
	img       map[int]*fakeEntry // the file each agent pid runs, wherever it is renamed
}

func (s *fakeSCM) Config() (winServiceConfig, error) { return s.cfg, nil }
func (s *fakeSCM) Status() (winStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.exitAt.IsZero() && s.now != nil && !s.now().Before(s.exitAt) {
		s.exitAt = time.Time{}
		s.exitLocked()
	}
	return winStatus{State: s.state, PID: s.pid}, nil
}
func (s *fakeSCM) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, "stop")
	if s.state == winStopped {
		return nil
	}
	if s.stopHangs {
		s.state = winStopPending
		return nil
	}
	s.exitLocked()
	return nil
}
func (s *fakeSCM) exitLocked() {
	if s.pid > 0 {
		s.alive[s.pid] = false
		if e := s.img[s.pid]; e != nil {
			s.dir.mu.Lock()
			e.running = false
			s.dir.mu.Unlock()
		}
	}
	s.state, s.pid = winStopped, 0
}
func (s *fakeSCM) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, "start")
	live := s.dir.data(winLive)
	if live == nil || bytes.Contains(live, []byte("broken")) {
		s.state, s.pid = winStopped, 0
		return nil
	}
	s.nextPID++
	s.pid, s.state = s.nextPID, winRunning
	s.alive[s.pid] = true
	s.exe[s.pid] = fakeBin
	s.dir.mu.Lock()
	s.img[s.pid] = s.dir.files[winLive]
	s.img[s.pid].running = true
	s.dir.mu.Unlock()
	if bytes.Contains(live, []byte("flaky")) && s.now != nil {
		s.exitAt = s.now().Add(5 * time.Second) // runs, then exits within the settle window
	}
	return nil
}
func (s *fakeSCM) Close() error { return nil }

// winHarness is one machine: the directory, the service and the server.
type winHarness struct {
	t         *testing.T
	dir       *fakeWinDir
	scm       *fakeSCM
	elevated  bool
	noService bool
	opened    int // OpenService calls
	killed    []int
	openErr   error  // OpenProcess fails
	afterOpen func() // runs between OpenProcess and SCM's second answer
	imageErr  bool   // ProcImageSum fails
	now       time.Time
	srv       *httptest.Server
	manifest  api.Manifest
	body      []byte
	hook      func(string) error
	out, err  bytes.Buffer
}

func newWinHarness(t *testing.T, installed []byte) *winHarness {
	d := newFakeWinDir()
	d.put(winLive, installed)
	scm := &fakeSCM{
		cfg: winServiceConfig{BinaryPathName: `"` + fakeBin + `" agent run`, OwnProcess: true},
		dir: d, alive: map[int]bool{runnerPID: true},
		exe: map[int]string{runnerPID: runnerImage}, img: map[int]*fakeEntry{}, nextPID: 100,
	}
	h := &winHarness{t: t, dir: d, scm: scm, elevated: true, now: time.Unix(1_800_000_000, 0)}
	scm.now = func() time.Time { return h.now }
	h.recordVersion(installed) // service install records the build it installs
	scm.Start()                // the agent runs the installed build
	scm.ops = nil
	h.srv = testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dl/manifest.json":
			json.NewEncoder(w).Encode(h.manifest)
		case "/dl/" + manifestName("windows", "amd64"):
			w.Write(h.body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// serve offers body as the server's build ver.
func (h *winHarness) serve(ver string, body []byte) {
	h.body = body
	h.manifest = api.Manifest{Version: ver, ProtocolVersion: 2, ProtocolMin: 1, Dist: api.DistCurrent, Installer: api.InstallerOK,
		Files: []api.ManifestFile{{Name: manifestName("windows", "amd64"), SHA256: sum(body), Size: int64(len(body))}}}
}

// recordVersion adds build → its version to the version record, as an
// elevated install or a confirmed upgrade does.
func (h *winHarness) recordVersion(build []byte) {
	f := buildFields(build)
	if len(f) < 2 {
		return
	}
	old := map[string]string{}
	if e := h.dir.files[winVersionsName]; e != nil {
		old, _ = service.ParseVersionRecord(e.data)
	}
	keep := map[string]bool{}
	for k := range old {
		keep[k] = true
	}
	data, err := service.VersionRecord(old, keep, sum(build), f[1])
	if err != nil {
		h.t.Fatal(err)
	}
	h.dir.put(winVersionsName, data)
}

// recorded is the version record's entry for build.
func (h *winHarness) recorded(build []byte) string {
	e := h.dir.files[winVersionsName]
	if e == nil {
		return ""
	}
	rec, _ := service.ParseVersionRecord(e.data)
	return rec[sum(build)]
}

func (h *winHarness) env() *WinEnv {
	return &WinEnv{
		GOARCH:       "amd64",
		Elevated:     func() (bool, error) { return h.elevated, nil },
		ProgramFiles: fakePF, ProgramData: `C:\ProgramData`,
		OpenDir: func(dir string, _ func(string) error) (winDir, error) {
			if dir != fakeDir {
				h.t.Fatalf("OpenDir(%q)", dir)
			}
			if h.dir.locked {
				return nil, errors.New("another agentsmith upgrade or rollback is running on this binary")
			}
			h.dir.locked = true
			return h.dir, nil
		},
		OpenService: func() (winService, error) {
			h.opened++
			if h.noService {
				return nil, nil
			}
			return h.scm, nil
		},
		HTTP: httpClient,
		Alive: func(pid int) bool {
			h.scm.mu.Lock()
			defer h.scm.mu.Unlock()
			return h.scm.alive[pid]
		},
		ProcExe: func(pid int) (string, bool) {
			h.scm.mu.Lock()
			defer h.scm.mu.Unlock()
			p, ok := h.scm.exe[pid]
			return p, ok
		},
		ProcImageSum: func(pid int) (string, error) {
			h.scm.mu.Lock()
			defer h.scm.mu.Unlock()
			e := h.scm.img[pid]
			if e == nil || h.imageErr {
				return "", errors.New("image unreadable")
			}
			return sum(e.data), nil
		},
		OpenProcess: func(pid int) (winProcess, error) {
			if h.openErr != nil {
				return nil, h.openErr
			}
			p := &fakeProc{h: h, pid: pid}
			if h.afterOpen != nil {
				h.afterOpen()
			}
			return p, nil
		},
		Hook:           func(step string) error { return h.callHook(step) },
		Now:            func() time.Time { return h.now },
		Sleep:          func(d time.Duration) { h.now = h.now.Add(d) },
		StopTimeout:    30 * time.Second,
		ConfirmTimeout: 60 * time.Second,
		SettleTime:     15 * time.Second,
		Out:            &h.out, Err: &h.err,
	}
}

func (h *winHarness) callHook(step string) error {
	if h.hook != nil {
		return h.hook(step)
	}
	return nil
}

func (h *winHarness) run(args ...string) int {
	h.t.Helper()
	h.out.Reset()
	h.err.Reset()
	opts, err := parseFlags(args)
	if err != nil {
		return ExitUsage
	}
	return RunWindows(context.Background(), h.env(), opts)
}

func (h *winHarness) server() string { return "--server=" + h.srv.URL }

// assertLayout checks the directory holds exactly live and prev (plus the
// lock-free leftovers named in extra) with those bytes.
func (h *winHarness) assertLayout(live, prev []byte) {
	h.t.Helper()
	if got := h.dir.data(winLive); !bytes.Equal(got, live) {
		h.t.Fatalf("live = %q, want %q", got, live)
	}
	if got := h.dir.data(winPrev); !bytes.Equal(got, prev) {
		h.t.Fatalf("prev = %q, want %q", got, prev)
	}
}

// assertRunnerUntouched: the observed runner is alive and was never ended.
func (h *winHarness) assertRunnerUntouched() {
	h.t.Helper()
	if !h.scm.alive[runnerPID] || slices.Contains(h.killed, runnerPID) {
		h.t.Fatalf("the runner process was touched: killed %v", h.killed)
	}
}

// fakeProc is a process held by handle in the fake.
type fakeProc struct {
	h   *winHarness
	pid int
}

func (p *fakeProc) Exited() bool {
	p.h.scm.mu.Lock()
	defer p.h.scm.mu.Unlock()
	return !p.h.scm.alive[p.pid]
}

func (p *fakeProc) Terminate() error {
	p.h.killed = append(p.h.killed, p.pid)
	p.h.scm.mu.Lock()
	defer p.h.scm.mu.Unlock()
	if p.pid == p.h.scm.pid {
		p.h.scm.exitLocked()
	} else {
		p.h.scm.alive[p.pid] = false
	}
	return nil
}

func (p *fakeProc) Close() {}
