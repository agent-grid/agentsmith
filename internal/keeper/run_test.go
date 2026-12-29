package keeper

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	built, sent := map[string]int{}, map[string]int{}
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
			case "Do":
				sent[name]++
			case "MethodDelete", "MethodPatch", "Post", "PostForm", "Head", "RoundTrip", "DefaultClient":
				t.Errorf("%s: .%s", name, x.Sel.Name)
			case "Get": // of a header, not of a client
				if id, ok := x.X.(*ast.Ident); !ok || id.Name != "header" {
					t.Errorf("%s: .Get", name)
				}
			}
			return true
		})
	}
	if want := map[string]int{"github.go": 1, "vault.go": 1, "server.go": 1, "shutdown.go": 1, "alarm.go": 1}; !reflect.DeepEqual(built, want) {
		t.Fatalf("requests are built in %v, want %v", built, want)
	}
	if want := map[string]int{"vault.go": 1}; !reflect.DeepEqual(sent, want) {
		t.Fatalf("requests are sent in %v, want %v", sent, want)
	}
}

func TestHoldAndRelease(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	w := newWorld(t, true)
	w.deaf = true
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	if w.round() || len(w.puts()) != 1 || !slices.Contains(w.k.said, Report{"m1", WriteFailed}) {
		t.Fatalf("%v %v", w.puts(), w.k.said)
	}
}

// A held runner of no listed machine takes the place of max_held.
func TestHeldElsewhereCounts(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
		for range 35 {
			w.advance(30 * time.Second)
			w.round()
		}
		silent := w.holds
		w.holds = answer
		for range 15 {
			w.advance(30 * time.Second)
			if w.round() || !slices.Contains(w.k.said, Report{"", BadAnswer}) {
				t.Fatalf("%s: %v", name, w.k.said)
			}
		}
		w.holds = silent
		for range 40 {
			w.advance(30 * time.Second)
			w.round()
		}
		if n := len(w.puts()); n != 2 {
			t.Fatalf("%s: %d writes, want only the 2 of the hold", name, n)
		}
	}
}

func TestWatchOnlyWritesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false) // the fake checks that the token may only read
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	w.round()
	if len(w.puts()) != 0 || strings.Count(w.log.String(), "would set labels") != 2 {
		t.Fatalf("%v\n%s", w.puts(), w.log.String())
	}
}

func TestAnotherRightIsRefused(t *testing.T) {
	t.Parallel()
	for act, granted := range map[bool]string{true: "read", false: "write"} {
		w := newWorld(t, act)
		w.granted = granted
		if w.round() || len(w.asked) != 1 {
			t.Fatalf("went on with the right %q: %v", granted, w.asked)
		}
	}
}

func TestPauseOfGitHubIsKept(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	if !slices.Contains(w.k.said, Report{"", StillHeld}) || !slices.Contains(w.k.said, Report{"", NotListed}) {
		t.Fatalf("%v", w.k.said)
	}
	w.k.first = short
	if seen, err := w.online(); err != nil || len(seen.problems) != 3 {
		t.Fatalf("check: %v %v", seen.problems, err)
	}
}

func TestOnlineCheck(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	if seen, err := w.online(); err != nil || len(seen.problems) != 0 {
		t.Fatalf("%v %v", seen.problems, err)
	}
	w.runners[0].Labels[0].Type = "read-only"
	w.put(21, "my-hold")
	if seen, err := w.online(); err != nil || len(seen.problems) != 2 {
		t.Fatalf("%v %v", seen.problems, err)
	}
	w.holds = nil
	if _, err := w.online(); err == nil {
		t.Fatal("no answer, no problem")
	}
	if len(w.puts()) != 0 {
		t.Fatal("the check wrote")
	}
}

// Failing answers quote the token, and nothing of it reaches a log or an error.
func TestNoSecretInTheLog(t *testing.T) {
	t.Parallel()
	for _, fail := range []string{"GET /orgs/acme/actions/runners", "GET /orgs/acme/actions/runners/11", "PUT /orgs/acme/actions/runners/11/labels", "POST /app/installations/456/access_tokens", "POST /keys",
		"GET " + schedulePath(testFile(t).Machines[0]), "PUT " + schedulePath(testFile(t).Machines[0])} {
		w := newWorld(t, true)
		w.setClock(w.f.Machines[0], "0400")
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
	list := filepath.Join(t.TempDir(), "keeper.json")
	first, err := lock(list)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock(list); err == nil {
		t.Fatal("two keepers at once")
	}
	first.Close()
	again, err := lock(list)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}

const get11, put11 = "GET /orgs/acme/actions/runners/11", "PUT /orgs/acme/actions/runners/11/labels"

// Whatever takes the ground from a write while its runner is read stops it.
func TestNoWriteOnOldGround(t *testing.T) {
	t.Parallel()
	const s = time.Second
	for name, c := range map[string]struct {
		phase  string
		since  time.Duration // how long ago the hold was asked for
		aged   time.Duration // of the answer
		during func(*world)
		writes bool
	}{
		"in time":              {PhaseHold, 870 * s, 30 * s, func(w *world) { w.now = w.now.Add(29 * s) }, true},
		"the answer is old":    {PhaseHold, 60 * s, 30 * s, func(w *world) { w.now = w.now.Add(31 * s) }, false},
		"the same, back":       {PhaseRelease, 60 * s, 30 * s, func(w *world) { w.now = w.now.Add(31 * s) }, false},
		"the hold is old":      {PhaseHold, 890 * s, 0, func(w *world) { w.now = w.now.Add(11 * s) }, false},
		"back has no such end": {PhaseRelease, 890 * s, 0, func(w *world) { w.now = w.now.Add(11 * s) }, true},
		"switched off":         {PhaseRelease, 0, 0, func(w *world) { w.f.Act = false }, false},
		"another limit":        {PhaseHold, 0, 0, func(w *world) { w.f.MaxHeld++ }, false},
		"machine taken out":    {PhaseHold, 0, 0, func(w *world) { w.f.Machines = w.f.Machines[1:] }, false},
		"list gone":            {PhaseHold, 0, 0, func(w *world) { w.loadErr = os.ErrNotExist }, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			if c.phase == PhaseRelease {
				w.put(11, "stop-hold")
				w.put(12, "stop-hold")
			}
			h := holdOf(w.f.Machines[0], 1, c.phase)
			h.Since = w.now.Add(-c.since)
			w.setHolds(h)
			w.holds.(*Holds).AsOf = w.now.Add(-c.aged)
			w.before = func(what string) {
				if what == get11 {
					w.mu.Lock()
					defer w.mu.Unlock()
					c.during(w)
				}
			}
			w.round()
			if wrote := slices.Contains(w.puts(), put11); wrote != c.writes || !wrote && !slices.Contains(w.k.said, Report{"m1", WriteFailed}) && !slices.Contains(w.k.said, Report{"", ListRefused}) {
				t.Fatalf("%v %v", w.puts(), w.k.said)
			}
		})
	}
}

