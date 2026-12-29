package keeper

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestCalls is the whole list of what GitHub can be asked. A new entry is a
// decision, not a refactoring: change both lists together.
func TestCalls(t *testing.T) {
	want := map[op]call{
		opToken:  {"POST", "/app/installations/%d/access_tokens"},
		opList:   {"GET", "/orgs/%s/actions/runners"},
		opRead:   {"GET", "/orgs/%s/actions/runners/%d"},
		opLabels: {"PUT", "/orgs/%s/actions/runners/%d/labels"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// Requests are built in five places: GitHub, the vault, the dashboard, Azure, the alarm.
func TestSourceSendsOnlyTheCalls(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	built := map[string]int{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range file.Imports {
			if p := imp.Path.Value; strings.Contains(p, "internal/github") || strings.Contains(p, "internal/store") || strings.Contains(p, "internal/server") || p == `"os/exec"` {
				t.Errorf("%s imports %s", name, p)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			x, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch x.Sel.Name {
			case "NewRequest", "NewRequestWithContext":
				built[name]++
			case "MethodDelete", "MethodPatch", "Get", "Post", "PostForm", "Head":
				if id, ok := x.X.(*ast.Ident); ok && id.Name == "http" {
					t.Errorf("%s: http.%s", name, x.Sel.Name)
				}
			}
			return true
		})
	}
	if want := map[string]int{"github.go": 1, "vault.go": 1, "server.go": 1, "shutdown.go": 1, "alarm.go": 1}; !reflect.DeepEqual(built, want) {
		t.Fatalf("requests are built in %v, want %v", built, want)
	}
}

func TestHoldAndRelease(t *testing.T) {
	w := newWorld(t, true)
	m := w.f.Machines[0]
	if !w.round() || len(w.puts()) != 0 {
		t.Fatalf("without a hold: %v", w.puts())
	}
	w.setHolds(holdOf(m, 1, PhaseHold))
	if !w.round() {
		t.Fatal(w.log.String())
	}
	for _, id := range []int64{11, 12} {
		if got := w.labels(id); !reflect.DeepEqual(got, []string{"stop-hold"}) {
			t.Fatalf("runner %d has %v", id, got)
		}
	}
	w.setHolds(holdOf(m, 1, PhaseStopSent))
	w.advance(time.Hour)
	if !w.round() || len(w.puts()) != 2 {
		t.Fatalf("stop sent: %v", w.puts())
	}
	w.setHolds(holdOf(m, 1, PhaseRelease))
	if !w.round() {
		t.Fatal(w.log.String())
	}
	for i, id := range []int64{11, 12} {
		if got := w.labels(id); !sameLabels(got, m.Runners[i].Labels) {
			t.Fatalf("runner %d has %v", id, got)
		}
	}
	w.round()
	if n := len(w.puts()); n != 4 {
		t.Fatalf("%d writes, want 4", n)
	}
	if got := w.labels(21); !sameLabels(got, []string{"linux", "x64"}) {
		t.Fatalf("another machine was changed: %v", got)
	}
}

// Whatever a request fails with, the next round looks first and goes on.
func TestFailuresAreLookedAtBeforeTheNextTry(t *testing.T) {
	const put, read, list = "PUT /orgs/acme/actions/runners/11/labels", "GET /orgs/acme/actions/runners/11", "GET /orgs/acme/actions/runners"
	for name, c := range map[string]struct {
		fail   map[string]int
		lose   map[string]bool
		writes int // of the first round that reached GitHub
		total  int // when all is well again
	}{
		"write refused":   {map[string]int{put: 422}, nil, 1, 3},
		"write broke":     {map[string]int{put: 502}, nil, 1, 3},
		"write 401":       {map[string]int{put: 401}, nil, 1, 3},
		"answer lost":     {nil, map[string]bool{put: true}, 1, 2}, // it was done: only the other runner is left
		"read by id":      {map[string]int{read: 500}, nil, 0, 2},
		"list":            {map[string]int{list: 500}, nil, 0, 2},
		"list cut off":    {nil, map[string]bool{list: true}, 0, 2},
		"no installation": {map[string]int{"POST /app/installations/456/access_tokens": 404}, nil, 0, 2},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
			for k, v := range c.fail {
				w.fail[k] = v
			}
			for k, v := range c.lose {
				w.lose[k] = v
			}
			if w.round() || len(w.puts()) != c.writes {
				t.Fatalf("called good, or %v", w.puts())
			}
			w.mu.Lock()
			w.fail, w.lose = map[string]int{}, map[string]bool{}
			w.mu.Unlock()
			w.advance(15 * time.Second)
			if !w.round() || len(w.puts()) != c.total {
				t.Fatalf("after it: %v\n%s", w.puts(), w.log.String())
			}
			if a, b := w.labels(11), w.labels(12); !sameLabels(a, []string{"stop-hold"}) || !sameLabels(b, a) {
				t.Fatalf("%v %v", a, b)
			}
		})
	}
}

// Between the list and the write a runner can change. The last read decides.
func TestTheLastReadDecides(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*world)
		phase  string
		code   string
	}{
		"another name":        {func(w *world) { w.runners[0].Name = "build-9-a" }, PhaseHold, RosterDiffers},
		"another name, held":  {func(w *world) { w.runners[0].Name = "build-9-a" }, PhaseRelease, RosterDiffers},
		"an operator's label": {func(w *world) { w.runners[0] = relabel(w.runners[0], []string{"my-hold"}) }, PhaseHold, LabelsChanged},
		"operator, held":      {func(w *world) { w.runners[0] = relabel(w.runners[0], []string{"my-hold"}) }, PhaseRelease, LabelsChanged},
		"gone":                {func(w *world) { w.runners = w.runners[1:] }, PhaseHold, WriteFailed},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			m := w.f.Machines[0]
			if c.phase == PhaseRelease {
				w.put(11, "stop-hold")
				w.put(12, "stop-hold")
			}
			w.setHolds(holdOf(m, 1, c.phase))
			w.before = func(what string) {
				if what == "GET /orgs/acme/actions/runners/11" {
					w.mu.Lock()
					defer w.mu.Unlock()
					c.change(w)
				}
			}
			if w.round() || !slices.Contains(w.k.said, Report{"m1", c.code}) {
				t.Fatalf("reports %v", w.k.said)
			}
			// The hold ends at the first doubt; the way back goes on with the rest.
			want := []string(nil)
			if c.phase == PhaseRelease {
				want = []string{"PUT /orgs/acme/actions/runners/12/labels"}
			}
			if got := w.puts(); !reflect.DeepEqual(got, want) {
				t.Fatalf("wrote %v, want %v", got, want)
			}
		})
	}
}

