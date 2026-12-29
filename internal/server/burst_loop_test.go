package server

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// outside is a simulated cloud and GitHub.
type outside struct {
	mu      sync.Mutex
	vms     map[string]burst.VM
	runners map[string]burst.Runner // by name, all of acme
	opened  []burstAccess
	did     []string        // creates and deletes
	last    context.Context // of the last delete
	lastErr error           // of last, during that delete
	lists   int             // of VMs
	orgs    map[string]bool // whose runners were listed
	err     error           // of every list of VMs
	onCheck func()          // while the runner group is checked
	onList  func(ctx context.Context)
	onDrop  func() // before a VM is deleted
	// fail runs first in some calls, and what it returns is their error.
	fail func(call string) error
}

func (o *outside) failed(call string) error {
	if o.fail == nil {
		return nil
	}
	return o.fail(call)
}

func (o *outside) open(_ string, a burstAccess) (*burstClients, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opened = append(o.opened, a)
	return &burstClients{outsideCloud{o}, outsideRunners{o}, func(_ context.Context, poll *github.Client, _, _ string, _ []string) (int64, error) {
		if poll == nil {
			return 0, errors.New("no polling client")
		}
		if o.onCheck != nil {
			o.onCheck()
		}
		if err := o.failed("check"); err != nil {
			return 0, err
		}
		return 7, nil
	}}, nil
}

type outsideCloud struct{ *outside }

func (c outsideCloud) Create(_ context.Context, vm burst.VMSpec) error {
	if err := c.failed("create"); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.did = append(c.did, "create")
	c.vms[vm.Name] = burst.VM{Name: vm.Name, State: burst.VMRunning, Expires: vm.Expires}
	return nil
}

func (c outsideCloud) Get(_ context.Context, name string) (burst.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if vm, ok := c.vms[name]; ok {
		return vm, nil
	}
	return burst.VM{}, &burst.CloudError{Code: burst.CloudNotFound, Definite: true}
}

func (c outsideCloud) Delete(ctx context.Context, name string) error {
	if c.onDrop != nil {
		c.onDrop()
	}
	if err := c.failed("delete"); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last, c.lastErr = ctx, ctx.Err()
	c.did = append(c.did, "delete "+name)
	delete(c.vms, name)
	return nil
}

func (c outsideCloud) List(ctx context.Context) ([]burst.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lists++
	if c.onList != nil {
		c.onList(ctx)
	}
	var out []burst.VM
	for _, vm := range c.vms {
		out = append(out, vm)
	}
	return out, c.err
}

func (c outsideCloud) Sweep(context.Context, func(context.Context) (map[string]bool, error)) ([]string, bool, error) {
	return nil, true, nil
}
func (c outsideCloud) Check(context.Context) error { return nil }

type outsideRunners struct{ *outside }

func (r outsideRunners) MayStart(context.Context, string) error { return nil }

func (r outsideRunners) Register(_ context.Context, spec burst.RunnerSpec) (int64, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := int64(len(r.runners) + 1)
	r.runners[spec.Name] = burst.Runner{ID: id, Name: spec.Name}
	return id, "fake-jit", nil
}

func (r outsideRunners) List(_ context.Context, org string) ([]burst.Runner, error) {
	if err := r.failed("runners"); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.orgs[org] = true
	var out []burst.Runner
	for _, x := range r.runners {
		out = append(out, x)
	}
	return out, nil
}

func (r outsideRunners) Get(_ context.Context, _ string, id int64) (burst.Runner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.runners {
		if x.ID == id {
			return x, nil
		}
	}
	return burst.Runner{}, burst.ErrRunnerNotFound
}

func (r outsideRunners) Delete(_ context.Context, _ string, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, x := range r.runners {
		if x.ID == id {
			delete(r.runners, name)
		}
	}
	return nil
}

const testInstall = "0123456789"

// loopEnv is a server with everything stored that on-demand VMs need, a
// GitHub sync that has just succeeded, and the simulated outside.
type loopEnv struct {
	*burstEnv
	out *outside
}