// The token is due for renewal while the runner is read: signing in between
// would make that read old.
func TestNoSignInBetweenReadAndWrite(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.life = time.Minute
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	w.before = func(what string) {
		if what == get11 {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.now = w.now.Add(35 * time.Second)
		}
	}
	w.round()
	if i := slices.Index(w.asked, get11); i < 0 || len(w.asked) < i+2 || w.asked[i+1] != put11 {
		t.Fatalf("%v", w.asked)
	}
}

func TestEachRequestGoesOutOnce(t *testing.T) {
	var mu sync.Mutex
	from := map[string]bool{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		from[r.RemoteAddr] = r.ProtoMajor == 1
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	client := newHTTP(requestTimeout)
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	for range 2 {
		req, err := http.NewRequest(http.MethodPut, srv.URL, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if status, _, _, err := fetch(client, req); err != nil || status != http.StatusOK {
			t.Fatal(status, err)
		}
	}
	if len(from) != 2 || slices.Contains(slices.Collect(maps.Values(from)), false) {
		t.Fatalf("connections %v: want two of HTTP/1", from)
	}
}

func TestNoProxyWithoutTLS(t *testing.T) {
	old := envProxy
	t.Cleanup(func() { envProxy = old })
	envProxy = func(*http.Request) (*url.URL, error) { return url.Parse("http://proxy.example.com") }
	for address, want := range map[string]bool{"http://ci.example.com/mcp": false, "https://ci.example.com/mcp": true} {
		req, err := http.NewRequest(http.MethodPost, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := newHTTP(requestTimeout).Transport.(*http.Transport).Proxy(req); err != nil || (got != nil) != want {
			t.Errorf("%s: proxy %v, %v", address, got, err)
		}
	}
}

// A machine that waits alone and a cloud that never answers for it: the others
// still go back, by the server's word and by their own wait.
func TestSlowCloudKeepsNobodyWaiting(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.k.limits.cloud = 10 * time.Millisecond
	w.f.MaxHeld, w.k.first.MaxHeld = 2, 2
	m1, m2 := w.f.Machines[0], w.f.Machines[1]
	w.put(11, "stop-hold")
	w.put(12, "stop-hold")
	w.put(21, "stop-hold")
	w.slow[m1.AzureID], w.power[m2.AzureID] = true, "running"
	for range 42 {
		w.round()
		w.advance(30 * time.Second)
	}
	if got := w.puts(); !reflect.DeepEqual(got, []string{"PUT /orgs/acme/actions/runners/21/labels"}) {
		t.Fatalf("alone: %v", got)
	}
	w.put(21, "stop-hold")
	w.setHolds(holdOf(m2, 1, PhaseRelease))
	w.round()
	if got := w.puts(); len(got) != 2 {
		t.Fatalf("release: %v", got)
	}
}

// Runners that are slow in each round come first in the file. The rest is
// written all the same.
func TestSlowRunnersKeepNobodyWaiting(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.k.limits.round, w.k.limits.write = 1000*time.Millisecond, 900*time.Millisecond
	w.f.MaxHeld = 2
	w.k.first = w.f
	m1, m2 := w.f.Machines[0], w.f.Machines[1]
	for _, id := range []int64{11, 12, 21} {
		w.put(id, "stop-hold")
	}
	w.slow[get11], w.slow["GET /orgs/acme/actions/runners/12"] = true, true
	w.setHolds(holdOf(m1, 1, PhaseRelease), holdOf(m2, 2, PhaseRelease))
	for range 3 { // each of the two slow ones takes a round
		if w.round() {
			t.Fatal("called good")
		}
		w.advance(15 * time.Second)
	}
	if got := w.labels(21); !sameLabels(got, m2.Runners[0].Labels) {
		t.Fatalf("never its turn: %v", w.asked)
	}
}

// A runner that got only the short rest of a round keeps its turn, and the first
// of a round loses it even when it did not get all of its time.
func TestShortRestOfARoundIsNoTurn(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	for name, round := range map[string]time.Duration{"a short rest": 800 * ms, "none": 600 * ms} {
		w := newWorld(t, true)
		w.k.limits.round, w.k.limits.write = round, 600*ms
		w.put(11, "stop-hold")
		w.put(21, "stop-hold")
		w.slow[get11] = true
		w.before = func(what string) {
			if what == "GET /orgs/acme/actions/runners/21" {
				time.Sleep(300 * ms) // more than the rest, less than its own time
			}
		}
		w.setHolds(holdOf(w.f.Machines[0], 1, PhaseRelease), holdOf(w.f.Machines[1], 2, PhaseRelease))
		for range 4 {
			w.round()
			w.advance(15 * time.Second)
		}
		if got := w.labels(21); sameLabels(got, []string{"stop-hold"}) {
			t.Errorf("%s: never its turn: %v", name, w.asked)
		}
	}
}

// One slow runner leaves time for the others in the same round.
func TestOneSlowRunner(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.k.limits.round, w.k.limits.write = 10*time.Second, time.Second
	w.put(11, "stop-hold")
	w.put(12, "stop-hold")
	w.slow[get11] = true
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseRelease))
	w.round()
	if got := w.puts(); !reflect.DeepEqual(got, []string{"PUT /orgs/acme/actions/runners/12/labels"}) {
		t.Fatalf("%v", got)
	}
}

// The way back comes before a new hold.
func TestReleaseBeforeHold(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.f.MaxHeld = 2
	w.k.first = w.f
	w.put(21, "stop-hold")
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold), holdOf(w.f.Machines[1], 2, PhaseRelease))
	w.round()
	if got := w.puts(); len(got) != 3 || got[0] != "PUT /orgs/acme/actions/runners/21/labels" {
		t.Fatalf("%v", got)
	}
}

