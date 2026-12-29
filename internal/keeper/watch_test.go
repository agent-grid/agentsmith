package keeper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/azurepower"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

const goodWatch = `{
 "min_left_s": 64800, "max_left_s": 83700,
 "alarm_url_file": "/var/lib/agentsmith-watch/alarm",
 "azure": {"tenant_id": "00000000-0000-4000-8000-000000000002", "client_id": "00000000-0000-4000-8000-000000000003",
  "cert_file": "/var/lib/agentsmith-watch/cert.pem", "key_file": "/var/lib/agentsmith-watch/key.pem"},
 "machines": [
  {"azure_id": "` + testAzure + `build-1", "should_run": true},
  {"azure_id": "` + testAzure + `build-2", "should_run": false}
 ]}`

func parseWatch(t *testing.T, raw string) (WatchFile, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the watch runs on macOS or Linux")
	}
	old := checkPath
	defer func() { checkPath = old }()
	checkPath = func(string) error { return nil }
	path := filepath.Join(t.TempDir(), "watch.json")
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	return loadWatch(path)
}

func TestWatchList(t *testing.T) {
	f, err := parseWatch(t, goodWatch)
	if err != nil || len(f.Machines) != 2 || !*f.Machines[0].ShouldRun || *f.Machines[1].ShouldRun || f.Machines[1].name() != "ci/build-2" {
		t.Fatalf("%+v %v", f, err)
	}
	for name, change := range map[string][2]string{
		"should_run missing":        {`, "should_run": false`, ``},
		"should_run null":           {`"should_run": false`, `"should_run": null`},
		"should_run as text":        {`"should_run": false`, `"should_run": "false"`},
		"should_run twice":          {`"should_run": false`, `"should_run": false, "should_run": true`},
		"a field of the keeper":     {`"min_left_s"`, `"act": true, "min_left_s"`},
		"no lower limit":            {`"min_left_s": 64800, `, ``},
		"no upper limit":            {`, "max_left_s": 83700`, ``},
		"lower limit too low":       {`64800`, `599`},
		"upper limit too high":      {`83700`, `84601`},
		"its own limits, wrong way": {`"should_run": true`, `"should_run": true, "min_left_s": 83700`},
		"its own limit too low":     {`"should_run": true`, `"should_run": true, "min_left_s": 599`},
		"its own limit too high":    {`"should_run": true`, `"should_run": true, "max_left_s": 84601`},
		"limits the wrong way":      {`64800`, `83700`},
		"no outside alarm":          {` "alarm_url_file": "/var/lib/agentsmith-watch/alarm",`, ``},
		"alarm not a full path":     {`"/var/lib/agentsmith-watch/alarm"`, `"alarm"`},
		"no tenant":                 {`00000000-0000-4000-8000-000000000002`, `x`},
		"key not a full path":       {`"/var/lib/agentsmith-watch/key.pem"`, `"key.pem"`},
		"machine twice":             {`build-2`, `BUILD-1`},
		"not one VM":                {`build-2`, `build-2/start`},
		"something after it":        {"\n ]}", "\n ]} {}"},
		"an unknown machine's id":   {`"azure_id"`, `"machine_id"`},
	} {
		changed := strings.Replace(goodWatch, change[0], change[1], 1)
		if changed == goodWatch {
			t.Fatalf("%s: the test changes nothing", name)
		}
		if f, err := parseWatch(t, changed); err == nil || len(f.Machines) != 0 {
			t.Errorf("%s: accepted: %+v, %v", name, f, err)
		}
	}
	// The root rule holds here too.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		path := filepath.Join(t.TempDir(), "watch.json")
		if err := os.WriteFile(path, []byte(goodWatch), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadWatch(path); err == nil {
			t.Error("a list of the own account was taken")
		}
	}
}

