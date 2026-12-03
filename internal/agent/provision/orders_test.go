package provision

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

type fakeMachine struct {
	mu       sync.Mutex
	adds     []api.RunnerSpec
	tokens   []string
	removes  []string
	indexes  [][]int
	busy     bool
	addErr   error
	managed  int
	draining bool
	root     bool
	allow    []string // nil: acme/web
	allowErr error
	roles    map[string][]string // nil: ci for every entry
	gate     chan struct{}       // set: an add waits for it
	now      time.Time
}

var errBusy = errors.New("busy")

func (f *fakeMachine) machine(home string) Machine {
	return Machine{
		Home: home,
		Add: func(_ context.Context, _ string, spec api.RunnerSpec, indexes []int, token string, _ io.Writer) ([]api.AddedRunner, error) {
			if f.gate != nil {
				<-f.gate
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.adds, f.tokens, f.indexes = append(f.adds, spec), append(f.tokens, token), append(f.indexes, indexes)
			if f.addErr != nil {
				return nil, f.addErr
			}
			var out []api.AddedRunner
			for i := range spec.Count {
				out = append(out, api.AddedRunner{Name: "build-1-" + string(rune('a'+i)), Repo: spec.Repo})
			}
			return out, nil
		},
		Remove: func(_ context.Context, _, name, _ string, _ io.Writer) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.busy {
				return errBusy
			}
			f.removes = append(f.removes, name)
			return nil
		},
		Busy:     errBusy,
		RunnerID: func(_, name string) int64 { return int64(100 + len(name)) },
		Managed:  func() int { return f.managed },
		Draining: func() bool { return f.draining },
		Root:     func() bool { return f.root },
		Allow: func() ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.allow == nil {
				return []string{"acme/web"}, f.allowErr
			}
			return f.allow, f.allowErr
		},
		Roles: func() (map[string][]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.roles, nil
		},
		Now: func() time.Time { return f.now },
	}
}

const (
	id1 = "0123456789abcdef0123456789abcdef"
	id2 = "fedcba9876543210fedcba9876543210"
	id3 = "00000000000000000000000000000003"
)

// waitState polls until order id reaches state.
func waitState(t *testing.T, e *Executor, id, state string) Record {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		i := e.index(id)
		var r Record
		if i >= 0 {
			r = e.records[i]
		}
		e.mu.Unlock()
		if r.State == state {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("order %s never reached %s: %+v", id, state, e.Recent(10))
	return Record{}
}

func addOrder(id, repo string, now time.Time) api.ProvisionOrder {
	return api.ProvisionOrder{ID: id, Kind: api.ProvisionAdd, Repo: repo, Count: 2, Labels: []string{"agentsmith"},
		RegistrationToken: "REGTOKEN_FAKE", ExpiresAt: now.Add(time.Hour)}
}

// An allowed add order runs once, in the background, with the agent's own
// fixed labels and the repo the order names; its report carries the names
// and GitHub ids, and is acknowledged once the server stops listing it.
func TestExecutorAddOnceAndAck(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	home := t.TempDir()
	f := &fakeMachine{now: time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)}
	e, err := NewExecutor(ctx, f.machine(home))
	if err != nil {
		t.Fatal(err)
	}
	allow := []string{"acme/web"}
	order := addOrder(id1, "Acme/Web", f.now)
	e.Apply([]api.ProvisionOrder{order}, allow, nil)
	r := waitState(t, e, id1, api.ProvisionRegistered)
	if len(r.RunnerNames) != 2 || len(r.RunnerIDs) != 2 || f.adds[0].Repo != "acme/web" || f.tokens[0] != "REGTOKEN_FAKE" {
		t.Fatalf("record %+v, adds %+v", r, f.adds)
	}
	// Re-delivery of the same id (with or without its token) never runs again.
	e.Apply([]api.ProvisionOrder{order, {ID: id1}}, allow, nil)
	time.Sleep(50 * time.Millisecond)
	if len(f.adds) != 1 {
		t.Fatalf("ran %d times", len(f.adds))
	}
	// Reported, then dropped by the server: acknowledged, no longer reported.
	sent := e.Capability(allow)
	if len(sent.Reports) != 1 || sent.Reports[0].State != api.ProvisionRegistered {
		t.Fatalf("reports %+v", sent.Reports)
	}
	e.Apply([]api.ProvisionOrder{{ID: id1}}, allow, sent) // still listed: keep reporting
	if len(e.Capability(allow).Reports) != 1 {
		t.Fatal("acked while still listed")
	}
	e.Apply(nil, allow, sent)
	if got := e.Capability(allow).Reports; len(got) != 0 {
		t.Fatalf("still reported: %+v", got)
	}
	// The record survives a restart, so the id is still never re-run.
	cancel()
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	e2, err := NewExecutor(ctx2, f.machine(home))
	if err != nil {
		t.Fatal(err)
	}
	e2.Apply([]api.ProvisionOrder{order}, allow, nil)
	time.Sleep(50 * time.Millisecond)
	if len(f.adds) != 1 {
		t.Fatal("re-ran after restart")
	}
}