// A time in which nobody looked proves nothing: every wait begins again.
func TestGapBeginsTheWaitAgain(t *testing.T) {
	t.Parallel()
	for name, gap := range map[string]func(*world){
		"no round": func(w *world) { w.advance(21 * time.Minute) },
		"list refused": func(w *world) {
			w.loadErr = errors.New("writable by group")
			for range 42 {
				w.advance(30 * time.Second)
				w.round()
			}
			w.loadErr = nil
		},
		"switched off": func(w *world) {
			w.f.Act = false
			w.advance(30 * time.Second)
			w.round()
			w.f.Act = true
			for range 25 {
				w.advance(30 * time.Second)
				w.round()
			}
		},
	} {
		w := newWorld(t, true)
		w.put(11, "stop-hold")
		w.put(12, "stop-hold")
		w.power[w.f.Machines[0].AzureID] = "running"
		for range 20 {
			w.round()
			w.advance(30 * time.Second)
		}
		gap(w)
		for range 5 {
			w.round()
			w.advance(30 * time.Second)
		}
		if got := w.puts(); len(got) != 0 {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// Only an error that the dashboard names is silence. An answer that says
// anything else than expected may say that a machine is being stopped.
func TestAnswersOfTheDashboard(t *testing.T) {
	t.Parallel()
	const holds = `{"as_of":"2026-12-28T12:00:00Z","complete":true,"hold_label":"stop-hold","holds":[]}`
	whole := func(id, result string) string { return `{"jsonrpc":"2.0","id":` + id + `,"result":` + result + `}` }
	content := func(s string) string {
		return whole("1", `{"content":[{"type":"text","text":"x"}],"structuredContent":`+s+`}`)
	}
	for name, c := range map[string]struct {
		raw         string
		good, unfit bool
	}{
		"good":              {content(holds), true, false},
		"a new field":       {content(`{"x-new":1,` + holds[1:]), true, false},
		"tool error":        {whole("1", `{"isError":true,"content":[]}`), false, false},
		"rpc error":         {`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"x"}}`, false, false},
		"rpc error, no id":  {`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"x"}}`, false, false},
		"error of another":  {`{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"x"}}`, false, true},
		"error and result":  {`{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"x"},"result":{"structuredContent":` + holds + `}}`, false, true},
		"error, null":       {`{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"x"},"result":null}`, false, true},
		"null and result":   {`{"jsonrpc":"2.0","id":1,"error":null,"result":{"structuredContent":` + holds + `}}`, false, true},
		"error without id":  {`{"jsonrpc":"2.0","error":{"code":1,"message":"x"}}`, false, true},
		"error, no message": {`{"jsonrpc":"2.0","id":1,"error":{"code":1}}`, false, true},
		"message is number": {`{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":2}}`, false, true},
		"code in capitals":  {`{"jsonrpc":"2.0","id":1,"error":{"CODE":1,"message":"x"}}`, false, true},
		"a request, too":    {strings.Replace(content(holds), `"id":1`, `"id":1,"method":"x"`, 1), false, true},
		"error with holds":  {whole("1", `{"isError":true,"content":[],"structuredContent":`+holds+`}`), false, true},
		"error, null holds": {whole("1", `{"isError":true,"content":[],"structuredContent":null}`), false, true},
		"isError is null":   {whole("1", `{"isError":null,"structuredContent":`+holds+`}`), false, true},
		"error of no code":  {`{"jsonrpc":"2.0","id":1,"error":{"message":"x"}}`, false, true},
		"error of no form":  {`{"jsonrpc":"2.0","id":1,"error":"x"}`, false, true},
		"no JSON":           {`<html>`, false, true},
		"nothing in it":     {`{}`, false, true},
		"id as text":        {whole(`"1"`, `{"structuredContent":`+holds+`}`), false, true},
		"another id":        {whole(`2`, `{"structuredContent":`+holds+`}`), false, true},
		"no id":             {`{"jsonrpc":"2.0","result":{"structuredContent":` + holds + `}}`, false, true},
		"another version":   {strings.Replace(content(holds), "2.0", "1.0", 1), false, true},
		"isError as text":   {whole("1", `{"isError":"false","structuredContent":`+holds+`}`), false, true},
		"no content":        {whole("1", `{}`), false, true},
		"result of no form": {whole("1", `[]`), false, true},
		"no as_of":          {content(strings.Replace(holds, "as_of", "at", 1)), false, true},
		"complete is null":  {content(strings.Replace(holds, "true", "null", 1)), false, true},
		"holds is null":     {content(strings.Replace(holds, "[]", "null", 1)), false, true},
		"no hold label":     {content(strings.Replace(holds, "hold_label", "label", 1)), false, true},
		"phase twice":       {content(strings.Replace(holds, "[]", `[{"id":"1","phase":"stop_sent","phase":"release"}]`, 1)), false, true},
		"phase in capitals": {content(strings.Replace(holds, "[]", `[{"id":"1","phase":"stop_sent","Phase":"release"}]`, 1)), false, true},
		"only in capitals":  {content(strings.Replace(holds, "[]", `[{"id":"1","PHASE":"release"}]`, 1)), false, true},
		"very deep":         {strings.Repeat("[", 1<<20), false, true},
	} {
		w := newWorld(t, true)
		w.raw = c.raw
		got, err := w.k.holds(t.Context())
		if (got != nil) != c.good || (err == nil) != c.good || errors.Is(err, errUnfit) != c.unfit {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

func TestMoreRightsAreRefused(t *testing.T) {
	t.Parallel()
	for _, act := range []bool{true, false} {
		for name, right := range map[string]string{"contents": "write", "administration": "read", "metadata": "write"} {
			w := newWorld(t, act)
			w.more = map[string]string{name: right}
			if w.round() || len(w.asked) != 1 {
				t.Errorf("went on with %s %s: %v", name, right, w.asked)
			}
		}
	}
}

// With `act` on in the list, too, --watch-only signs in to read only.
func TestWatchOnlyWithActOn(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	w.f.Act = true
	w.k.first = w.f
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	if !w.round() || len(w.puts()) != 0 || !strings.Contains(w.log.String(), "would set labels") {
		t.Fatalf("%v\n%s", w.puts(), w.log.String())
	}
}

// Only a label known to be a custom one can be taken off.
func TestUnknownLabelTypeIsNotHeld(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"", "read-only", "new"} {
		w := newWorld(t, true)
		w.runners[0].Labels[0].Type = kind
		w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
		w.round()
		if len(w.puts()) != 0 || !slices.Contains(w.k.said, Report{"m1", DefaultLabel}) {
			t.Errorf("%q: %v %v", kind, w.puts(), w.k.said)
		}
	}
}

// How long GitHub is left alone after a limit.
func TestLengthOfThePause(t *testing.T) {
	t.Parallel()
	const list = "GET /orgs/acme/actions/runners"
	reset := strconv.FormatInt(t0.Add(90*time.Second).Unix(), 10)
	for name, c := range map[string]struct {
		status int
		header map[string]string
		want   time.Duration
	}{
		"no word":          {403, nil, time.Minute},
		"retry":            {403, map[string]string{"Retry-After": "120"}, 2 * time.Minute},
		"a short retry":    {429, map[string]string{"Retry-After": "5"}, time.Minute},
		"reset":            {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, 90 * time.Second},
		"the later one":    {429, map[string]string{"Retry-After": "10", "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, 90 * time.Second},
		"retry at a time":  {403, map[string]string{"Retry-After": t0.Add(10 * time.Minute).UTC().Format(http.TimeFormat)}, 10 * time.Minute},
		"quota is left":    {403, map[string]string{"X-RateLimit-Remaining": "7", "X-RateLimit-Reset": reset}, time.Minute},
		"no usable reset":  {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "x"}, time.Minute},
		"over an hour":     {429, map[string]string{"Retry-After": "7200"}, 2 * time.Hour},
		"out of all sense": {429, map[string]string{"Retry-After": "9000000000000"}, 24 * time.Hour},
	} {
		for _, cut := range []bool{false, true} {
			w := newWorld(t, true)
			w.fail[list], w.header, w.cut = c.status, c.header, cut
			w.round()
			if got := w.k.gh.waitFor.Sub(t0); got != c.want {
				t.Errorf("%s, cut off %t: %s, want %s", name, cut, got, c.want)
			}
		}
	}
	// Again and again: twice as long each time, until it works.
	w := newWorld(t, true)
	w.fail[list] = 403
	for _, want := range []time.Duration{1, 2, 4, 8, 15, 15} {
		w.round()
		if got := w.k.gh.waitFor.Sub(w.clock()); got != want*time.Minute {
			t.Fatalf("%s, want %d minutes", got, want)
		}
		w.advance(want * time.Minute)
	}
	w.fail = map[string]int{}
	w.round()
	w.fail[list] = 403
	w.round()
	if got := w.k.gh.waitFor.Sub(w.clock()); got != time.Minute {
		t.Fatalf("after a success: %s", got)
	}
}

func TestContradictingPages(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.link = `<https://api.github.com/x?page=2>; rel="next"`
	if _, err := w.k.gh.list(t.Context()); err == nil {
		t.Error("the count is reached, but there is another page")
	}
	w.link = `<https://api.github.com/x?page=2>; rel=next`
	if _, err := w.k.gh.list(t.Context()); err == nil {
		t.Error("the same without quotes")
	}
	w.link = `<https://api.github.com/x?page=1>; rel="prev"`
	if _, err := w.k.gh.list(t.Context()); err != nil {
		t.Error(err)
	}
	w.runners = nil
	if _, err := w.k.gh.list(t.Context()); err == nil {
		t.Error("no list of runners")
	}
}

// One that has the hold label and another one counts, too.
func TestHeldElsewhereWithAnotherLabel(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.put(900, "linux", "Stop-Hold")
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	w.round()
	if len(w.puts()) != 0 || !slices.Contains(w.k.said, Report{"m1", HeldEnough}) || !slices.Contains(w.k.said, Report{"", StillHeld}) {
		t.Fatalf("%v %v", w.puts(), w.k.said)
	}
}

// A hold that `run` would not touch is a problem of the check.
func TestOnlineCheckComparesTheHolds(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*Hold){
		"other labels":  func(h *Hold) { h.Runners[0].Labels = []string{"linux"} },
		"another name":  func(h *Hold) { h.Runners[0].Name = "x" },
		"another id":    func(h *Hold) { h.Runners[0].GitHubID = 99 },
		"another scope": func(h *Hold) { h.Runners[0].Scope = "other" },
		"one missing":   func(h *Hold) { h.Runners = h.Runners[:1] },
	} {
		w := newWorld(t, false)
		w.put(11, "stop-hold")
		w.put(12, "stop-hold")
		h := holdOf(w.f.Machines[0], 1, PhaseRelease)
		w.setHolds(h)
		if seen, err := w.online(); err != nil || len(seen.problems) != 0 {
			t.Fatalf("%v %v", seen.problems, err)
		}
		h.Runners = slices.Clone(h.Runners)
		change(&h)
		w.setHolds(h)
		if seen, err := w.online(); err != nil || len(seen.problems) == 0 {
			t.Errorf("%s: %v %v", name, seen.problems, err)
		}
	}
	// Our runners under a machine that is not in the list: two problems.
	w := newWorld(t, false)
	h := holdOf(w.f.Machines[0], 1, PhaseHold)
	h.MachineID = "m9"
	w.setHolds(h)
	if seen, err := w.online(); err != nil || len(seen.problems) != 2 {
		t.Errorf("%v %v", seen.problems, err)
	}
}

// What the server says goes into no log and no error, even when it could be a
// machine_id.
func TestServerWordsAreNotRepeated(t *testing.T) {
	t.Parallel()
	for _, id := range []string{fakeDashboard, "http://" + fakeDashboard} {
		w := newWorld(t, false)
		h := holdOf(w.f.Machines[0], 1, PhaseHold)
		h.MachineID, h.Runners = id, []Runner{{GitHubID: 99, Name: "x", Scope: "acme", Labels: []string{"linux"}}}
		w.setHolds(h)
		w.round()
		seen, err := w.online()
		w.setHolds()
		w.round()
		if said := fmt.Sprint(seen.problems, err, w.log.String()); strings.Contains(said, fakeDashboard) || !strings.Contains(said, "over") {
			t.Errorf("%s", said)
		}
	}
}

func TestDetailsAreLoggedOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.holds = nil
	for range 5 {
		w.round()
		w.advance(15 * time.Second)
	}
	// Once for the labels and once for the shutdown times.
	if n := strings.Count(w.log.String(), "holds not read"); n != 2 {
		t.Fatalf("%d lines\n%s", n, w.log.String())
	}
}

// What is held and what the server still asks for are two things: only without
// both can the keeper be taken away. Not asked is not "none".
func TestOnlineCheckNamesWhatIsHeld(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change                func(*world)
		text, json, exception string
	}{
		"nothing": {func(*world) {}, "Held now: none. Holds open for: none.", `"held":[],"open_holds":[],"deciding":true`, ""},
		"held":    {func(w *world) { w.put(21, "stop-hold") }, "Held now: m2. Holds open for: none.", `"held":["m2"],"open_holds":[],"deciding":true`, ""},
		"asked for": {func(w *world) { w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold)) }, "Held now: none. Holds open for: m1.",
			`"held":[],"open_holds":["m1"],"deciding":true`, ""},
		"being stopped": {func(w *world) { w.setHolds(holdOf(w.f.Machines[0], 1, PhaseStopSent)) }, "Held now: none. Holds open for: m1.",
			`"held":[],"open_holds":["m1"],"deciding":true`, ""},
		"no decision": {func(w *world) { w.holds.(*Holds).LastDecisionAt = time.Time{} }, "The dashboard has decided nothing",
			`"held":[],"open_holds":[],"deciding":false`, ""},
		"held outside the list": {func(w *world) { w.put(900, "stop-hold") }, "", "", "runner 900 is held"},
	} {
		w := newWorld(t, false)
		c.change(w)
		seen, err := w.online()
		if err != nil {
			t.Fatal(err)
		}
		if c.exception != "" {
			if said := problem(seen); !strings.Contains(said, c.exception) || strings.Contains(said, "none") {
				t.Errorf("%s: %s", name, said)
			}
			continue
		}
		var text, asJSON bytes.Buffer
		if err := errors.Join(result(&text, w.f, false, &seen), result(&asJSON, w.f, true, &seen)); err != nil || len(seen.problems) != 0 {
			t.Fatal(err, seen.problems)
		}
		var flat bytes.Buffer
		if err := json.Compact(&flat, asJSON.Bytes()); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text.String(), c.text) || !strings.Contains(flat.String(), c.json) {
			t.Errorf("%s: %s%s", name, text.String(), flat.String())
		}
	}
	var out bytes.Buffer
	if err := errors.Join(result(&out, testFile(t), false, nil), result(&out, testFile(t), true, nil)); err != nil || strings.Contains(out.String(), `"held"`) ||
		strings.Contains(out.String(), "Held now") || strings.Contains(out.String(), "deciding") {
		t.Errorf("%v %s", err, out.String())
	}
}