// post is a watch with a simulated Azure and a simulated outside alarm.
type post struct {
	*watcher
	f     WatchFile
	bad   error // the list can't be used
	at    time.Time
	power map[string]string // by VM name
	clock map[string]string
	fail  map[string]error
	mu    sync.Mutex
	asked []string
	pings int // taken
	tries int // all
	deny  bool
	file  string // of the alarm's address
	out   strings.Builder
}

func newPost(t *testing.T) *post {
	t.Helper()
	f, err := parseWatch(t, goodWatch)
	if err != nil {
		t.Fatal(err)
	}
	p := &post{f: f, at: time.Date(2026, 1, 2, 12, 0, 20, 0, time.UTC), power: map[string]string{"build-1": "running", "build-2": "running"},
		clock: map[string]string{"build-1": "1100", "build-2": "1100"}, fail: map[string]error{}}
	srv := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		p.tries++
		if p.deny {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		p.pings++
	}))
	p.file = filepath.Join(t.TempDir(), "alarm")
	if err := os.WriteFile(p.file, []byte("https://alarm.example.com/secret-path"), 0o600); err != nil {
		t.Fatal(err)
	}
	address, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	outside := newHTTP(requestTimeout)
	outside.Transport = toFake{address, outside.Transport}
	p.watcher = &watcher{first: f, load: func() (WatchFile, error) { return p.f, p.bad }, now: func() time.Time { return p.at },
		alarm: &alarm{file: p.file, http: outside}, log: slog.New(slog.NewTextHandler(&p.out, nil)),
		see: func(_ context.Context, id string) (string, string, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			vm := id[strings.LastIndex(id, "/")+1:]
			p.asked = append(p.asked, vm)
			return p.power[vm], p.clock[vm], p.fail[vm]
		}}
	return p
}

// next goes on by d, looks, and reports whether the watcher outside heard of it.
func (p *post) next(d time.Duration) bool {
	was := p.pings
	p.at = p.at.Add(d)
	p.round(context.Background())
	return p.pings > was
}