// Everything the agent refuses, whatever the server says.
func TestExecutorRefusals(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &fakeMachine{now: time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)}
	e, err := NewExecutor(ctx, f.machine(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	allow := []string{"acme"}
	n := 0
	try := func(change func(*api.ProvisionOrder), setup func(), want string) {
		t.Helper()
		n++
		o := addOrder(strings.Repeat("1", 30)+string(rune('a'+n/6))+string(rune('a'+n%6)), "acme/web", f.now)
		if change != nil {
			change(&o)
		}
		f.root, f.draining, f.managed, f.roles = false, false, 0, nil
		if setup != nil {
			setup()
		}
		e.Apply([]api.ProvisionOrder{o}, allow, nil)
		r := waitState(t, e, o.ID, api.ProvisionRefused)
		if !strings.Contains(r.Error, want) {
			t.Errorf("error %q, want %q", r.Error, want)
		}
	}
	try(func(o *api.ProvisionOrder) { o.Repo = "evil/web" }, nil, "not allowed")
	try(func(o *api.ProvisionOrder) { o.Repo = "acme/web/../x" }, nil, "not allowed")
	try(nil, func() { f.root = true }, "root")
	try(nil, func() { f.draining = true }, "draining")
	try(func(o *api.ProvisionOrder) { o.ExpiresAt = f.now }, nil, "expired")
	try(func(o *api.ProvisionOrder) { o.Count = 9 }, nil, "count")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"self-hosted"} }, nil, "fixed list")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"as-Bad"} }, nil, "fixed list")
	// The extra role label is re-checked here (SPEC.md §3.5).
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"release-ci"} }, nil, "fixed list")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"signing"} }, nil, "fixed list")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"deploy-box"} }, nil, "fixed list")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"publisher"} }, nil, "fixed list")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"overflow-ci", "spare-ci"} }, nil, "fixed list")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"Overflow_CI"} }, nil, "fixed list")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"arm64"} }, nil, "fixed list")
	// The role must be one the machine's allowlist accepts for the repo:
	// ci by default; anything else only when listed (SPEC.md §3.5).
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"overflow-ci"} }, nil, "role overflow-ci not allowed")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"laptop-ci"} }, func() { f.roles = map[string][]string{"acme": {"overflow-ci"}} }, "role laptop-ci not allowed")
	try(func(o *api.ProvisionOrder) { o.Labels = []string{"as-gpu"} }, nil, "no role label")
	try(func(o *api.ProvisionOrder) { o.RunnerIndexes = []int{3} }, nil, "indexes")
	try(func(o *api.ProvisionOrder) { o.RunnerIndexes = []int{3, 3} }, nil, "indexes")
	try(func(o *api.ProvisionOrder) { o.RunnerIndexes = []int{0, 10000} }, nil, "indexes")
	try(nil, func() { f.managed = 15 }, "16-runner limit")
	try(func(o *api.ProvisionOrder) { o.RegistrationToken = "" }, nil, "token")
	try(func(o *api.ProvisionOrder) { o.Kind = api.ProvisionRemove; o.RunnerName = "someone-elses" }, nil, "not a runner this agent created")
	try(func(o *api.ProvisionOrder) { o.Kind = "exec" }, nil, "unknown")
	if len(f.adds) != 0 {
		t.Fatalf("a refused order ran: %+v", f.adds)
	}
	// Ids that are not 128-bit hex are ignored outright.
	e.Apply([]api.ProvisionOrder{addOrder("../../x", "acme/web", f.now)}, allow, nil)
	if e.index("../../x") >= 0 {
		t.Fatal("bad id recorded")
	}
}