// matured is a machine that was held alone long enough: the next round lets it go.
func matured(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, true)
	w.put(11, "stop-hold")
	w.put(12, "stop-hold")
	w.power[w.f.Machines[0].AzureID] = "running"
	for range 40 { // up to 19.5 minutes
		w.round()
		w.advance(30 * time.Second)
	}
	if got := w.puts(); len(got) != 0 {
		t.Fatalf("too early: %v", got)
	}
	return w
}

// A machine's hold that leaves out where a runner is registered, or says two
// things at once, must not let the runner go: it may be that of a stop.
func TestNothingIsWrittenOnAHalfAnswer(t *testing.T) {
	t.Parallel()
	at := func(d time.Duration) string { return t0.Add(20*time.Minute + d).Format(time.RFC3339) }
	runner := func(id int, name, labels string) string {
		return fmt.Sprintf(`{"github_id":%d,"name":%q,"scope":"acme","labels":%s}`, id, name, labels)
	}
	stop := func(runners string) string {
		return `{"id":"2","machine_id":"m2","phase":"stop_sent","since":"` + at(-time.Minute) + `","runners":` + runners + `}`
	}
	release := `{"id":"1","machine_id":"m1","phase":"release","since":"` + at(-time.Minute) + `","runners":[` +
		runner(11, "build-1-a", `["linux","x64"]`) + "," + runner(12, "build-1-b", `["linux"]`) + `]}`
	foreign := runner(11, "build-1-a", `["linux","x64"]`)
	answer := func(more, holds string) string {
		return `{"jsonrpc":"2.0","id":1,"result":{` + more + `"structuredContent":{"as_of":"` + at(0) + `","complete":true,"hold_label":"stop-hold","holds":[` + holds + `]}}}`
	}
	for name, raw := range map[string]string{
		"no scope":             answer("", stop("["+strings.Replace(foreign, `"scope":"acme",`, "", 1)+"]")),
		"scope is null":        answer("", stop("["+strings.Replace(foreign, `"acme"`, "null", 1)+"]")),
		"no github_id":         answer("", stop("["+strings.Replace(foreign, `"github_id":11,`, "", 1)+"]")),
		"a null runner":        answer("", stop("[null]")),
		"runners are null":     answer("", stop("null")),
		"no runners":           answer("", stop("[]")),
		"no runners, release":  answer("", release+","+stop("[]")),
		"the same and release": answer("", release+","+stop("["+strings.Replace(foreign, `"scope":"acme",`, "", 1)+"]")),
		"error with a stop":    answer(`"isError":true,`, stop("["+foreign+"]")),
		"release, null error":  strings.Replace(answer("", release), `"id":1,`, `"id":1,"error":null,`, 1),
		"release, null flag":   answer(`"isError":null,`, release),
	} {
		w := matured(t)
		w.raw = raw
		w.round()
		if len(w.puts()) != 0 || len(w.k.waits.of) != 0 || !slices.Contains(w.k.said, Report{"", BadAnswer}) {
			t.Errorf("%s: %v, %v, %d waits", name, w.puts(), w.k.said, len(w.k.waits.of))
		}
	}
	// The check of the check: whole answers do let it go.
	for name, raw := range map[string]string{"release": answer("", release), "none": answer("", "")} {
		w := matured(t)
		if name == "release" { // by the server's word, not by the wait
			w.k.waits.of = nil
		}
		w.raw = raw
		w.round()
		if len(w.puts()) != 2 {
			t.Errorf("%s: %v, %v", name, w.puts(), w.k.said)
		}
	}
}