func newLoopEnv(t *testing.T, mode string) *loopEnv {
	t.Helper()
	e := &loopEnv{newBurstEnv(t, mode), &outside{vms: map[string]burst.VM{}, runners: map[string]burst.Runner{}, orgs: map[string]bool{}}}
	e.freeze()
	e.srv.burst.open, e.srv.burst.closed = e.out.open, false
	e.ok(e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web"}))
	e.ok(e.st.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTTOKEN"))
	for _, key := range []string{store.SecretBurstAzure, store.SecretBurstGitHub} {
		e.ok(e.st.SetBurstCredential(t.Context(), key, "fake-"+key, store.ActorCLI, e.now()))
	}
	e.ok(e.st.PutState(t.Context(), stateBurstInstall, testInstall))
	e.synced(func(*api.GitHubStatus) {})
	return e
}

func (e *loopEnv) ok(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *loopEnv) synced(edit func(*api.GitHubStatus)) {
	e.t.Helper()
	now := e.now().UTC()
	st := api.GitHubStatus{Configured: true, WatchedRepos: 1, LastSuccessAt: &now}
	edit(&st)
	e.ok(e.st.PutState(e.t.Context(), "github_status", st))
}

func (e *loopEnv) store(edit func(*api.BurstSettings)) {
	e.t.Helper()
	b := e.stored()
	edit(&b)
	e.ok(e.st.PutSetting(e.t.Context(), store.SettingBurst, b))
}

func loopSpec() burst.StartSpec {
	return burst.StartSpec{Org: "acme", Repo: "acme/web", Group: "ci", PoolRepos: []string{"acme/web"}, Labels: []string{"self-hosted", "linux", "big"},
		Lifetime: 3 * time.Hour, USDPerHour: 0.5}
}

// evaluate is one queue sample that wants a VM, a minute after the last.
func (e *loopEnv) evaluate() {
	e.advance(time.Minute)
	e.srv.evaluateBurst(e.t.Context(), burst.Sample{At: e.now(), SyncedAt: e.now(), Wanted: []burst.StartSpec{loopSpec()}})
}

// row is a VM of ours in the state, with its runner and the cloud's VM.
func (e *loopEnv) row(state burst.State, edit func(*burst.Row)) burst.Row {
	e.t.Helper()
	id := burst.NewRowID()
	now := e.now()
	r := burst.Row{ID: id, Name: burst.VMName(testInstall, id), Org: "acme", Repo: "acme/web", Group: "ci", Labels: loopSpec().Labels, State: state,
		StateAt: now, CreatedAt: now, ExpiresAt: now.Add(3 * time.Hour), RunnerID: 1, SentAt: now, AnsweredAt: now, FreeSince: now}
	if edit != nil {
		edit(&r)
	}
	e.ok(e.st.InsertBurstVM(e.t.Context(), r))
	if !r.SentAt.IsZero() {
		e.out.mu.Lock()
		e.out.vms[r.Name] = burst.VM{Name: r.Name, State: burst.VMRunning, Expires: r.ExpiresAt}
		e.out.mu.Unlock()
	}
	return r
}

func (e *loopEnv) states() string {
	e.t.Helper()
	var out []string
	rows, err := e.st.BurstVMsSince(e.t.Context(), time.Unix(0, 0))
	e.ok(err)
	for _, r := range rows {
		out = append(out, strings.TrimSuffix(string(r.State)+" "+r.EndReason, " "))
	}
	return strings.Join(out, ", ")
}

// No build of this version reaches Azure or makes the organization calls of
// on-demand runners, whatever is stored, and one place would have to change for
// that.
func TestBurstOneWayOut(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	var asked atomic.Int32
	hub := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked.Add(1); http.NotFound(w, nil) }))
	defer hub.Close()
	e.srv.jobs.githubBase = hub.URL
	srv, err := New(e.srv.Cfg, e.st, nil) // what a build runs, not what the other tests do
	e.ok(err)
	srv.jobs.githubBase = hub.URL
	e.row(burst.Idle, nil)
	if ready, err := srv.burstReady(t.Context()); ready || err != nil {
		t.Fatalf("ready: %v %v", ready, err) // stop here: the rest would make real calls
	}
	srv.passBurst(t.Context())
	srv.reapBurst(t.Context())
	srv.offerBurstSample(t.Context(), e.now())
	srv.evaluateBurst(t.Context(), burst.Sample{At: e.now().Add(time.Minute), Wanted: []burst.StartSpec{loopSpec()}})
	if !srv.burst.closed {
		t.Error("the state would not say that this version can't make VMs")
	}
	if n := asked.Load(); n != 0 || len(srv.burst.samples) != 0 || e.states() != "idle" {
		t.Errorf("%d requests, %d samples, rows %s", n, len(srv.burst.samples), e.states())
	}

	// What each package may be used for, by file. Everything else fails.
	const module = "github.com/agent-grid/agentsmith/internal/"
	allowed := map[string][]string{
		"burst/azure internal/server/burst_clients.go":     {"Config", "New"},
		"burst/azure internal/server/burst.go":             {"Config", "DefaultVMSize"},
		"burst/ghrunners internal/server/burst_clients.go": {"New"},
		"azurepower internal/server/scaler_azure.go": {"Config", "New", "VM", "Error", "Power", "Running", "Starting", "Stopping", "Deallocated", "Stopped", "Unknown",
			"CodeCredential", "CodeForbidden", "CodeNotFound", "CodeInvalid", "CodeUnavailable", "CodeRateLimited", "CodeLocked",
			"StopAnswer", "OperationState", "OperationSucceeded", "OperationFailed", "OperationOpen", // what became of one stop
			"Schedule",   // the answer of a read: when Azure itself turns a VM off
			"ValidVMID"}, // the form of an id, without a request
		// The keeper (SPEC.md §3.12) reads, signs in and moves shutdown times. It can't start or stop a machine.
		"azurepower internal/keeper/azure.go": {"VM", "Config", "New", "ValidVMID", "Running", "Starting", "Deallocated", "Unknown", "Schedule", "Error", "CodeNotFound",
			"ManagementURL", "ScheduleURL", "ParseSchedule"}, // it alone moves shutdown times,
		// A program apart from the server: nothing else reaches its right to set labels.
		"keeper cmd/agentsmith/main.go": {"Main"},
	}
	// The scaler reads every runner right before it acts, and who may use their
	// groups while a machine is held before its stop. It changes none.
	orgReads := map[string][]string{"internal/server/scaler_act.go": {"OrgRunners"}, "internal/server/stop_hold_read.go": {"OrgRunnerGroups", "RunnerGroupRepos"}}
	// Besides internal/burst/azure/, the one file that may name Azure's hosts.
	const powerHosts = "internal/azurepower/azurepower.go"
	// Who may name an organization's path, and how often. The poller's reads of
	// runner groups are older than burst and have their own functions.
	const orgFile, groupFile = "internal/github/orgrunners.go", "internal/github/runnergroups.go"
	orgPaths := map[string]int{orgFile: 1, groupFile: 1, "internal/server/runnergroups_poll.go": 1,
		"internal/keeper/github.go": 3} // the four requests of its TestCalls
	groupFuncs := []string{"runnerGroupEndpoint", "RunnerGroups", "RunnerGroupMembers"}
	root, files := filepath.Join("..", ".."), 0
	var orgCalls []string // every function of that file, under whatever name
	org, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, filepath.FromSlash(orgFile)), nil, 0)
	e.ok(err)
	for _, d := range org.Decls {
		if f, ok := d.(*ast.FuncDecl); ok {
			orgCalls = append(orgCalls, f.Name.Name)
		}
	}
	if !slices.Contains(orgCalls, "DeleteOrgRunner") {
		t.Fatalf("organization calls: %v", orgCalls)
	}
	e.ok(filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || d.Name() == "testdata"):
			return fs.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		files++
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		uses := map[string][]string{} // the name an import has here → what may be used of it
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			pkg, ours := strings.CutPrefix(p, module)
			if !ours || pkg != "burst/azure" && pkg != "burst/ghrunners" && pkg != "azurepower" && pkg != "keeper" {
				continue
			}
			may := allowed[pkg+" "+rel]
			if may == nil || im.Name != nil {
				t.Errorf("%s imports %s: only the files listed in allowed may, under its own name", rel, pkg)
			}
			uses[filepath.Base(pkg)] = may
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && uses[id.Name] != nil && !slices.Contains(uses[id.Name], x.Sel.Name) {
					t.Errorf("%s uses %s.%s", rel, id.Name, x.Sel.Name)
				}
				if slices.Contains(orgCalls, x.Sel.Name) && !strings.HasPrefix(rel, "internal/burst/ghrunners/") && rel != orgFile && !slices.Contains(orgReads[rel], x.Sel.Name) {
					t.Errorf("%s calls %s", rel, x.Sel.Name)
				}
				// The tokens themselves are for the keeper only.
				if (x.Sel.Name == "ManagementToken" || x.Sel.Name == "VaultToken") && rel != "internal/keeper/azure.go" {
					t.Errorf("%s calls %s", rel, x.Sel.Name)
				}
				if x.Sel.Name == "runnerGroupEndpoint" && rel != groupFile && rel != orgFile {
					t.Errorf("%s calls %s", rel, x.Sel.Name)
				}
			case *ast.BasicLit:
				if (strings.Contains(x.Value, "management.azure.com") || strings.Contains(x.Value, "login.microsoftonline.com")) && !strings.HasPrefix(rel, "internal/burst/azure/") && rel != powerHosts {
					t.Errorf("%s names Azure's host", rel)
				}
				if x.Kind == token.STRING && strings.Contains(x.Value, "orgs/") {
					if orgPaths[rel]--; orgPaths[rel] < 0 {
						t.Errorf("%s names an organization's path: %s", rel, x.Value)
					}
				}
			case *ast.FuncDecl:
				if rel == "internal/server/burst_clients.go" && x.Name.Name != "openBurst" || rel == groupFile && !slices.Contains(groupFuncs, x.Name.Name) {
					t.Errorf("%s has the function %s", rel, x.Name.Name)
				}
			case *ast.GenDecl:
				if rel == "internal/server/burst_clients.go" && x.Tok == token.VAR && slices.Contains(f.Decls, ast.Decl(x)) {
					t.Errorf("%s has a variable, which could hold a client", rel)
				}
			}
			return true
		})
		return nil
	}))
	if files < 100 {
		t.Errorf("only %d files were read", files)
	}
}