func TestWatchPingsOnlyWhenAllIsWell(t *testing.T) {
	off := errors.New("fixture")
	for name, c := range map[string]struct {
		change func(*post)
		code   string // "" is a ping
	}{
		"all is well":          {func(*post) {}, ""},
		"exactly 18 hours":     {func(p *post) { p.at = p.at.Truncate(time.Minute); p.clock["build-1"] = "0600" }, ""},
		"a minute less":        {func(p *post) { p.at = p.at.Truncate(time.Minute); p.clock["build-1"] = "0559" }, tooShort},
		"exactly 23 h 15 min":  {func(p *post) { p.at = p.at.Truncate(time.Minute); p.clock["build-1"] = "1115" }, ""},
		"a minute more":        {func(p *post) { p.at = p.at.Truncate(time.Minute); p.clock["build-1"] = "1116" }, tooLong},
		"the time just passed": {func(p *post) { p.clock["build-1"] = "1200" }, tooLong},
		"minutes left":         {func(p *post) { p.clock["build-1"] = "1205" }, tooShort},
		"other limits":         {func(p *post) { p.f.MinLeftS = 3600; p.clock["build-1"] = "1400" }, ""},
		"its own limits": {func(p *post) {
			p.f.Machines[0].MinLeftS = 3600
			p.f.Machines[0].MaxLeftS = 7200
			p.clock["build-1"] = "1330"
		}, ""},
		"under its own":             {func(p *post) { p.f.Machines[0].MinLeftS = 3600; p.clock["build-1"] = "1230" }, tooShort},
		"over its own":              {func(p *post) { p.f.Machines[0].MinLeftS = 3600; p.f.Machines[0].MaxLeftS = 7200 }, tooLong},
		"no fitting schedule":       {func(p *post) { p.clock["build-1"] = "" }, ShutdownUnfit},
		"a read failed":             {func(p *post) { p.fail["build-1"] = off }, notSeen},
		"stopping":                  {func(p *post) { p.power["build-1"] = "stopping" }, notRunning},
		"stopped":                   {func(p *post) { p.power["build-1"] = "stopped" }, notRunning},
		"deallocated":               {func(p *post) { p.power["build-1"] = "deallocated" }, notRunning},
		"no power state":            {func(p *post) { p.power["build-1"] = "unknown" }, notRunning},
		"starting":                  {func(p *post) { p.power["build-1"] = "starting" }, ""},
		"starting, time too short":  {func(p *post) { p.power["build-1"] = "starting"; p.clock["build-1"] = "1300" }, tooShort},
		"the one that is off fails": {func(p *post) { p.fail["build-2"] = off; p.power["build-2"] = "deallocated"; p.clock["build-2"] = "" }, ""},
		"it should be on now": {func(p *post) {
			yes := true
			p.f.Machines = []WatchedVM{p.f.Machines[0], {AzureID: p.f.Machines[1].AzureID, ShouldRun: &yes}}
			p.power["build-2"] = "deallocated"
		}, notRunning},
		"the list is refused": {func(p *post) { p.bad = off }, ListRefused},
		"another sign-in":     {func(p *post) { p.f.Azure.ClientID = p.f.Azure.TenantID }, RestartNeeded},
		"another alarm":       {func(p *post) { p.f.AlarmFile += "2" }, RestartNeeded},
		"the alarm refuses":   {func(p *post) { p.deny = true }, AlarmFailed},
		"no address yet":      {func(p *post) { _ = os.Remove(p.file) }, AlarmFailed},
	} {
		if runtime.GOOS == "windows" {
			t.Skip("the watch runs on macOS or Linux")
		}
		p := newPost(t)
		c.change(p)
		if ping := p.next(0); ping != (c.code == "") {
			t.Errorf("%s: ping %v\n%s", name, ping, p.out.String())
		}
		if tried := p.tries == 1; tried != (c.code == "" || name == "the alarm refuses") || p.tries > 1 {
			t.Errorf("%s: %d requests", name, p.tries)
		}
		if c.code != "" && strings.Count(p.out.String(), "code="+c.code+" ") != 1 {
			t.Errorf("%s: not said once: %s", name, p.out.String())
		}
		// The same again says nothing new.
		said := p.out.Len()
		p.next(0)
		if p.out.Len() != said {
			t.Errorf("%s: said again: %s", name, p.out.String()[said:])
		}
		if strings.Contains(p.out.String(), "secret-path") {
			t.Errorf("%s: the address is in the log", name)
		}
	}
}

// One that should be off is not even asked for.
func TestWatchLeavesAloneWhatShouldBeOff(t *testing.T) {
	p := newPost(t)
	p.look(context.Background(), p.f)
	if len(p.asked) != 1 || p.asked[0] != "build-1" {
		t.Fatalf("asked for %v", p.asked)
	}
}

func TestWatchComesBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the watch runs on macOS or Linux")
	}
	p := newPost(t)
	if !p.next(0) {
		t.Fatal(p.out.String())
	}
	p.power["build-1"] = "deallocated"
	if p.next(watchEvery) || p.next(watchEvery) {
		t.Fatal("a ping while a machine is off")
	}
	p.power["build-1"] = "running"
	if !p.next(watchEvery) || !strings.Contains(p.out.String(), `what="not_running ci/build-1"`) {
		t.Fatal(p.out.String())
	}
	// An alarm that failed is over when a request is taken, not before.
	p.deny = true
	p.next(watchEvery)
	p.power["build-1"], p.deny = "deallocated", false
	p.next(watchEvery)
	if strings.Contains(p.out.String(), "what=alarm_failed") {
		t.Fatalf("over without a request: %s", p.out.String())
	}
	p.power["build-1"] = "running"
	if !p.next(watchEvery) || !strings.Contains(p.out.String(), "what=alarm_failed") {
		t.Fatal(p.out.String())
	}
}