// The answer is as old as the question: what the way took counts for the hold.
func TestSlowAnswerAgesTheHold(t *testing.T) {
	t.Parallel()
	const s = time.Second
	for name, c := range map[string]struct {
		age, way time.Duration // of the hold when the server looked; of its answer
		writes   bool
	}{
		"in time":            {890 * s, 4 * s, true},
		"over on the way":    {898 * s, 4 * s, false},
		"a very slow answer": {60 * s, 61 * s, false},
	} {
		w := newWorld(t, true)
		h := holdOf(w.f.Machines[0], 1, PhaseHold)
		h.Since = w.now.Add(5*s - c.age) // our clock is 5 seconds behind
		w.setHolds(h)
		w.holds.(*Holds).AsOf = w.now.Add(5 * s)
		w.before = func(what string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			switch what {
			case "POST /mcp":
				w.now = w.now.Add(c.way)
			case get11:
				w.now = w.now.Add(s)
			}
		}
		w.round()
		if got := slices.Contains(w.puts(), put11); got != c.writes {
			t.Errorf("%s: wrote %t, %v", name, got, w.k.said)
		}
	}
}

// Right before a write the list turns out to be another one. The rest of the
// round is off, and a wait goes on only when what it is about stayed the same.
func TestListChangesBeforeAWrite(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(*world)
		code   Report
		goesOn bool
	}{
		"gone":            {func(w *world) { w.loadErr = os.ErrNotExist }, Report{"", ListRefused}, false},
		"switched off":    {func(w *world) { w.f.Act = false }, Report{"", RestartNeeded}, false},
		"another sign-in": {func(w *world) { w.f.GitHub.InstallationID++ }, Report{"", RestartNeeded}, false},
		"another VM":      {func(w *world) { w.f.Machines[0].AzureID += "9" }, Report{"m1", WriteFailed}, false},
		"another label":   {func(w *world) { w.f.Machines[0].Runners[1].Labels = []string{"x"} }, Report{"m1", WriteFailed}, false},
		"in other case":   {func(w *world) { w.f.Machines[0].Runners[0].Scope = "Acme" }, Report{"m1", WriteFailed}, true},
		"taken out":       {func(w *world) { w.f.Machines = w.f.Machines[1:] }, Report{"m1", WriteFailed}, false},
		"another limit":   {func(w *world) { w.f.MaxHeld++ }, Report{"m1", WriteFailed}, true},
	} {
		w := matured(t)
		good := w.f
		first := true
		w.before = func(what string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			switch {
			case what == get11 && first:
				first = false
				w.f = testFile(t)
				w.f.Act = true
				c.change(w)
			case strings.HasSuffix(what, "/runners/12"):
				w.f, w.loadErr = good, nil
			}
		}
		w.round()
		if len(w.puts()) != 0 || !slices.Contains(w.k.said, c.code) {
			t.Errorf("%s: %v, %v", name, w.puts(), w.k.said)
		}
		w.mu.Lock()
		w.f, w.loadErr = good, nil
		w.mu.Unlock()
		for range 5 {
			w.advance(30 * time.Second)
			w.round()
		}
		if got := w.puts(); (len(got) != 0) != c.goesOn {
			t.Errorf("%s: later %v", name, got)
		}
	}
}