// Each row of the table "The loops": what runs, and whether a wanted VM starts.
func TestBurstLoopStates(t *testing.T) {
	clear := func(key string) func(*loopEnv) {
		return func(e *loopEnv) { e.ok(e.st.PutSecret(e.t.Context(), key, "")) }
	}
	for name, tc := range map[string]struct {
		mode         string
		set          func(*loopEnv)
		runs, starts bool
	}{
		"no Azure settings":   {api.BurstOn, func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.Azure = nil }) }, false, false},
		"no client secret":    {api.BurstOn, clear(store.SecretBurstAzure), false, false},
		"no GitHub token":     {api.BurstOn, clear(store.SecretBurstGitHub), false, false},
		"off":                 {api.BurstOff, nil, true, false},
		"dry run":             {api.BurstDryRun, nil, true, false},
		"on":                  {api.BurstOn, nil, true, true},
		"sync paused":         {api.BurstOn, func(e *loopEnv) { e.synced(func(g *api.GitHubStatus) { g.PauseReason = "rate_limit" }) }, true, false},
		"request cap reached": {api.BurstOn, func(e *loopEnv) { e.synced(func(g *api.GitHubStatus) { g.PauseReason = api.GitHubPauseBudget }) }, true, false},
		"reserve reached":     {api.BurstOn, func(e *loopEnv) { e.synced(func(g *api.GitHubStatus) { g.PauseReason = api.GitHubPauseReserve }) }, true, false},
		"sync outdated":       {api.BurstOn, func(e *loopEnv) { e.advance(time.Hour) }, true, false},
		// Current for the pages, which allow for a slowed sync; burst does not.
		"sync slowed": {api.BurstOn, func(e *loopEnv) {
			until := e.now().Add(14 * time.Minute)
			e.synced(func(g *api.GitHubStatus) { g.CurrentUntil = &until })
			e.advance(10 * time.Minute)
		}, true, false},
		"cap 0": {api.BurstOn, func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.MaxVMs = 0 }) }, true, false},
		"repository unwatched": {api.BurstOn, func(e *loopEnv) {
			e.ok(e.st.PutSetting(e.t.Context(), store.SettingWatchedRepos, []string{"acme/api"}))
		}, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLoopEnv(t, tc.mode)
			// Past its end time, so a pass deletes it in every mode.
			old := e.row(burst.Busy, func(r *burst.Row) { r.ExpiresAt = e.now() })
			if tc.set != nil {
				tc.set(e)
			}
			e.srv.reapBurst(t.Context())
			if got := e.out.lists == 1 && e.out.orgs["acme"]; got != tc.runs {
				t.Errorf("reaper ran: %v", got)
			}
			e.srv.passBurst(t.Context())
			if got := slices.Contains(e.out.did, "delete "+old.Name) && e.states() == "deleting expired"; got != tc.runs {
				t.Errorf("pass ran: %v; %s", got, e.states())
			}
			e.evaluate()
			if got := slices.Contains(e.out.did, "create"); got != tc.starts {
				t.Errorf("started: %v; %v", got, e.out.did)
			}
			// Only an evaluation judges, so it ran if it gave an outcome.
			rows, err := e.st.BurstVMsSince(t.Context(), time.Unix(0, 0))
			if e.ok(err); (rows[0].Outcome != "") != tc.runs {
				t.Errorf("evaluated: %q", rows[0].Outcome)
			}
		})
	}
}

// New settings or credentials hold from the next run on; without a change the
// clients stay, and with them the Azure token.
func TestBurstClientsFollowSettings(t *testing.T) {
	e := newLoopEnv(t, api.BurstDryRun)
	e.ok(e.st.PutState(t.Context(), stateBurstInstall, ""))
	e.srv.passBurst(t.Context())
	e.srv.reapBurst(t.Context())
	if len(e.out.opened) != 1 {
		t.Fatalf("opened %d times", len(e.out.opened))
	}
	e.ok(e.st.SetBurstCredential(t.Context(), store.SecretBurstAzure, "fake-new", store.ActorCLI, e.now()))
	e.srv.passBurst(t.Context())
	e.store(func(b *api.BurstSettings) { b.Azure.VMSize = "Standard_D4ads_v6" })
	next := &outside{vms: map[string]burst.VM{}, runners: map[string]burst.Runner{}, orgs: map[string]bool{}}
	e.srv.burst.open = func(base string, a burstAccess) (*burstClients, error) {
		_, _ = e.out.open(base, a)
		return next.open(base, a)
	}
	e.srv.reapBurst(t.Context())
	o := e.out.opened
	if len(o) != 3 || o[1].azureSecret != "fake-new" || o[2].azure.VMSize != "Standard_D4ads_v6" {
		t.Fatalf("opened %d times", len(o))
	}
	if next.lists != 1 || e.out.lists != 1 {
		t.Errorf("lists: %d with the new clients, %d with the old", next.lists, e.out.lists)
	}
	// The installation id is made once and kept.
	if o[0].install == "" || o[0].install != o[2].install || o[0].install != e.srv.burst.engine.Install {
		t.Errorf("installation ids %q %q %q", o[0].install, o[2].install, e.srv.burst.engine.Install)
	}
}