func TestWatchStartingIsShort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the watch runs on macOS or Linux")
	}
	p := newPost(t)
	step := func(power string, d time.Duration, want bool) {
		t.Helper()
		p.power["build-1"] = power
		if got := p.next(d); got != want {
			t.Errorf("%s after %v: ping %v", power, d, got)
		}
	}
	step("starting", 0, true)
	step("starting", maxStarting, true)
	step("starting", time.Minute, false)
	step("running", time.Minute, true)
	step("starting", time.Minute, true) // a new start
	// One that falls back again and again is not on.
	step("stopped", 6*time.Minute, false)
	step("starting", 5*time.Minute, false)
	// Nor does a failed read begin it again.
	p.fail["build-1"] = errors.New("fixture")
	step("starting", time.Minute, false)
	delete(p.fail, "build-1")
	step("starting", time.Minute, false)
	step("running", time.Minute, true)

	// The power that Azure said counts, also when the schedule was not read.
	p.fail["build-1"] = errors.New("fixture")
	step("starting", time.Minute, false)
	delete(p.fail, "build-1")
	step("starting", 11*time.Minute, false)
	p.fail["build-1"] = errors.New("fixture")
	step("running", time.Minute, false)
	delete(p.fail, "build-1")
	step("starting", time.Minute, true)
}

// A look that took too long, because Azure or the host slept, says nothing.
func TestWatchOldAnswers(t *testing.T) {
	for wait, want := range map[time.Duration]bool{lookTime: true, lookTime + time.Second: false} {
		p := newPost(t)
		see := p.see
		p.see = func(ctx context.Context, id string) (string, string, error) {
			if end, ok := ctx.Deadline(); !ok || time.Until(end) > lookTime {
				t.Error("a read without an end")
			}
			p.at = p.at.Add(wait)
			return see(ctx, id)
		}
		if got := p.next(0); got != want || !want && !strings.Contains(p.out.String(), notSeen) {
			t.Errorf("%v: ping %v %s", wait, got, p.out.String())
		}
	}
	// What SPEC.md and the guide say.
	if watchEvery != 2*time.Minute || lookTime != 45*time.Second || maxStarting != 10*time.Minute {
		t.Error("another pace than documented")
	}
}

// Azure is not asked for all of a long list in the same moment.
func TestWatchAsksInTurn(t *testing.T) {
	p := newPost(t)
	yes := true
	p.f.Machines = nil
	for i := range 3 * atOnce {
		p.f.Machines = append(p.f.Machines, WatchedVM{AzureID: testAzure + fmt.Sprint("x", i), ShouldRun: &yes})
	}
	var now, most, all atomic.Int32
	p.see = func(context.Context, string) (string, string, error) {
		n := now.Add(1)
		defer now.Add(-1)
		all.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		return "running", "1100", nil
	}
	if !p.next(0) || all.Load() != 3*atOnce || most.Load() > atOnce {
		t.Errorf("%d asked, %d at once: %s", all.Load(), most.Load(), p.out.String())
	}
}

// The same while the alarm is told.
func TestWatchStopsAtTheAlarm(t *testing.T) {
	p := newPost(t)
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	p.now = func() time.Time {
		if calls++; calls == 3 { // right before the request
			cancel()
		}
		return p.at
	}
	p.round(ctx)
	if p.out.Len() != 0 || p.pings != 0 {
		t.Fatalf("%d pings after %d looks at the clock: %s", p.pings, calls, p.out.String())
	}
}

// Told to stop in the middle of a look, it raises nothing.
func TestWatchStops(t *testing.T) {
	p := newPost(t)
	ctx, cancel := context.WithCancel(context.Background())
	p.see = func(context.Context, string) (string, string, error) { cancel(); return "", "", context.Canceled }
	p.round(ctx)
	if p.out.Len() != 0 || p.pings != 0 {
		t.Fatalf("%d %s", p.pings, p.out.String())
	}
}

type fakeReader struct {
	vm       azurepower.VM
	schedule azurepower.Schedule
	vmErr    error
	timeErr  error
}