// The host sleeps in the middle of a round: nobody looked in that time either.
func TestGapInsideARound(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"GET /orgs/acme/actions/runners", "POST /mcp", get11} {
		for gap, goesOn := range map[time.Duration]bool{2*time.Minute - time.Second: true, 2 * time.Minute: false} {
			w := matured(t)
			first := true
			w.before = func(now string) {
				w.mu.Lock()
				defer w.mu.Unlock()
				if now == what && first {
					first = false
					w.now = w.now.Add(gap)
				}
			}
			w.round()
			for range 5 {
				w.advance(30 * time.Second)
				w.round()
			}
			if got := w.puts(); (len(got) != 0) != goesOn {
				t.Errorf("%s in %s: %v", gap, what, got)
			}
		}
	}
}

// A runner that GitHub refuses each time brings a pause each time. The others
// were not tried in it, so they come first after it.
func TestPauseKeepsTheTurnOfTheOthers(t *testing.T) {
	t.Parallel()
	for _, what := range []string{get11, put11} {
		w := newWorld(t, true)
		for _, id := range []int64{11, 12, 21} {
			w.put(id, "stop-hold")
		}
		w.fail[what] = http.StatusForbidden
		w.setHolds(holdOf(w.f.Machines[0], 1, PhaseRelease), holdOf(w.f.Machines[1], 2, PhaseRelease))
		w.round()
		if got := w.asked[len(w.asked)-1]; got != what || !slices.Contains(w.k.said, Report{"m2", WriteFailed}) {
			t.Errorf("%s: went on with %s, %v", what, got, w.k.said)
		}
		w.advance(time.Minute)
		w.round()
		for _, id := range []int64{12, 21} {
			if sameLabels(w.labels(id), []string{"stop-hold"}) {
				t.Errorf("%s: %d is still held: %v", what, id, w.asked)
			}
		}
	}
}