// An answer to a call from before the clients were replaced still pauses, unless
// the credential or the account that it is about was replaced.
func TestBurstLateAnswers(t *testing.T) {
	quota := &burst.CloudError{Code: burst.CloudQuota, Definite: true}
	refused := &burst.CloudError{Code: burst.CloudCredential, Definite: true}
	secret := func(key, value string) func(*loopEnv) {
		return func(e *loopEnv) { e.ok(e.st.PutSecret(e.t.Context(), key, value)) }
	}
	azure := func(edit func(*api.AzureSettings)) func(*loopEnv) {
		return func(e *loopEnv) { e.store(func(b *api.BurstSettings) { edit(b.Azure) }) }
	}
	newSecret, newToken := secret(store.SecretBurstAzure, "fake-new"), secret(store.SecretBurstGitHub, "fake-new")
	size := azure(func(a *api.AzureSettings) { a.VMSize = "Standard_D4ads_v6" })
	account := azure(func(a *api.AzureSettings) { a.ClientID = otherUUID })
	for name, tc := range map[string]struct {
		call   string
		err    error
		change func(*loopEnv)
		want   string
	}{
		"quota, new GitHub token":         {"create", quota, newToken, burst.PauseQuota},
		"quota, new size":                 {"create", quota, size, burst.PauseQuota},
		"quota, new Azure secret":         {"create", quota, newSecret, burst.PauseQuota},
		"quota, new account":              {"create", quota, account, ""},
		"Azure refuses, new GitHub token": {"delete", refused, newToken, burst.PauseCredential},
		"Azure refuses, new size":         {"delete", refused, size, burst.PauseCredential},
		"Azure refuses, new Azure secret": {"delete", refused, newSecret, ""},
		"Azure refuses, new account":      {"delete", refused, account, ""},
		"Azure refuses, same secret again": {"delete", refused, func(e *loopEnv) {
			secret(store.SecretBurstAzure, "")(e)
			e.srv.passBurst(t.Context())
			secret(store.SecretBurstAzure, "fake-"+store.SecretBurstAzure)(e)
		}, burst.PauseCredential},
		"GitHub refuses, new Azure secret": {"runners", burst.ErrRunnerCredential, newSecret, burst.PauseCredential},
		"GitHub refuses, new GitHub token": {"runners", burst.ErrRunnerCredential, newToken, ""},
		"group check, new Azure secret":    {"check", burst.ErrRunnerCredential, newSecret, burst.PauseCredential},
		"group check, new GitHub token":    {"check", burst.ErrRunnerCredential, newToken, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLoopEnv(t, api.BurstOn)
			orphan := burst.VMName(testInstall, burst.NewRowID())
			e.out.vms[orphan] = burst.VM{Name: orphan}
			asked := 0
			e.out.fail = func(call string) error {
				if call != tc.call || asked > 0 {
					return nil
				}
				asked++
				before := len(e.out.opened)
				tc.change(e)
				if ready, err := e.srv.burstReady(t.Context()); !ready || err != nil || len(e.out.opened) != before+1 {
					t.Errorf("no new clients: %v %v", ready, err)
				}
				return tc.err
			}
			if tc.call == "create" || tc.call == "check" {
				e.evaluate()
			} else {
				e.srv.reapBurst(t.Context())
			}
			if p, err := e.srv.burst.engine.PauseState(t.Context()); err != nil || asked != 1 || p.Reason != tc.want {
				t.Errorf("asked %d times, paused by %q, want %q; %v", asked, p.Reason, tc.want, err)
			}
			if tc.want != "" {
				return
			}
			// The clients in use now still pause.
			e.out.fail = func(call string) error {
				if call == tc.call {
					return tc.err
				}
				return nil
			}
			e.out.vms[orphan] = burst.VM{Name: orphan}
			for range 2 { // the first judges the start that failed, and its pool waits
				e.advance(time.Hour)
				e.synced(func(*api.GitHubStatus) {})
				if tc.call == "create" || tc.call == "check" {
					e.evaluate()
				} else {
					e.srv.reapBurst(t.Context())
				}
			}
			now := burst.PauseCredential
			if tc.err == quota {
				now = burst.PauseQuota
			}
			if p, err := e.srv.burst.engine.PauseState(t.Context()); err != nil || p.Reason != now {
				t.Errorf("the new clients: paused by %q, want %q; %v", p.Reason, now, err)
			}
		})
	}
}

// The loops run from the start, never in the demo or a development server, and
// stopping the server ends a call that is under way.
func TestBurstLoopsStartAndStop(t *testing.T) {
	for _, tc := range []struct {
		demo, dev bool
		want      bool
	}{{false, false, true}, {true, false, false}, {false, true, false}} {
		e := newLoopEnv(t, api.BurstOff)
		e.srv.Cfg.Demo, e.srv.Cfg.Dev = tc.demo, tc.dev
		orphan := burst.VMName(testInstall, burst.NewRowID())
		e.out.vms[orphan] = burst.VM{Name: orphan}
		ctx, stop := context.WithCancel(t.Context())
		defer func() { stop(); e.srv.Wait() }() // also when a check stops the test
		listing := make(chan struct{})
		if tc.want {
			e.out.onList = func(ctx context.Context) { close(listing); <-ctx.Done(); e.out.err = ctx.Err() }
			e.srv.startBurst(ctx)
			select {
			case <-listing:
			case <-time.After(30 * time.Second):
				t.Fatal("the reaper does not run")
			}
			e.srv.burst.samples <- burst.Sample{} // the third loop takes it, or this buffer keeps it
		} else {
			e.out.onList = func(context.Context) { close(listing) }
			e.srv.startBurst(ctx)
			none := make(chan struct{})
			go func() { e.srv.Wait(); close(none) }() // returns at once when no loop runs
			select {
			case <-none:
			case <-listing:
			}
		}
		stop()
		e.srv.Wait()
		if got := e.out.lists == 1; got != tc.want {
			t.Errorf("%+v: %d lists", tc, e.out.lists)
		}
	}
}

