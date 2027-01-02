//go:build !windows

package serverupdate

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/release"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "server" && os.Args[2] == "update" && os.Args[3] == childArg { // a real child of a test
		if err := Main(os.Args[3:], os.Stdout, io.Discard, nil); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) == 3 && os.Args[1] == "a round that is killed" {
		roundToKill(os.Args[2])
	}
	os.Exit(testutil.IsolateAgentHome(m, config.SystemTrust().CheckPath))
}

// build is a program of the tests: a file that says how it behaves.
type build struct {
	Version  string
	Says     string // what it names itself, when not Version
	Migrates bool   // it raises the schema
	Broken   string // "", "start", "health", "page", "version", "agents", "own", "restarts", "late", "jobs", "other file"
	Protocol string // "" means 1-2
	Pad      int
}

func (b build) bytes() []byte {
	data, _ := json.Marshal(b)
	return append(data, bytes.Repeat([]byte{' '}, b.Pad)...)
}

func sumOf(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// killed is the panic of a round that is killed.
type killed struct{ step string }

// world is a made-up machine: real folders and a real database, and fakes for
// all the rest.
type world struct {
	t        *testing.T
	folder   string
	data     string
	program  string
	wall     time.Time
	up       time.Duration
	boot     int
	noBoot   bool
	timers   []*timer
	releases map[string]map[string][]byte
	hidden   map[string]bool // withdrawn
	listErr  error
	noGet    string // a file that can't be downloaded
	sent     []string
	ran      map[string]bool // digests of the programs that were run
	sendErr  error
	pid      int
	pids     int
	running  string // the digest of the running program
	runs     build
	began    time.Duration // when it was started
	stops    int
	starts   int
	stopErr  error
	slow     map[string]time.Duration // how long an operation of Data takes
	broken   map[string]error
	soundBad bool
	free     map[string]uint64
	dev      map[string]uint64
	noAgents bool
	packaged bool
	own      string
	steps    []string
	killIn   int  // the round is killed at the n-th step from now; 0: never
	exact    bool // a look every 10 seconds
	real     bool
	child    Data // the real one
	locked   bool // somebody really has the lock
	rows     int
	walRow   string                                // a row that only the -wal of the new version has; "-": it is to leave one
	facts    func(q Request, f *store.UpdateFacts) // changes what the database seems to say
	fault    func(name string) error               // an error of a call of Data, Stop, Start or a sync
	runErr   func() error                          // the service can't be asked
	onStep   func(string)
	seen     map[string]int64 // what agents reported and is not yet written
	ctx      context.Context
}

type timer struct {
	at   time.Duration
	stop context.CancelCauseFunc
}

func testKey(n byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{n}, ed25519.SeedSize))
}

var testKeys = release.Keys{base64.StdEncoding.EncodeToString(testKey(1).Public().(ed25519.PublicKey))}

const (
	testCommit = "0123456789abcdef0123456789abcdef01234567"
	oldVersion = "v0.2.0"
	newVersion = "v0.2.1"
)

func newWorld(t *testing.T) *world { t.Helper(); return makeWorld(t, false) }