func TestDefaultLabelsAreNotHeld(t *testing.T) {
	w := newWorld(t, true)
	w.runners[0].Labels[0].Type = "read-only"
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	w.round()
	if len(w.puts()) != 0 || !slices.Contains(w.k.said, Report{"m1", DefaultLabel}) {
		t.Fatalf("%v %v", w.puts(), w.k.said)
	}
}

// The label that can't be taken off turned up after the list was read.
func TestDefaultLabelInTheLastRead(t *testing.T) {
	w := newWorld(t, true)
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	w.before = func(what string) {
		if what == "GET /orgs/acme/actions/runners/11" {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.runners[0].Labels[0].Type = "read-only"
		}
	}
	if w.round() || len(w.puts()) != 0 || !slices.Contains(w.k.said, Report{"m1", DefaultLabel}) {
		t.Fatalf("%v %v", w.puts(), w.k.said)
	}
}

// Success with other labels than those asked for is no success.
func TestAnswerWithOtherLabels(t *testing.T) {
	w := newWorld(t, true)
	w.deaf = true
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	if w.round() || len(w.puts()) != 1 || !slices.Contains(w.k.said, Report{"m1", WriteFailed}) {
		t.Fatalf("%v %v", w.puts(), w.k.said)
	}
}

// A held runner of no listed machine takes the place of max_held.
func TestHeldElsewhereCounts(t *testing.T) {
	w := newWorld(t, true)
	w.put(900, "stop-hold")
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	w.round()
	if len(w.puts()) != 0 || !slices.Contains(w.k.said, Report{"m1", HeldEnough}) || !slices.Contains(w.k.said, Report{"", StillHeld}) {
		t.Fatalf("%v %v", w.puts(), w.k.said)
	}
}