// Start starts each loop, and each runs again: the pass every minute, the
// reaper every five, the evaluation for each sample.
func TestBurstLoopsRepeat(t *testing.T) {
	e := newLoopEnv(t, api.BurstOff)
	hub := testutil.NewServer(t, http.NotFoundHandler())
	defer hub.Close()
	e.srv.jobs.githubBase = hub.URL
	e.ok(e.st.PutSecret(t.Context(), store.SecretGitHubToken, "")) // the poller has nothing to do
	ticks := map[time.Duration]chan time.Time{time.Minute: make(chan time.Time), 5 * time.Minute: make(chan time.Time)}
	e.srv.burst.ticks = func(d time.Duration) (<-chan time.Time, func()) {
		if ticks[d] == nil {
			t.Errorf("a loop runs every %v", d)
		}
		return ticks[d], func() {}
	}
	var at time.Time
	sample := func() burst.Sample { at = at.Add(time.Second); return burst.Sample{At: at, SyncedAt: at} }
	// A loop takes the next one only when it is done with the one before, so
	// after two more, one whole run came after whatever was set up.
	again := func(what string, send func(late <-chan time.Time) bool) {
		t.Helper()
		late := time.After(30 * time.Second)
		for range 2 {
			if !send(late) {
				t.Fatalf("%s does not run again", what)
			}
		}
	}
	tick := func(d time.Duration) func(<-chan time.Time) bool {
		return func(late <-chan time.Time) bool {
			select {
			case ticks[d] <- time.Time{}:
				return true
			case <-late:
				return false
			}
		}
	}
	at = e.now().Add(time.Minute)
	ctx, stop := context.WithCancel(t.Context())
	defer func() { stop(); e.srv.Wait() }()
	e.srv.Start(ctx)
	for round := range 2 {
		old := e.row(burst.Deleting, func(r *burst.Row) { r.EndReason, r.SentAt, r.RunnerID = burst.EndIdle, time.Time{}, 0 })
		again("the evaluation", func(late <-chan time.Time) bool {
			for range 2 { // the buffer holds one
				select {
				case e.srv.burst.samples <- sample():
				case <-late:
					return false
				}
			}
			return true
		})
		rows, err := e.st.BurstVMsSince(t.Context(), time.Unix(0, 0))
		e.ok(err)
		if i := slices.IndexFunc(rows, func(r burst.Row) bool { return r.ID == old.ID }); rows[i].Outcome == "" {
			t.Errorf("round %d: no outcome", round)
		}
		late := e.row(burst.Busy, func(r *burst.Row) { r.ExpiresAt = e.now() })
		again("the pass", tick(time.Minute))
		rows, err = e.st.BurstVMsSince(t.Context(), time.Unix(0, 0))
		e.ok(err)
		// The reaper changes no row.
		if i := slices.IndexFunc(rows, func(r burst.Row) bool { return r.ID == late.ID }); rows[i].EndReason != burst.EndExpired {
			t.Errorf("round %d: the row past its end time is %s", round, rows[i].State)
		}
		orphan := burst.VMName(testInstall, burst.NewRowID())
		e.out.mu.Lock()
		e.out.vms[orphan] = burst.VM{Name: orphan} // the pass looks only at rows
		e.out.mu.Unlock()
		again("the reaper", tick(5*time.Minute))
		e.out.mu.Lock()
		if _, there := e.out.vms[orphan]; there {
			t.Errorf("round %d: the VM without a row is still there", round)
		}
		e.out.mu.Unlock()
	}
}

// A sync that failed or was paused leaves no sample.
func TestBurstNoSampleWithoutSync(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		header map[string]string
		pause  string
	}{
		"failed":      {http.StatusInternalServerError, nil, ""},
		"rate limit":  {http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "4102444800"}, "github_retry"},
		"request cap": {0, nil, api.GitHubPauseBudget},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLoopEnv(t, api.BurstOn)
			hub := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.header {
					w.Header().Set(k, v)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				testJSON(t, w, github.Repo{DefaultBranch: "main"})
			}))
			defer hub.Close()
			e.srv.jobs.githubBase = hub.URL
			if tc.status == 0 {
				e.srv.jobs.requestLimit = 1
			}
			_, _ = e.srv.pollCycle(t.Context())
			gh, err := e.st.JobGitHubStatus(t.Context())
			if e.ok(err); gh.LastError == "" || gh.PauseReason != tc.pause {
				t.Fatalf("status %+v", gh)
			}
			if n := len(e.srv.burst.samples); n != 0 {
				t.Error("a sample was handed over")
			}
		})
	}
}

// While what is stored can't be read, end times and the reaper go on with the
// clients there are; nothing is judged or started.
func TestBurstUnreadableSettings(t *testing.T) {
	for name, hide := range map[string]string{
		"settings":    `UPDATE settings SET value_json = 'broken' WHERE key = 'burst'`,
		"credentials": `ALTER TABLE secrets RENAME TO hidden`,
	} {
		for _, had := range []string{"clients", "no clients", "a credential that was removed"} {
			t.Run(name+", "+had, func(t *testing.T) {
				e := newLoopEnv(t, api.BurstOn)
				if had != "no clients" {
					e.srv.passBurst(t.Context())
				}
				if had == "a credential that was removed" {
					e.ok(e.st.PutSecret(t.Context(), store.SecretBurstGitHub, ""))
					e.srv.passBurst(t.Context())
				}
				old := e.row(burst.Busy, func(r *burst.Row) { r.ExpiresAt = e.now() })
				if _, err := e.st.DB.Exec(hide); err != nil {
					t.Fatal(err)
				}
				logs := e.captureLogs()
				want := had == "clients"
				e.srv.passBurst(t.Context())
				if got := e.states() == "deleting expired"; got != want { // the reaper changes no row
					t.Errorf("the pass ran: %v; %s", got, e.states())
				}
				e.srv.reapBurst(t.Context())
				e.evaluate()
				if rows, err := e.st.BurstVMsSince(t.Context(), time.Unix(0, 0)); err != nil || rows[0].Outcome != "" {
					t.Errorf("judged: %v, %v", rows, err)
				}
				if e.out.lists > 0 != want || slices.Contains(e.out.did, "delete "+old.Name) != want || slices.Contains(e.out.did, "create") {
					t.Errorf("%d lists, did %v", e.out.lists, e.out.did)
				}
				if s := logs.String(); !strings.Contains(s, "pass failed") { // the others say the same
					t.Errorf("log: %s", s)
				}
			})
		}
	}
}