// While GitHub wants to be left alone, the vault is not asked either.
func TestNoSignatureInAPause(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.fail["POST /app/installations/456/access_tokens"] = http.StatusForbidden
	signed := 0
	sign := w.k.gh.sign
	w.k.gh.sign = func(ctx context.Context, digest []byte) ([]byte, error) { signed++; return sign(ctx, digest) }
	w.round()
	w.advance(30 * time.Second)
	w.round()
	if signed != 1 {
		t.Fatalf("%d signatures", signed)
	}
}

// An answer that says two things says nothing.
func TestAFieldTwiceIsNoAnswer(t *testing.T) {
	t.Parallel()
	var out struct{ Token string }
	for raw, good := range map[string]bool{
		`{"token":"a","new":{"x":1}}`: true, `{"token":"a","token":"b"}`: false, `{"token":"a","Token":"b"}`: false,
		`{"x":[{"y":1,"y":2}]}`: false, `{"token":"a"} {}`: false, strings.Repeat("[", 1<<20): false,
	} {
		if err := decode([]byte(raw), &out); (err == nil) != good {
			t.Errorf("%.40s: %v", raw, err)
		}
	}
}

// The preview reads the runner too, so it says only what would be written.
func TestWatchOnlyReadsTheRunner(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	w.before = func(what string) {
		if what == get11 {
			w.put(11, "manual")
		}
	}
	w.round()
	if !slices.Contains(w.k.said, Report{"m1", LabelsChanged}) || strings.Contains(w.log.String(), "would set labels") || len(w.puts()) != 0 {
		t.Fatalf("%v\n%s", w.k.said, w.log.String())
	}
}