// Our runners are on the second page.
func TestEveryPageIsRead(t *testing.T) {
	w := newWorld(t, true)
	var more []ghRunner
	for i := range int64(100) {
		more = append(more, gh(Runner{GitHubID: 1000 + i, Name: "other", Labels: []string{"linux"}}))
	}
	w.runners = append(more, w.runners...)
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	if !w.round() || len(w.puts()) != 2 {
		t.Fatalf("%v %v", w.puts(), w.k.said)
	}
}

func TestSilentServer(t *testing.T) {
	w := newWorld(t, true)
	m := w.f.Machines[0]
	w.setHolds(holdOf(m, 1, PhaseHold))
	w.round()
	w.mu.Lock()
	w.holds, w.power[m.AzureID] = nil, "running"
	w.mu.Unlock()
	for range 80 { // 20 minutes
		w.advance(15 * time.Second)
		if w.round() {
			t.Fatal("a round without the server is no good round")
		}
		if n := len(w.puts()); n != 2 {
			t.Fatalf("too early: %d writes at %s", n, w.clock().Sub(t0))
		}
	}
	w.advance(15 * time.Second)
	w.round()
	if got := w.labels(11); len(w.puts()) != 4 || !sameLabels(got, m.Runners[0].Labels) {
		t.Fatalf("after 20 minutes: %v, %d writes", got, len(w.puts()))
	}
}

// A server that answers something else is there and may be stopping a machine:
// its machines stay held however long it takes, and the wait begins after it.
func TestServerInAnotherFormIsNotSilent(t *testing.T) {
	at := t0.Format(time.RFC3339)
	for name, answer := range map[string]any{
		"an id that is a number": map[string]any{"as_of": at, "complete": true, "hold_label": "stop-hold", "holds": []any{map[string]any{"id": 1}}},
		"no holds":               map[string]any{"as_of": at, "complete": true, "hold_label": "stop-hold"},
		"a list":                 []any{},
	} {
		w := newWorld(t, true)
		m := w.f.Machines[0]
		w.setHolds(holdOf(m, 1, PhaseHold))
		w.round()
		w.mu.Lock()
		w.holds, w.power[m.AzureID] = nil, "running"
		w.mu.Unlock()
		for range 70 {
			w.advance(15 * time.Second)
			w.round()
		}
		silent := w.holds
		w.holds = answer
		for range 30 {
			w.advance(15 * time.Second)
			if w.round() || !slices.Contains(w.k.said, Report{"", BadAnswer}) {
				t.Fatalf("%s: %v", name, w.k.said)
			}
		}
		w.holds = silent
		for range 80 {
			w.advance(15 * time.Second)
			w.round()
		}
		if n := len(w.puts()); n != 2 {
			t.Fatalf("%s: %d writes, want only the 2 of the hold", name, n)
		}
	}
}

func TestWatchOnlyWritesNothing(t *testing.T) {
	w := newWorld(t, false) // the fake checks that the token may only read
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	w.round()
	if len(w.puts()) != 0 || strings.Count(w.log.String(), "would set labels") != 2 {
		t.Fatalf("%v\n%s", w.puts(), w.log.String())
	}
}

func TestAnotherRightIsRefused(t *testing.T) {
	for act, granted := range map[bool]string{true: "read", false: "write"} {
		w := newWorld(t, act)
		w.granted = granted
		if w.round() || len(w.asked) != 1 {
			t.Fatalf("went on with the right %q: %v", granted, w.asked)
		}
	}
}