// A new process on the same database takes up a VM in every state.
func TestBurstRestart(t *testing.T) {
	never := func(r *burst.Row) { r.SentAt, r.AnsweredAt, r.FreeSince = time.Time{}, time.Time{}, time.Time{} }
	for name, tc := range map[string]struct {
		state  burst.State
		edit   func(*burst.Row)
		runner *burst.Runner
		want   string
	}{
		"planned":              {burst.Planned, func(r *burst.Row) { never(r); r.RunnerID = 0 }, nil, "deleting restart"},
		"creating, not sent":   {burst.Creating, never, &burst.Runner{}, "deleting restart"},
		"creating, sent":       {burst.Creating, func(r *burst.Row) { r.AnsweredAt = time.Time{} }, &burst.Runner{}, "booting"},
		"booting":              {burst.Booting, nil, &burst.Runner{Online: true}, "idle"},
		"idle":                 {burst.Idle, nil, &burst.Runner{Online: true, Busy: true}, "busy"},
		"busy":                 {burst.Busy, func(r *burst.Row) { r.RanJob = true }, nil, "deleting done"},
		"deleting":             {burst.Deleting, func(r *burst.Row) { r.EndReason = burst.EndDone }, nil, "deleted done"},
		"deleted, VM is there": {burst.Deleted, func(r *burst.Row) { r.EndReason, r.DeletedAt = burst.EndDone, r.StateAt }, nil, "deleted done"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLoopEnv(t, api.BurstOn)
			r := e.row(tc.state, tc.edit)
			if tc.runner != nil {
				tc.runner.ID, tc.runner.Name = 1, r.Name
				e.out.runners[r.Name] = *tc.runner
			}
			srv, err := New(e.srv.Cfg, e.st, nil)
			e.ok(err)
			srv.Now, srv.burst.open = e.now, e.out.open
			srv.reapBurst(t.Context())
			srv.passBurst(t.Context())
			if got := e.states(); got != tc.want {
				t.Fatalf("%s, want %s", got, tc.want)
			}
			if _, there := e.out.vms[r.Name]; there != slices.Contains([]string{"booting", "idle", "busy"}, tc.want) {
				t.Errorf("the VM is there: %v", there)
			}
		})
	}
}

// Between the last check and the row the account and the credentials can still
// change; then no VM starts.
func TestBurstStartOnlyForTheSameAccount(t *testing.T) {
	for name, change := range map[string]func(*loopEnv){
		"subscription": func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.Azure.SubscriptionID = otherUUID }) },
		"no Azure":     func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.Azure = nil }) },
		"credential": func(e *loopEnv) {
			if _, err := e.st.ClearBurstCredential(e.t.Context(), store.SecretBurstGitHub, store.ActorCLI, e.now()); err != nil {
				e.t.Error(err)
			}
		},
		"": func(*loopEnv) {},
	} {
		e := newLoopEnv(t, api.BurstOn)
		e.out.onCheck = func() { change(e) }
		e.evaluate()
		if want := name == ""; (e.states() != "") != want || slices.Contains(e.out.did, "create") != want || (len(e.out.runners) == 1) != want {
			t.Errorf("%q: rows %q, did %v", name, e.states(), e.out.did)
		}
	}
}

// A VM that only the cloud's list knows keeps the credentials and the account,
// for the command line too, until a later list lacks it.
func TestBurstLastListKeepsCredentials(t *testing.T) {
	e := newLoopEnv(t, api.BurstOff)
	clearing := func() error {
		_, err := e.st.ClearBurstCredential(t.Context(), store.SecretBurstAzure, store.ActorCLI, e.now())
		return err
	}
	move := func(id string) int {
		b := e.fields(nil)
		b["azure"].(map[string]any)["client_id"] = id
		code, _ := e.patch(b, nil)
		return code
	}
	orphan := burst.VMName(testInstall, burst.NewRowID())
	e.out.vms[orphan] = burst.VM{Name: orphan}
	e.srv.reapBurst(t.Context()) // finds it and deletes it
	if err := clearing(); !errors.Is(err, store.ErrBurstVMsExist) {
		t.Errorf("clear: %v", err)
	}
	if code := move(otherUUID); code != http.StatusConflict {
		t.Errorf("another account: %d", code)
	}
	e.out.err = &burst.CloudError{Code: burst.CloudUnavailable} // this list says nothing
	e.srv.reapBurst(t.Context())
	if err := clearing(); !errors.Is(err, store.ErrBurstVMsExist) {
		t.Errorf("clear after a failed list: %v", err)
	}
	e.out.err = nil
	e.out.vms["someone-elses"] = burst.VM{Name: "someone-elses"}
	e.srv.reapBurst(t.Context())
	if code := move(otherUUID); code != http.StatusOK {
		t.Errorf("another account when none is left: %d", code)
	}
	e.ok(clearing())
}