// makeWorld with real has the whole database, the whole rule of who may own a
// folder, real syncs and a look every 10 seconds.
func makeWorld(t *testing.T, real bool) *world {
	t.Helper()
	base := testutil.TrustedTempDir(t, config.SystemTrust().CheckPath)
	w := &world{t: t, folder: filepath.Join(base, "updater"), data: filepath.Join(base, "data"), program: filepath.Join(base, "bin", "agentsmith"),
		wall: time.Unix(1_800_000_000, 0), up: time.Hour, boot: 1, releases: map[string]map[string][]byte{}, hidden: map[string]bool{},
		slow: map[string]time.Duration{}, broken: map[string]error{}, free: map[string]uint64{}, dev: map[string]uint64{}, own: "m1", ctx: t.Context()}
	for dir, mode := range map[string]os.FileMode{w.folder: 0711, w.data: 0700, filepath.Dir(w.program): 0755, filepath.Join(w.data, "dist"): 0755} {
		if err := os.MkdirAll(dir, mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(dir, mode)
	}
	w.write(w.program, build{Version: oldVersion}.bytes(), 0755)
	w.write(filepath.Join(w.data, "dist", "checksums.txt"), []byte("old\n"), 0644)
	w.write(filepath.Join(w.data, "server.json"), []byte(`{"public_url":"http://127.0.0.1:7878"}`), 0600)
	w.real = real
	copyTemplate(t, w.data, real)
	w.addRows(3)
	w.boots()
	return w
}

func (w *world) write(path string, data []byte, mode os.FileMode) {
	w.t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) store() *sql.DB {
	w.t.Helper()
	s, err := sqlOpen(filepath.Join(w.data, databaseName))
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *world) exec(s *sql.DB, q string, a ...any) {
	w.t.Helper()
	if _, err := s.Exec(q, a...); err != nil {
		w.t.Fatal(err)
	}
}

// addRows is what a server writes while it runs.
func (w *world) addRows(n int) {
	s := w.store()
	defer s.Close()
	for range n {
		w.rows++
		w.exec(s, `INSERT INTO settings(key,value_json,updated_at) VALUES(?,'1',1)`, fmt.Sprintf("row%04d", w.rows))
	}
}

func (w *world) lastRow() string { return fmt.Sprintf("row%04d", w.rows) }

func (w *world) rowNames(path string) []string {
	w.t.Helper()
	s, err := sqlOpen(path)
	if err != nil {
		w.t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.Query(`SELECT key FROM settings WHERE key LIKE 'row%' ORDER BY key`)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		rows.Scan(&k)
		out = append(out, k)
	}
	return out
}

func (w *world) schema() int {
	f, err := store.InspectForUpdate(context.Background(), filepath.Join(w.data, databaseName), store.UpdateInspect{})
	if err != nil {
		w.t.Fatal(err)
	}
	return f.Schema
}

// addRelease publishes b and eight other files, signed with the test key.
func (w *world) addRelease(b build) {
	files := map[string][]byte{}
	for _, n := range distFiles {
		files[n] = []byte(n + " of " + b.Version + "\n")
	}
	files["agentsmith-linux-amd64"] = b.bytes()
	w.sign(b.Version, files, 1)
}

func (w *world) sign(version string, files map[string][]byte, key byte) {
	var sums strings.Builder
	sums.WriteString(strings.Repeat("a", 64) + "  agentsmith_0.2.1_linux_amd64.tar.gz\n")
	for _, n := range slices.Sorted(maps.Keys(files)) {
		if n != "checksums.txt" && n != release.SignatureFile {
			fmt.Fprintf(&sums, "%s  %s\n", sumOf(files[n]), n)
		}
	}
	files["checksums.txt"] = []byte(sums.String())
	pub := release.Keys{base64.StdEncoding.EncodeToString(testKey(key).Public().(ed25519.PublicKey))}
	sig, err := pub.Sign(testKey(key), version, testCommit, sumOf(files["checksums.txt"]))
	if err != nil {
		w.t.Fatal(err)
	}
	files[release.SignatureFile] = sig
	w.releases[version] = files
}

// Time.

func (w *world) pass(d time.Duration) {
	w.up += d
	w.wall = w.wall.Add(d)
	for _, t := range w.timers {
		if w.up >= t.at {
			t.stop(context.DeadlineExceeded)
		}
	}
	w.report()
}

func (w *world) Now() time.Time { return w.wall }
func (w *world) Boot() (string, time.Duration, error) {
	if w.noBoot {
		return "", 0, errors.New("not known")
	}
	return fmt.Sprint("boot-", w.boot), w.up, nil
}
func (w *world) Elapsed() time.Duration { return time.Duration(w.boot)*1000*time.Hour + w.up }
func (w *world) Sleep(ctx context.Context, d time.Duration) error {
	if !w.real && !w.exact {
		d *= 8 // fewer looks, but an agent stays fresh between two
	}
	w.pass(d)
	w.step("sleep")
	return ctx.Err()
}
func (w *world) WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	c, stop := context.WithCancelCause(ctx)
	w.timers = append(w.timers, &timer{w.up + d, stop})
	return c, func() { stop(context.Canceled) }
}

// The service.

func (w *world) boots() { // the service manager starts what is in place
	w.writeSeen()
	w.pid, w.running = 0, ""
	w.Start(context.Background())
}