// A failed add reports a fixed template and an excerpt without the token.
// A remove runs only for a runner an order created, waits while it is
// busy, and is never forced.
func TestExecutorFailureAndRemove(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &fakeMachine{now: time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC), addErr: errors.New("config.sh failed with token REGTOKEN_FAKE\nline 2")}
	e, err := NewExecutor(ctx, f.machine(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	allow := []string{"acme/web"}
	e.Apply([]api.ProvisionOrder{addOrder(id1, "acme/web", f.now)}, allow, nil)
	r := waitState(t, e, id1, api.ProvisionFailed)
	if strings.Contains(r.Error, "REGTOKEN_FAKE") || strings.Contains(r.Error, "\n") || !strings.HasPrefix(r.Error, "could not create runners: ") {
		t.Fatalf("error %q", r.Error)
	}
	f.addErr = nil
	e.Apply([]api.ProvisionOrder{addOrder(id2, "acme/web", f.now)}, allow, nil)
	created := waitState(t, e, id2, api.ProvisionRegistered)
	f.busy = true
	remove := api.ProvisionOrder{ID: id3, Kind: api.ProvisionRemove, Repo: "acme/web", RunnerName: created.RunnerNames[0],
		RemovalToken: "REMTOKEN_FAKE", ExpiresAt: f.now.Add(time.Hour)}
	e.Apply([]api.ProvisionOrder{remove}, allow, nil)
	waitState(t, e, id3, api.ProvisionWaitingIdle)
	f.mu.Lock()
	f.busy = false
	f.mu.Unlock()
	e.Retry()
	r = waitState(t, e, id3, api.ProvisionRemoved)
	if len(f.removes) != 1 || f.removes[0] != created.RunnerNames[0] || r.RunnerNames[0] != created.RunnerNames[0] {
		t.Fatalf("removes %v, record %+v", f.removes, r)
	}
}

// An order running when the agent stopped is never resumed.
func TestExecutorInterruptedOrderFails(t *testing.T) {
	home := t.TempDir()
	f := &fakeMachine{now: time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(t.Context())
	e, err := NewExecutor(ctx, f.machine(home))
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.records = append(e.records, Record{ID: id1, Kind: api.ProvisionAdd, Repo: "acme/web", State: api.ProvisionCreating})
	if err := e.save(); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	cancel()
	e2, err := NewExecutor(t.Context(), f.machine(home))
	if err != nil {
		t.Fatal(err)
	}
	if r := e2.Recent(1)[0]; r.State != api.ProvisionFailed || !strings.Contains(r.Error, "interrupted") {
		t.Fatalf("%+v", r)
	}
}

// A deny or a drain between acceptance and start stops a queued order:
// the allowlist and drain are checked again when it starts.
func TestOrderRecheckedAtStart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *fakeMachine)
		reason string
	}{
		{"denied", func(f *fakeMachine) { f.allow = []string{"other-org"} }, "repository no longer allowed on this machine"},
		{"allowlist unreadable", func(f *fakeMachine) { f.allowErr = os.ErrPermission }, "repository no longer allowed on this machine"},
		{"drained", func(f *fakeMachine) { f.draining = true }, "draining"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			f := &fakeMachine{now: time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC), gate: make(chan struct{})}
			e, err := NewExecutor(t.Context(), f.machine(home))
			if err != nil {
				t.Fatal(err)
			}
			allow := []string{"acme/web"}
			// The first order holds the worker, the second waits in the queue.
			e.Apply([]api.ProvisionOrder{addOrder(id1, "acme/web", f.now), addOrder(id2, "acme/web", f.now)}, allow, nil)
			waitState(t, e, id1, api.ProvisionCreating)
			f.mu.Lock()
			tc.change(f)
			f.mu.Unlock()
			close(f.gate)
			waitState(t, e, id1, api.ProvisionRegistered)
			r := waitState(t, e, id2, api.ProvisionRefused)
			if r.Error != tc.reason {
				t.Fatalf("reason %q", r.Error)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.adds) != 1 {
				t.Fatalf("adds after the change: %d", len(f.adds))
			}
		})
	}
}