// The list holds from the moment it was read, and a run stays in the account
// that it listed, also when that changes under it.
func TestBurstAccountDuringReaper(t *testing.T) {
	setup := func() (*loopEnv, *outside, string, func() int) {
		e := newLoopEnv(t, api.BurstOff)
		next := &outside{vms: map[string]burst.VM{}, runners: map[string]burst.Runner{}, orgs: map[string]bool{}}
		orphan := burst.VMName(testInstall, burst.NewRowID())
		e.out.vms[orphan] = burst.VM{Name: orphan}
		return e, next, orphan, func() int {
			b := e.fields(nil)
			b["azure"].(map[string]any)["client_id"] = otherUUID
			code, _ := e.patch(b, nil)
			return code
		}
	}
	e, _, _, move := setup()
	asked := false
	e.out.onDrop = func() {
		asked = true
		if _, err := e.st.ClearBurstCredential(t.Context(), store.SecretBurstAzure, store.ActorCLI, e.now()); !errors.Is(err, store.ErrBurstVMsExist) {
			t.Errorf("clear during the delete: %v", err)
		}
		if code := move(); code != http.StatusConflict {
			t.Errorf("another account during the delete: %d", code)
		}
	}
	e.srv.reapBurst(t.Context())
	if !asked || len(e.out.vms) != 0 {
		t.Errorf("not deleted: %v", e.out.did)
	}

	// The one moment that is left: after the list, before it is stored.
	e, next, orphan, move := setup()
	e.out.onList = func(context.Context) {
		if code := move(); code != http.StatusOK {
			t.Errorf("another account: %d", code)
		}
		e.srv.burst.open = next.open
		if ready, err := e.srv.burstReady(t.Context()); !ready || err != nil { // as the next pass does
			t.Errorf("%v %v", ready, err)
		}
	}
	e.srv.reapBurst(t.Context())
	if !slices.Equal(e.out.did, []string{"delete " + orphan}) || len(next.did) != 0 || next.lists != 0 {
		t.Errorf("did %v, in the new account %v", e.out.did, next.did)
	}
}