func TestPauseOfGitHubIsKept(t *testing.T) {
	w := newWorld(t, true)
	w.fail["GET /orgs/acme/actions/runners"] = http.StatusTooManyRequests
	w.round()
	n := len(w.asked)
	w.fail = map[string]int{}
	w.advance(15 * time.Second)
	if w.round() || len(w.asked) != n {
		t.Fatal("asked again during the pause")
	}
	w.advance(time.Minute)
	if !w.round() {
		t.Fatal("not taken up again")
	}
}

func TestChangedListWhileRunning(t *testing.T) {
	w := newWorld(t, true)
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	good := w.f
	for name, c := range map[string]struct {
		load func() (File, error)
		code string
	}{
		"gone":          {func() (File, error) { return File{}, os.ErrNotExist }, ListRefused},
		"refused":       {func() (File, error) { return File{}, errors.New("writable by group") }, ListRefused},
		"switched off":  {func() (File, error) { f := good; f.Act = false; return f, nil }, RestartNeeded},
		"other sign-in": {func() (File, error) { f := good; f.GitHub.InstallationID++; return f, nil }, RestartNeeded},
	} {
		w.k.load = c.load
		if w.round() || len(w.asked) != 0 || !reflect.DeepEqual(w.k.said, []Report{{"", c.code}}) {
			t.Fatalf("%s: %v %v", name, w.asked, w.k.said)
		}
	}
	// A machine taken out while it is held.
	w.k.load = func() (File, error) { return good, nil }
	w.round()
	short := good
	short.Machines = good.Machines[1:]
	w.k.load = func() (File, error) { return short, nil }
	w.round()
	if !slices.Contains(w.k.said, Report{"", StillHeld}) || !slices.Contains(w.k.said, Report{"m1", NotListed}) {
		t.Fatalf("%v", w.k.said)
	}
	w.k.first = short
	if problems, err := w.k.online(t.Context()); err != nil || len(problems) != 3 {
		t.Fatalf("check: %v %v", problems, err)
	}
}

func TestOnlineCheck(t *testing.T) {
	w := newWorld(t, false)
	if problems, err := w.k.online(t.Context()); err != nil || len(problems) != 0 {
		t.Fatalf("%v %v", problems, err)
	}
	w.runners[0].Labels[0].Type = "read-only"
	w.put(21, "my-hold")
	if problems, err := w.k.online(t.Context()); err != nil || len(problems) != 2 {
		t.Fatalf("%v %v", problems, err)
	}
	w.holds = nil
	if _, err := w.k.online(t.Context()); err == nil {
		t.Fatal("no answer, no problem")
	}
	if len(w.puts()) != 0 {
		t.Fatal("the check wrote")
	}
}

// Failing answers quote the token, and nothing of it reaches a log or an error.
func TestNoSecretInTheLog(t *testing.T) {
	for _, fail := range []string{"GET /orgs/acme/actions/runners", "GET /orgs/acme/actions/runners/11", "PUT /orgs/acme/actions/runners/11/labels", "POST /app/installations/456/access_tokens"} {
		w := newWorld(t, true)
		w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
		w.fail[fail] = 403
		w.round()
		w.holds = nil
		w.round()
		log := w.log.String()
		for _, secret := range []string{fakeToken, fakeVault, fakeAzure, fakeDashboard, "Bearer", "eyJ"} {
			if strings.Contains(log, secret) {
				t.Errorf("%s: the log has %q:\n%s", fail, secret, log)
			}
		}
		if log == "" {
			t.Errorf("%s: nothing was logged", fail)
		}
	}
}

func TestLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the keeper does not run there")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := lock(dir); err == nil {
		t.Fatal("a folder others can read")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	first, err := lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock(dir); err == nil {
		t.Fatal("two keepers at once")
	}
	first.Close()
	again, err := lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}