// Runners that are slow to read take turns in a preview, too, though it changes
// nothing: all of them are looked at.
func TestPreviewLooksAtAll(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	w.many(4)
	w.f.MaxHeld = 4
	w.k.first = w.f
	var holds []Hold
	for i, m := range w.f.Machines {
		w.put(m.Runners[0].GitHubID, "stop-hold")
		holds = append(holds, holdOf(m, i+1, PhaseRelease))
	}
	w.setHolds(holds...)
	w.k.limits.writes, w.k.limits.write = 500*time.Millisecond, 400*time.Millisecond
	w.before = func(what string) {
		if strings.HasPrefix(what, "GET /orgs/acme/actions/runners/") {
			time.Sleep(200 * time.Millisecond)
		}
	}
	for range 5 {
		w.k.round(t.Context())
		w.advance(15 * time.Second)
	}
	for _, m := range w.f.Machines {
		if !strings.Contains(w.log.String(), `"would set labels" machine_id=`+m.ID+" ") {
			t.Errorf("%s was never looked at: %v", m.ID, w.asked)
		}
	}
}

// GitHub refuses a release in the short rest of a round. That is an answer, so
// after the pause it goes behind a hold that was not tried.
func TestARefusalIsATurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.f.MaxHeld = 2
	w.k.first = w.f
	w.k.limits.writes, w.k.limits.write = 700*time.Millisecond, 500*time.Millisecond
	w.put(11, "stop-hold")
	w.put(12, "stop-hold")
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseRelease), holdOf(w.f.Machines[1], 2, PhaseHold))
	const get12, get21 = "GET /orgs/acme/actions/runners/12", "GET /orgs/acme/actions/runners/21"
	w.slow[get11], w.fail[get12] = true, http.StatusForbidden
	w.round()
	w.advance(2 * time.Minute)
	before := len(w.asked)
	w.round()
	after := w.asked[before:]
	if at := slices.Index(after, get21); at < 0 || slices.Contains(after[:at], get12) {
		t.Fatalf("%v, then %v", w.asked[:before], after)
	}
}

// The vault's sign-in hangs. That of the shutdown times goes on, since it is
// another client. Not parallel: it changes http.DefaultTransport.
func TestShutdownTimesHaveTheirOwnSignIn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the keeper doesn't run there")
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, testKey().Public(), testKey())
	if err != nil {
		t.Fatal(err)
	}
	f := testFile(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.Azure.CertFile, f.Azure.KeyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for path, block := range map[string]*pem.Block{
		f.Azure.CertFile: {Type: "CERTIFICATE", Bytes: der},
		f.Azure.KeyFile:  {Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testKey())},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dialed := make(chan struct{}, 9)
	old := http.DefaultTransport
	http.DefaultTransport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		dialed <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	t.Cleanup(func() { http.DefaultTransport = old })
	k, err := newKeeper(f, true, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	for name, call := range map[string]func(){
		"vault":          func() { _, _ = k.gh.sign(ctx, make([]byte, 32)) },
		"shutdown times": func() { _, _ = k.times.shutdown.token(ctx, "") },
	} {
		go call()
		select {
		case <-dialed:
		case <-time.After(10 * time.Second):
			t.Fatalf("the sign-in for %s waits for the other one", name)
		}
	}
}

// The check asks Azure for the power state too: that right is needed only when
// something went wrong, and then it is too late to find out. It looks at GitHub
// last, and says what an address of the alarm is worth.
func TestOnlineCheckTriesEverything(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	w.slow[w.f.Machines[1].AzureID] = true
	w.k.limits.cloud = 10 * time.Millisecond
	w.power[w.f.Machines[0].AzureID] = "running"
	if _, err := w.k.online(t.Context()); err == nil || !strings.Contains(err.Error(), "m2") {
		t.Errorf("no power state: %v", err)
	}
	w = newWorld(t, false)
	w.power[w.f.Machines[1].AzureID] = "unknown"
	if seen, err := w.online(); err != nil || len(seen.problems) != 1 || !strings.Contains(seen.problems[0], "m2") {
		t.Errorf("Azure doesn't know: %v %v", seen.problems, err)
	}
	w = newWorld(t, false)
	if err := os.WriteFile(w.k.alarm.file, []byte("http://alarm.example.com/FAKE-ID"), 0o600); err != nil {
		t.Fatal(err)
	}
	if seen, err := w.online(); err != nil || len(seen.problems) != 1 || strings.Contains(seen.problems[0], "FAKE-ID") {
		t.Errorf("address of the alarm: %v %v", seen.problems, err)
	}
	w = newWorld(t, false)
	var order []string
	w.before = func(what string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		order = append(order, what)
		if what == "GET /orgs/acme/actions/runners" { // the decision gets too old while GitHub answers
			w.now = w.now.Add(20 * time.Second)
		}
	}
	w.holds.(*Holds).LastDecisionAt = t0.Add(10*time.Second - maxDecisionAge)
	power := w.k.power
	w.k.power = func(ctx context.Context, id string) (string, error) {
		w.before("power")
		return power(ctx, id)
	}
	seen, err := w.online()
	if err != nil || seen.deciding || order[len(order)-1] != "GET /orgs/acme/actions/runners" || slices.Index(order, "POST /mcp") != 4 || slices.Contains(order[4:], "power") {
		t.Errorf("%+v %v %v", seen, err, order)
	}
}