// waitingHub is a GitHub with one open run in acme/web: one job waits and one
// runs on runner 1. Only the first listing of recent runs names it: after that
// it is read by id, in its turn. The poller asks this GitHub, and is told how
// many requests remain. It returns how often the jobs were read.
func (e *loopEnv) waitingHub(created time.Time, remaining *int) (*httptest.Server, *atomic.Int32) {
	runner, reads := int64(1), &atomic.Int32{}
	run := github.Run{ID: 11, Name: "CI", Event: "push", Branch: "main", Created: created, Updated: created, Status: "in_progress", Attempt: 1}
	listed := []github.Run{run}
	hub := testutil.NewServer(e.t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(*remaining))
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(e.now().Add(50*time.Minute).Unix(), 10))
		switch r.URL.Path {
		case "/repos/acme/web":
			testJSON(e.t, w, github.Repo{DefaultBranch: "main"})
		case "/repos/acme/web/actions/runs":
			testJSON(e.t, w, map[string]any{"workflow_runs": listed})
			listed = []github.Run{}
		case "/repos/acme/web/actions/runs/11":
			testJSON(e.t, w, run)
		case "/repos/acme/web/actions/runs/11/jobs":
			reads.Add(1)
			e.advance(20 * time.Second) // the sync takes a while
			testJSON(e.t, w, map[string]any{"jobs": []github.Job{
				{ID: 21, Attempt: 1, Name: "waits", Status: "queued", Created: created, Labels: []string{"self-hosted", "big"}},
				{ID: 22, Attempt: 1, Name: "ran", Status: "in_progress", Created: created, Started: &created, RunnerID: &runner, Labels: []string{"self-hosted", "big"}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	e.srv.jobs.githubBase = hub.URL
	return hub, reads
}

// The sample says when the sync began, which pools have an overdue job and
// which runners jobs name, in every mode; the newest one waits for the loop.
func TestBurstSampleFromSync(t *testing.T) {
	for _, mode := range []string{api.BurstOff, api.BurstDryRun, api.BurstOn} {
		e := newLoopEnv(t, mode)
		began := e.now().UTC()
		created := began.Add(-time.Hour)
		e.row(burst.Deleting, func(r *burst.Row) { r.EndReason = burst.EndIdle; r.StateAt = began.Add(-time.Minute) })
		remaining := 4200
		hub, _ := e.waitingHub(created, &remaining)
		e.srv.burst.samples <- burst.Sample{} // an older one that nobody took
		_, err := e.srv.pollCycle(t.Context())
		hub.Close()
		e.ok(err)
		smp := <-e.srv.burst.samples
		if !smp.SyncedAt.Equal(began) || !smp.At.After(began) || len(smp.Wanted) != 0 {
			t.Errorf("%s: at %v, synced %v (began %v), wanted %d", mode, smp.At, smp.SyncedAt, began, len(smp.Wanted))
		}
		row := burst.Row{Org: "acme", Group: "ci", Labels: loopSpec().Labels}
		if len(smp.Overdue) != 1 || smp.Overdue[0].Key() != row.Pool().Key() {
			t.Errorf("%s: overdue %+v", mode, smp.Overdue)
		}
		// No VM is meant for a public repository, so its waiting job makes no VM
		// a failed one. A reading that is broken says nothing.
		e.ok(e.st.PutState(t.Context(), stateRepoVisibility, map[string]repoVisibility{"acme/web": {true, e.now()}}))
		public, err := e.srv.burstSample(t.Context(), smp.At)
		if err != nil || len(public.Overdue) != 0 {
			t.Errorf("%s: public: overdue %+v, %v", mode, public.Overdue, err)
		}
		breakVisibility(t, e.testEnv, brokenVisibility[0])
		if broken, err := e.srv.burstSample(t.Context(), smp.At); err != nil || len(broken.Overdue) != 1 {
			t.Errorf("%s: broken: overdue %+v, %v", mode, broken.Overdue, err)
		}
		if !slices.Equal(smp.Ran, []burst.RunnerRef{{Org: "acme", ID: 1}}) {
			t.Errorf("%s: ran %+v", mode, smp.Ran)
		}
		// The next sync does not read the run: its job still waits as far as
		// anybody knows, but is no evidence against a VM that may have run it.
		// The same when it pauses right after it succeeded, which makes it stale.
		e.advance(time.Minute)
		for _, pause := range []string{"", api.GitHubPauseReserve} {
			e.synced(func(g *api.GitHubStatus) { g.RecentSyncs, g.PauseReason = []time.Time{*g.LastSuccessAt, began}, pause })
			gh, err := e.st.JobGitHubStatus(t.Context())
			e.ok(err)
			q, err := e.srv.queue(t.Context(), e.now(), gh)
			e.ok(err)
			queued := q.Ready
			smp, err = e.srv.burstSample(t.Context(), e.now())
			e.ok(err)
			if gh.Stale != (pause != "") || len(queued) != 1 || !queued[0].EarlierRead || !queued[0].ReadAt.Equal(began) || len(smp.Overdue) != 0 {
				t.Errorf("%s: read earlier, pause %q: stale %v, queued %+v, overdue %+v", mode, pause, gh.Stale, queued, smp.Overdue)
			}
		}
	}
}

// A sync at GitHub's shared reserve succeeds, reads no open run again and then
// pauses. The job an earlier sync read is no evidence then either: a VM that
// ended in between, perhaps after running it, has not failed.
func TestBurstPausedSyncFailsNoVM(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	remaining := 4200
	hub, reads := e.waitingHub(e.now().UTC().Add(-time.Hour), &remaining)
	defer hub.Close()
	_, err := e.srv.pollCycle(t.Context())
	e.ok(err)
	e.advance(time.Minute)
	vm := e.row(burst.Deleting, func(r *burst.Row) { r.EndReason, r.RunnerID = burst.EndIdle, 2 })
	e.advance(time.Minute)
	began := e.now()
	remaining = 1000
	_, err = e.srv.pollCycle(t.Context())
	e.ok(err)
	gh, err := e.st.JobGitHubStatus(t.Context())
	e.ok(err)
	if !gh.Stale || gh.PauseReason != api.GitHubPauseReserve || !gh.LastSuccessAt.Equal(began) || reads.Load() != 1 {
		t.Fatalf("not a sync that succeeded, paused and read no job: %+v, jobs read %d times", gh, reads.Load())
	}
	smp := <-e.srv.burst.samples
	e.srv.evaluateBurst(t.Context(), smp)
	rows, err := e.st.BurstVMsSince(t.Context(), time.Unix(0, 0))
	e.ok(err)
	if len(rows) != 1 || rows[0].ID != vm.ID || rows[0].Outcome != burst.OutcomeNone || len(smp.Overdue) != 0 {
		t.Errorf("overdue %+v, judged %+v", smp.Overdue, rows)
	}
}

// The group check's own polling client keeps to the dashboard's budget.
func TestBurstGroupCheckKeepsBudget(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	var asked atomic.Int32
	hub := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked.Add(1); testJSON(t, w, github.Repo{}) }))
	defer hub.Close()
	e.srv.jobs.githubBase, e.srv.jobs.requestLimit = hub.URL, 1
	if _, err := e.srv.burstReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.srv.burst.checkGroup = func(ctx context.Context, poll *github.Client, _, _ string, repos []string) (int64, error) {
		for range 3 {
			if _, err := poll.Repo(ctx, repos[0]); err != nil {
				return 0, err
			}
		}
		return 7, nil
	}
	if _, err := e.srv.checkBurstGroup(t.Context(), loopSpec()); err == nil || asked.Load() != 1 {
		t.Errorf("%v after %d requests with a cap of 1", err, asked.Load())
	}
}

// Each error is logged by itself, redacted, and again only after an hour.
func TestBurstErrorsLogged(t *testing.T) {
	e := newLoopEnv(t, api.BurstOff)
	logs := e.captureLogs()
	secret := "ghp_" + strings.Repeat("a", 36)
	one, two := errors.New("audit row of vm a"), fmt.Errorf("%w: %w", errors.New("GitHub refused"), errors.New("token "+secret))
	say := func(err error, wantLines int) {
		t.Helper()
		before := strings.Count(logs.String(), "\n")
		e.srv.logBurst(t.Context(), "pass", err)
		if n := strings.Count(logs.String(), "\n") - before; n != wantLines {
			t.Errorf("%d lines, want %d: %s", n, wantLines, logs)
		}
	}
	say(nil, 0)
	say(errors.Join(one, errors.Join(two, nil)), 2)
	if s := logs.String(); strings.Contains(s, secret) || !strings.Contains(s, "GitHub refused: token") || !strings.Contains(s, "audit row of vm a") {
		t.Errorf("log: %s", s)
	}
	e.advance(burstLogEvery - time.Second)
	say(errors.Join(one, errors.New("another")), 1)
	e.advance(time.Second)
	say(errors.Join(one, errors.New("another")), 1)
	stopped, stop := context.WithCancel(t.Context())
	stop()
	e.srv.logBurst(stopped, "pass", fmt.Errorf("list: %w", context.Canceled))
	say(nil, 0)
	if strings.Contains(logs.String(), "list:") {
		t.Error("stopping the server is logged as an error")
	}

	// Every way in logs what it returns.
	for name, run := range map[string]func(){
		"pass":       func() { e.srv.passBurst(t.Context()) },
		"reaper":     func() { e.srv.reapBurst(t.Context()) },
		"evaluation": e.evaluate,
		"delete all": func() { e.deleteAll(); e.srv.Wait() },
	} {
		clear(e.srv.burst.logged)
		e.hideVMs()
		before := len(logs.String())
		run()
		if s := logs.String()[before:]; !strings.Contains(s, "on-demand VMs: "+name+" failed") || !strings.Contains(s, "burst_vms") {
			t.Errorf("%s: %q", name, s)
		}
		if _, err := e.st.DB.Exec(`ALTER TABLE hidden RENAME TO burst_vms`); err != nil {
			t.Fatal(err)
		}
	}
}

// Delete all belongs to the server, not to the request, and what the reaper
// could not finish is kept for the attention list.
func TestBurstDeleteAllAndAttention(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	r := e.row(burst.Busy, nil)
	e.deleteAll()
	e.srv.Wait()
	if e.out.last == nil || e.out.last.Value(http.ServerContextKey) != nil {
		t.Error("the deletes end with the request")
	}
	p, err := e.srv.burst.engine.PauseState(t.Context())
	if e.ok(err); p.Reason != burst.PauseDeleteAll || !slices.Contains(e.out.did, "delete "+r.Name) || e.states() != "deleting delete_all" {
		t.Errorf("paused %q, did %v, %s", p.Reason, e.out.did, e.states())
	}
	e.out.err = &burst.CloudError{Code: burst.CloudUnavailable}
	e.srv.reapBurst(t.Context())
	e.advance(31 * time.Minute)
	e.srv.reapBurst(t.Context())
	if a := e.srv.burst.attention; !slices.ContainsFunc(a, func(a burst.Attention) bool { return a.Kind == burst.KindVMList }) {
		t.Errorf("attention %+v", a)
	}
}