func (w *world) Stop(ctx context.Context) error {
	w.stops++
	if err := w.fails("stop"); err != nil {
		return err
	}
	w.writeSeen()
	if w.pid != 0 && w.walRow == "-" && w.runs.Version == newVersion {
		w.leaveWAL()
	}
	if d := w.slow["stop"]; d > 0 {
		w.pass(d)
	}
	if w.stopErr != nil {
		return w.stopErr
	}
	w.pid, w.running = 0, ""
	return ctx.Err()
}

func (w *world) fails(name string) error {
	if w.fault == nil {
		return nil
	}
	return w.fault(name)
}

// leaveWAL writes a row as a server does that is then killed: it is only in the
// -wal.
func (w *world) leaveWAL() {
	w.t.Helper()
	db := filepath.Join(w.data, databaseName)
	s := w.store()
	s.SetMaxOpenConns(1)
	w.exec(s, `PRAGMA journal_mode(WAL)`)
	w.exec(s, `PRAGMA wal_autocheckpoint(0)`)
	w.rows++
	w.walRow = fmt.Sprintf("row%04d", w.rows)
	w.exec(s, `INSERT INTO settings(key,value_json,updated_at) VALUES(?,'1',1)`, w.walRow)
	files := map[string][]byte{}
	for _, n := range []string{db, db + "-wal"} { // as they are while it is open
		data, err := os.ReadFile(n)
		if err != nil || len(data) == 0 {
			w.t.Fatal(n, err)
		}
		files[n] = data
	}
	s.Close()
	for n, data := range files {
		w.write(n, data, 0600)
	}
}

func (w *world) Start(context.Context) error {
	if err := w.fails("start"); err != nil {
		return err
	}
	if w.pid != 0 {
		return nil
	}
	w.starts++
	data, err := os.ReadFile(w.program)
	if err != nil {
		return err
	}
	var b build
	if err := json.Unmarshal(data, &b); err != nil {
		return err
	}
	if b.Broken == "start" {
		return nil // the manager accepts it, and it dies
	}
	// An old program refuses a newer database, as store.Open does.
	s, err := sqlOpen(filepath.Join(w.data, databaseName))
	if err != nil {
		w.t.Fatal(err)
	}
	defer s.Close()
	schema := 0
	s.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&schema)
	known := realSchema(w.t)
	if b.Migrates {
		known++
	}
	if schema > known {
		return nil
	}
	if schema < known {
		if _, err := s.Exec(`INSERT INTO schema_migrations VALUES(?,1)`, known); err != nil {
			w.t.Fatal(err)
		}
	}
	w.rows++
	if _, err := s.Exec(`INSERT INTO settings(key,value_json,updated_at) VALUES(?,'1',1)`, fmt.Sprintf("row%04d", w.rows)); err != nil {
		w.t.Fatal(err)
	}
	if b.Broken == "jobs" {
		s.Exec(`DELETE FROM machines WHERE id='m4'`)
	}
	if b.Broken == "dies" {
		return nil // after it has changed the database
	}
	w.pids++
	w.pid, w.running, w.runs, w.began = 100+w.pids, sumOf(data), b, w.up
	w.report()
	return nil
}

func (w *world) Running(context.Context) (int, string, error) {
	if w.runErr != nil {
		if err := w.runErr(); err != nil {
			return 0, "", err
		}
	}
	switch w.runs.Broken {
	case "loop": // the service manager starts it again and again
		if w.pid != 0 {
			w.pids++
			w.pid = 100 + w.pids
		}
	case "restarts":
		if w.pid != 0 && w.up-w.began > 3*time.Minute {
			w.pids++
			w.pid, w.began = 100+w.pids, w.up
		}
	case "other file":
		return w.pid, strings.Repeat("b", 64), nil
	}
	return w.pid, w.running, nil
}

// report is what the agents tell a running server.
func (w *world) report() {
	if w.pid == 0 || w.noAgents {
		return
	}
	ids := []string{"m1", "m2", "m3", "m4"}
	switch w.runs.Broken {
	case "agents":
		ids = ids[:1]
	case "half":
		ids = ids[:2]
	case "own":
		ids = ids[1:]
	}
	w.seen = map[string]int64{}
	for _, id := range ids {
		w.seen[id] = w.wall.Unix()
	}
}