func (f fakeReader) Read(context.Context, string) (azurepower.VM, error) { return f.vm, f.vmErr }
func (f fakeReader) Schedule(context.Context, string) (azurepower.Schedule, error) {
	return f.schedule, f.timeErr
}

func TestOnlooker(t *testing.T) {
	good := fakeReader{vm: azurepower.VM{Power: azurepower.Running}, schedule: azurepower.Schedule{Enabled: true, Clock: "1100"}}
	off, noVM, noTime := good, good, good
	off.schedule.Enabled = false
	noVM.vmErr, noTime.timeErr = errors.New("fixture"), errors.New("fixture")
	goneVM, goneTime := good, good
	goneTime.schedule = azurepower.Schedule{}
	goneVM.vmErr, goneTime.timeErr = &azurepower.Error{Code: azurepower.CodeNotFound}, &azurepower.Error{Code: azurepower.CodeNotFound}
	for name, c := range map[string]struct {
		from  fakeReader
		clock string
		fails bool
	}{"good": {good, "1100", false}, "turned off": {off, "", false}, "no VM": {noVM, "", true}, "no schedule read": {noTime, "", true},
		"no such VM": {goneVM, "", true}, "it has no schedule": {goneTime, "", false}} {
		power, clock, err := onlooker{c.from}.see(context.Background(), "x")
		if clock != c.clock || (err != nil) != c.fails || (power == cloudRunning) != (c.from.vmErr == nil) {
			t.Errorf("%s: %q %q %v", name, power, clock, err)
		}
	}
}

func TestWatchOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the watch runs on macOS or Linux")
	}
	p := newPost(t)
	var out bytes.Buffer
	if err := p.once(context.Background(), p.f, &out); err != nil || !strings.Contains(out.String(), "ci/build-1: running, 22h59m40s left\nci/build-2: should be off, not looked at\n") {
		t.Fatalf("%v %q", err, out.String())
	}
	p.power["build-1"] = "stopped"
	if err := p.once(context.Background(), p.f, &out); cliutil.Code(err) != cliutil.CheckFailed || !strings.Contains(out.String(), "(not_running)") {
		t.Fatalf("%v %q", err, out.String())
	}
	p.power["build-1"] = "running"
	if err := os.Remove(p.file); err != nil {
		t.Fatal(err)
	}
	if err := p.once(context.Background(), p.f, &out); cliutil.Code(err) != cliutil.CheckFailed || !strings.Contains(err.Error(), "outside alarm") {
		t.Fatal(err)
	}
	if p.pings != 0 {
		t.Fatalf("%d pings", p.pings)
	}
}

func TestWatchCommand(t *testing.T) {
	run := func(args ...string) int {
		return cliutil.Code(Main(append([]string{"watch"}, args...), &bytes.Buffer{}, &bytes.Buffer{}))
	}
	if runtime.GOOS == "windows" {
		if code := run(); code != cliutil.Usage {
			t.Fatal(code)
		}
		return
	}
	oldPath, oldCheck := watchPath, checkPath
	t.Cleanup(func() { watchPath, checkPath = oldPath, oldCheck })
	watchPath = filepath.Join(t.TempDir(), "watch.json")
	checkPath = func(string) error { return nil }
	if code := run("--once"); code != cliutil.NotConfigured {
		t.Errorf("no list: %d", code)
	}
	if code := run("--once", "more"); code != cliutil.Usage {
		t.Errorf("an argument: %d", code)
	}
	if err := os.WriteFile(watchPath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run("--once"); code != cliutil.CheckFailed {
		t.Errorf("a list that is not valid: %d", code)
	}
	if err := os.WriteFile(watchPath, []byte(strings.ReplaceAll(goodWatch, "/var/lib/agentsmith-watch", t.TempDir())), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run("--once"); code != cliutil.NotConfigured {
		t.Errorf("no certificate: %d", code)
	}
}