// An order whose record cannot be saved is refused and never runs.
func TestOrderRefusedWhenNotRecorded(t *testing.T) {
	home := t.TempDir()
	f := &fakeMachine{now: time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)}
	e, err := NewExecutor(t.Context(), f.machine(home))
	if err != nil {
		t.Fatal(err)
	}
	// The final rename cannot publish a regular file over a directory,
	// regardless of the current user's privileges or platform.
	record := filepath.Join(home, ordersFile)
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(record, 0o700); err != nil {
		t.Fatal(err)
	}
	e.Apply([]api.ProvisionOrder{addOrder(id1, "acme/web", f.now)}, []string{"acme/web"}, nil)
	r := waitState(t, e, id1, api.ProvisionRefused)
	if r.Error != "could not record the order on this machine" {
		t.Fatalf("reason %q", r.Error)
	}
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.adds) != 0 {
		t.Fatal("an unrecorded order ran")
	}
}

// Error text loses terminal escapes whole, colour codes included, and
// never keeps the token (slot 2 on #158).
func TestCleanErrorStripsANSI(t *testing.T) {
	err := errors.New("\x1b[31mconfig.sh failed\x1b[0m: \x1b]0;title\x07token REGTOKEN_FAKE rejected\n\x1b[1;33mretry\x1b[m")
	got := cleanError("could not create runners", err, "REGTOKEN_FAKE")
	want := "could not create runners: config.sh failed: token *** rejected retry"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// A capability order: the server's indexes reach runner.Add as given, with
// the extra role label; the legacy agentsmith label of older servers is still
// accepted.
func TestExecutorPassesIndexesAndRoleLabel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &fakeMachine{now: time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)}
	e, err := NewExecutor(ctx, f.machine(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	// The machine's allowlist names overflow-ci for acme/web.
	f.roles = map[string][]string{"acme/web": {"ci", "overflow-ci"}}
	o := addOrder(id1, "acme/web", f.now)
	o.Labels, o.RunnerIndexes = []string{"overflow-ci"}, []int{4, 7}
	old := addOrder(id2, "acme/web", f.now) // agentsmith, no indexes
	e.Apply([]api.ProvisionOrder{o, old}, []string{"acme/web"}, nil)
	waitState(t, e, id1, api.ProvisionRegistered)
	waitState(t, e, id2, api.ProvisionRegistered)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.adds) != 2 || !reflect.DeepEqual(f.adds[0].Labels, []string{"overflow-ci"}) || !reflect.DeepEqual(f.indexes[0], []int{4, 7}) ||
		!reflect.DeepEqual(f.adds[1].Labels, []string{"agentsmith"}) || f.indexes[1] != nil {
		t.Fatalf("adds %+v indexes %v", f.adds, f.indexes)
	}
}

// The default order role, ci, is accepted with no --labels on the machine;
// the machine's capability reports its roles for the server.
func TestExecutorDefaultRoleAndCapability(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &fakeMachine{now: time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)}
	e, err := NewExecutor(ctx, f.machine(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	o := addOrder(id1, "acme/web", f.now)
	o.Labels = []string{"ci"}
	e.Apply([]api.ProvisionOrder{o}, []string{"acme"}, nil)
	waitState(t, e, id1, api.ProvisionRegistered)
	c := e.Capability([]string{"acme", "other/x"})
	if !reflect.DeepEqual(c.Roles, map[string][]string{"acme": {"ci"}, "other/x": {"ci"}}) {
		t.Fatalf("roles %v", c.Roles)
	}
	f.roles = map[string][]string{"acme": {"ci", "overflow-ci"}}
	if c := e.Capability([]string{"acme"}); !reflect.DeepEqual(c.Roles, f.roles) {
		t.Fatalf("roles %v", c.Roles)
	}
}