// writeSeen writes what was reported. Opening the database takes long, so this
// waits until the server stops, and Do adds what is not yet written. With real,
// it is written before every read.
func (w *world) writeSeen() {
	if len(w.seen) == 0 {
		return
	}
	s, err := sqlOpen(filepath.Join(w.data, databaseName))
	if err != nil {
		return
	}
	defer s.Close()
	var q strings.Builder
	for id, at := range w.seen {
		fmt.Fprintf(&q, "UPDATE machines SET last_seen_at=%d WHERE id='%s';", at, id)
	}
	s.Exec(q.String())
	w.seen = nil
}

func (w *world) Look(_ context.Context, address string) (Look, error) {
	if address != "http://127.0.0.1:7878" {
		return Look{}, errors.New("wrong address")
	}
	if w.pid == 0 {
		return Look{}, errors.New("no answer")
	}
	l := Look{Healthy: true, Version: w.runs.Version, Page: true}
	switch w.runs.Broken {
	case "health", "loop":
		l.Healthy = false
	case "page":
		l.Page = false
	case "version":
		l.Version = oldVersion
	case "late":
		l.Healthy = w.up-w.began > 9*time.Minute
	case "too late":
		l.Healthy = w.up-w.began > 11*time.Minute
	case "breaks later":
		l.Healthy = w.up-w.began < 12*time.Minute && w.up-w.began > 8*time.Minute
	}
	return l, nil
}

// The rest.

func (w *world) Send(_ context.Context, text string) error {
	if w.sendErr == nil {
		w.sent = append(w.sent, text)
	}
	return w.sendErr
}

func (w *world) List(context.Context) ([]string, error) {
	var out []string
	for v := range w.releases {
		if !w.hidden[v] {
			out = append(out, v)
		}
	}
	return out, w.listErr
}

func (w *world) Open(_ context.Context, version, file string) (io.ReadCloser, error) {
	data, ok := w.releases[version][file]
	if !ok || w.noGet == file {
		return nil, errors.New("404")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (w *world) Free(path string) (uint64, uint64, error) {
	name := filepath.Base(path)
	free, ok := w.free[name]
	if !ok {
		free = 1 << 40
	}
	return w.dev[name], free, nil
}

func (w *world) Run(_ context.Context, program string, args ...string) (string, error) {
	data, err := os.ReadFile(program)
	if err != nil {
		return "", err
	}
	if w.ran == nil {
		w.ran = map[string]bool{}
	}
	w.ran[sumOf(data)] = true
	var b build
	if err := json.Unmarshal(data, &b); err != nil {
		return "", err
	}
	if b.Says == "" {
		b.Says = b.Version
	}
	if len(args) == 2 && args[1] == "--protocol" && b.Protocol != "none" {
		if b.Protocol == "" {
			b.Protocol = "1-2"
		}
		return "protocol: " + b.Protocol + "\n", nil
	}
	return "agentsmith " + b.Says + "\n", nil
}

// Do sends every request and reply through JSON, as the child process will.
func (w *world) Do(ctx context.Context, q Request) (Reply, error) {
	over := func(v, to any) {
		data, err := json.Marshal(v)
		if err == nil {
			err = json.Unmarshal(data, to)
		}
		if err != nil {
			w.t.Fatal(err)
		}
	}
	var sent Request
	over(q, &sent)
	if d := w.slow[q.Op]; d > 0 {
		w.pass(d)
	}
	if err := w.broken[q.Op]; err != nil {
		return Reply{}, err
	}
	if err := w.fails("data " + q.Op); err != nil {
		return Reply{}, err
	}
	if w.real {
		w.writeSeen()
	}
	var local Data = LocalData{Dir: w.data, hook: w.step, sync: w.sync()}
	if w.child != nil {
		local = w.child
	}
	got, err := local.Do(ctx, sent)
	if w.pid != 0 && q.Op == OpInspect && !q.Copy {
		for i := range got.Facts.Agents {
			a := &got.Facts.Agents[i]
			if at, ok := w.seen[a.ID]; ok {
				a.SeenAt, a.Online = at, time.Unix(q.Now, 0).Sub(time.Unix(at, 0)) <= store.OnlineAfter
			}
		}
	}
	if q.Op == OpSpace {
		got.Dev = w.dev["data"]
		if free, ok := w.free["data"]; ok {
			got.Free = free
		} else {
			got.Free = 1 << 40
		}
	}
	if q.Sound && q.Copy && w.soundBad {
		got.Facts.Sound = "row 3 missing"
	}
	if w.facts != nil && q.Op == OpInspect {
		w.facts(q, &got.Facts)
	}
	var out Reply
	over(got, &out)
	return out, err
}

func (w *world) step(name string) {
	w.steps = append(w.steps, name)
	if w.onStep != nil {
		w.onStep(name)
	}
	if w.killIn > 0 {
		if w.killIn--; w.killIn == 0 {
			panic(killed{name})
		}
	}
}

// quickTrust is SystemTrust without the ACLs, which macOS lists with a program
// for each folder on the way. TestUpdate has the whole rule.
func quickTrust() config.Trust {
	t := config.SystemTrust()
	t.Lstat = func(path string) (config.FileOwner, error) {
		info, err := os.Lstat(path)
		if err != nil {
			return config.FileOwner{}, err
		}
		uid, _ := platform.FileUID(info)
		return config.FileOwner{UID: uid, Mode: info.Mode()}, nil
	}
	return t
}

func (w *world) sync() func(*os.File) error {
	if w.real {
		return nil
	}
	return func(*os.File) error { return w.fails("sync") } // TestUpdate has the real one
}

func (w *world) updater() *Updater {
	trust := quickTrust()
	if w.real {
		trust = config.SystemTrust()
	}
	return &Updater{Folder: w.folder, Program: w.program, GOOS: "linux", GOARCH: "amd64", Trust: trust, Owner: uint32(os.Geteuid()),
		Source: w, Clock: w, Service: w, Server: w, Data: w, Disk: w, Sender: w, Runner: w, Verify: testKeys.Verify,
		PackageOwned: func(string) bool { return w.packaged },
		OwnMachine:   func(context.Context) (string, error) { return w.own, nil }, Hook: w.step, sync: w.sync()}
}

// round runs one; dead says that it was killed.
func (w *world) round() (res Result, dead bool) {
	w.t.Helper()
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(killed); !ok {
				panic(p)
			}
			dead = true
		}
	}()
	return w.run(false), false
}

// run tries again when a lock is held: on macOS the ACL of a file is read by a
// program, and the child of a parallel test has our lock until it execs.
func (w *world) run(repaired bool) Result {
	for n := 0; ; n++ {
		res := w.updater().Run(w.ctx, repaired)
		if res.Reason != errBusy.Error() || w.locked || n == 1_000_000 {
			return res
		}
		runtime.Gosched()
	}
}

func (w *world) mustRound(outcome string) Result {
	w.t.Helper()
	res, dead := w.round()
	if dead || res.Outcome != outcome {
		w.t.Fatalf("the round was killed (%v) or ended with %q, not %q: %s %v", dead, res.Outcome, outcome, res.Reason, res.Notes)
	}
	return res
}

// due sees the release and lets its time pass.
func (w *world) due() {
	w.t.Helper()
	w.mustRound(Waiting)
	w.pass(defaultDelay)
}

func (w *world) programVersion() string {
	out, err := w.Run(nil, w.program)
	if err != nil {
		w.t.Fatal(err)
	}
	return strings.TrimSpace(strings.TrimPrefix(out, "agentsmith "))
}

// whole checks that program, dist/ and the running server are all of version.
func (w *world) whole(version string) {
	w.t.Helper()
	if v := w.programVersion(); v != version {
		w.t.Errorf("the program is %s", v)
	}
	if w.pid == 0 || w.runs.Version != version {
		w.t.Errorf("%s runs (pid %d)", w.runs.Version, w.pid)
	}
	sums, err := os.ReadFile(filepath.Join(w.data, "dist", "checksums.txt"))
	if err != nil {
		w.t.Error(err)
	}
	want := "old\n"
	if version != oldVersion {
		want = string(w.releases[version]["checksums.txt"])
		names, _ := os.ReadDir(filepath.Join(w.data, "dist"))
		if len(names) != 9 {
			w.t.Errorf("dist/ has %d files", len(names))
		}
	}
	if string(sums) != want {
		w.t.Errorf("dist/ is of another version: %.80q", sums)
	}
	if _, err := os.Stat(filepath.Join(w.folder, journalFile)); err == nil {
		w.t.Error("the journal is still there")
	}
}
