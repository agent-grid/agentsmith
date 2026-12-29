//go:build !windows

package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// fakePower is Azure with the two machines of a scalerFixture.
type fakePower struct {
	starts time.Time // of the certificate
	ends   time.Time // of the certificate
	mu     sync.Mutex
	vm     map[string]azureVM
	clock  map[string]azureSchedule // the shutdown time
	fail   map[string]error         // by call, "read", "schedule", "start" or "deallocate"
	failVM map[string]error         // the read of one VM's shutdown time
	sent   []string                 // "start 1", "deallocate 2"
	quiet  bool                     // a start or stop is accepted and does nothing
	during func(call string)        // while a call runs

	beforePost func() error // sign-in after a successful power read

	operation string // the reference that an accepted stop gets
	state     azureOperation
	over      time.Time
}

func (p *fakePower) name(id string) string { return id[strings.LastIndex(id, "vm-")+3:] }

func (p *fakePower) Read(ctx context.Context, id string) (azureVM, error) {
	p.mu.Lock()
	during := p.during
	err, vm := p.fail["read"], p.vm[id]
	p.mu.Unlock()
	if during != nil {
		during("read " + p.name(id))
	}
	return vm, err
}

func (p *fakePower) Schedule(_ context.Context, id string) (azureSchedule, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.clock[id], cmp.Or(p.failVM[id], p.fail["schedule"])
}

func (p *fakePower) act(call, id string, power azurePowerState, dispatched func()) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if dispatched != nil {
		dispatched()
	}
	p.sent = append(p.sent, call+" "+p.name(id))
	err := p.fail[call]
	var pe *azureError
	if !p.quiet && (err == nil || errors.As(err, &pe) && !pe.Definite) {
		vm := p.vm[id]
		vm.Power = power
		p.vm[id] = vm
	}
	return err
}

func (p *fakePower) Start(_ context.Context, id string, dispatched func()) error {
	p.mu.Lock()
	signIn := p.beforePost
	p.mu.Unlock()
	if signIn != nil {
		if err := signIn(); err != nil {
			return err
		}
	}
	return p.act("start", id, vmRunning, dispatched)
}

func (p *fakePower) StartOnce(ctx context.Context, id, request string, look func() bool) azureStop {
	p.mu.Lock()
	signIn := p.beforePost
	p.mu.Unlock()
	if signIn != nil {
		if err := signIn(); err != nil {
			return azureStop{Code: powerCode(err)}
		}
	}
	if request == "" || !look() {
		return azureStop{}
	}
	err := p.act("start", id, vmRunning, nil)
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		return azureStop{Sent: true, Operation: p.operation}
	}
	var e *azureError
	return azureStop{Sent: true, Refused: errors.As(err, &e) && e.Definite, Code: powerCode(err)}
}

// DeallocateOnce: a definite failure is a refusal of this request, any other a
// lost answer.
func (p *fakePower) DeallocateOnce(_ context.Context, id, _ string, look func() bool) azureStop {
	var e *azureError
	p.mu.Lock()
	signIn, operation := p.beforePost, p.operation
	p.mu.Unlock()
	if signIn != nil {
		if err := signIn(); err != nil {
			return azureStop{Code: powerCode(err)}
		}
	}
	if !look() {
		return azureStop{}
	}
	switch err := p.act("deallocate", id, vmDeallocated, nil); {
	case err == nil:
		return azureStop{Sent: true, Operation: operation}
	case errors.As(err, &e):
		return azureStop{Sent: true, Refused: e.Definite, Code: e.Code}
	default:
		return azureStop{Sent: true, Code: azureUnavailable}
	}
}

func (p *fakePower) Operation(context.Context, string, string) (azureOperation, time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state, p.over, p.fail["operation"]
}

func (p *fakePower) CertStarts() time.Time { return p.starts }

func (p *fakePower) CertExpires() (ends time.Time) {
	p.set(func() { ends = p.ends })
	return ends
}

func (p *fakePower) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *fakePower) power(i int, state azurePowerState) {
	p.set(func() { vm := p.vm[testVM(i)]; vm.Power = state; p.vm[testVM(i)] = vm })
}

func (p *fakePower) calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.sent)
}

// liveFixture is a scalerFixture that acts: with Azure, and with a GitHub that
// answers from the fixture's runners and jobs.
type liveFixture struct {
	*scalerFixture
	az *fakePower
	mu sync.Mutex
	// runs answers for the runs that the poller reads; nil: there are none.
	runs *queueHub
	gh   struct {
		down     bool
		job      map[int64]string // status at the fresh read, else as stored
		assigned string           // runner named at the direct read
		runs     string           // status of run 1
		attempt  int              // of run 1; 0: GitHub doesn't say
		heldJob  int64            // if set, this job belongs to run 2 awaiting approval
		labels   map[int64][]string
		busy     map[int64]bool
		gone     map[int64]bool
		reads    int // of the runner list
		asked    int // all requests
		during   func()
		jobRead  func(id int64) // while a job is read directly
		stopRead func(http.ResponseWriter, *http.Request)
		noJobs   bool                                     // a job can't be read
		noRuns   bool                                     // a run can't be read
		stuck    bool                                     // a job is never answered
		hang     map[int]chan struct{}                    // reads that wait, by number
		groups   func(http.ResponseWriter, *http.Request) // answers for the runner groups
		own      map[int64]bool                           // runners with labels that GitHub gave them itself
		group    map[int64]int64                          // runners whose group the list names
		slow     func(path string) time.Duration          // how long an answer takes; nil: no time
	}
}

func newLiveFixture(t *testing.T) *liveFixture { return newLiveFixtureN(t, 2) }

func newLiveFixtureN(t *testing.T, n int) *liveFixture {
	t.Helper()
	l := &liveFixture{az: &fakePower{ends: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), vm: map[string]azureVM{}, fail: map[string]error{}}}
	for i := range n {
		l.az.vm[testVM(i)] = azureVM{Power: vmRunning, Tags: map[string]string{"Scaled": "yes"}}
	}
	l.gh.job, l.gh.labels, l.gh.busy, l.gh.gone, l.gh.runs = map[int64]string{}, map[int64][]string{}, map[int64]bool{}, map[int64]bool{}, "queued"
	var e *testEnv
	signer := newAppFake(t, func() time.Time { return e.now() })
	e = newTestEnvWith(t, func(c *Config) { c.GitHubTokenURL = signer.signer.URL })
	ts := testutil.NewServer(t, http.HandlerFunc(l.github))
	t.Cleanup(ts.Close)
	e.srv.jobs.githubBase = ts.URL
	record, err := json.Marshal(tokenURLCredential{URL: signer.signer.URL, Credential: testSignerCredential})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubTokenURL, string(record)); err != nil {
		t.Fatal(err)
	}
	e.freezeAtNoon()
	e.srv.renewAppToken(t.Context())
	e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) { return l.az, nil }
	l.scalerFixture = newScalerFixtureOn(t, e, n)
	t.Cleanup(e.srv.Wait)
	l.holdsAtOnce()
	l.live(true, true)
	return l
}

// holdsAtOnce lets every stop have a hold when it needs one, also right after
// another.
func (l *liveFixture) holdsAtOnce() {
	l.e.srv.scaler.holdOf = l.held
	l.e.srv.scaler.noHold = func(context.Context, time.Time, map[string]bool, map[string]bool) (map[string]bool, error) {
		return nil, nil
	}
}

// held is a hold for every machine at once, for the tests of all other rules.
// Nothing proves it.
func (l *liveFixture) held(ctx context.Context, machine string) (stopHold, error) {
	id, err := l.heldID(ctx, machine)
	return stopHold{id: id,
		look: func(context.Context, *github.Client) (time.Time, *holdRead, error) { return l.e.srv.Now(), nil, nil },
		check: func(context.Context, *holdRead, waitPicture, map[string][]runnerNow, *store.ScalerCheck) bool {
			return true
		},
	}, err
}

func (l *liveFixture) heldID(ctx context.Context, machine string) (int64, error) {
	st, now := l.e.st, l.e.srv.Now()
	holds, err := st.ScalerHolds(ctx)
	if err != nil {
		return 0, err
	}
	for _, h := range holds {
		if h.MachineID != machine {
			continue
		}
		if h.Phase == store.HoldWanted && now.Sub(h.Since) < store.HoldSendFor {
			return h.ID, nil
		}
		err := st.ReleaseHold(ctx, h.ID, now, "test")
		if errors.Is(err, store.ErrHoldSent) {
			return h.ID, nil // another try of the same stop
		}
		if err := errors.Join(err, st.CloseHold(ctx, h.ID, now, "")); err != nil {
			return 0, err
		}
	}
	h, err := st.AskHold(ctx, machine, l.roster(slices.Index(l.id, machine)), now, nil)
	return h.ID, err
}

// roster is machine i's runners, with the labels that GitHub lists.
func (l *liveFixture) roster(i int) []scaler.Listener {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []scaler.Listener{{Scope: l.scope(), ID: int64(101 + i), Name: l.names[i], Labels: slices.Clone(l.labels[i])}}
	if i == 0 && l.second != nil {
		out = append(out, scaler.Listener{Scope: l.scope(), ID: secondID, Name: "build-1-b", Labels: slices.Clone(l.labels[0])})
	}
	return out
}

// request is the state of the newest request to stop a machine, and its reason.
func (l *liveFixture) request() (state, reason string) {
	l.t.Helper()
	if err := l.e.st.DB.QueryRow(`SELECT state, reason FROM scaler_stops ORDER BY rowid DESC LIMIT 1`).Scan(&state, &reason); err != nil {
		l.t.Fatal(err)
	}
	return state, reason
}

// live turns stops and starts on or off, past the gates.
func (l *liveFixture) live(stop, start bool) {
	l.t.Helper()
	l.set(func(s *api.ScalerSettings) { l.setUp(s); s.StopEnabled, s.StartEnabled = stop, start })
}

func (l *liveFixture) setUp(s *api.ScalerSettings) {
	s.Tag = "scaled"
	s.Azure = api.ScalerAzure{TenantID: "00000000-0000-0000-0000-000000000002", ClientID: "00000000-0000-0000-0000-000000000003", CertFile: "/srv/cert.pem", KeyFile: "/srv/key.pem"}
	for i := range s.Machines {
		s.Machines[i].AzureID = testVM(i)
	}
}

func (l *liveFixture) github(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gh.asked++
	if l.gh.slow != nil {
		if d := l.gh.slow(r.URL.Path); d > 0 { // the others are answered meanwhile
			l.mu.Unlock()
			select {
			case <-time.After(d):
			case <-r.Context().Done():
			}
			l.mu.Lock()
		}
	}
	if l.gh.down || r.Context().Err() != nil { // nobody waits for that answer any more
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	switch p := r.URL.Path; {
	case l.gh.stopRead != nil && (strings.HasSuffix(p, "/actions/runs") || strings.Contains(p, "/actions/runs/") && strings.HasSuffix(p, "/jobs")):
		l.gh.stopRead(w, r)
	case p == "/orgs/acme/actions/runners" || p == "/repos/acme/web/actions/runners" && l.repoRunners:
		l.gh.reads++
		if hang := l.gh.hang[l.gh.reads]; hang != nil {
			l.mu.Unlock()
			select {
			case <-hang:
			case <-r.Context().Done():
			}
			l.mu.Lock()
			return
		}
		if l.gh.during != nil {
			l.gh.during()
		}
		list := []map[string]any{}
		for i, n := range l.names {
			id := int64(101 + i)
			if n == "" || l.gh.gone[id] {
				continue
			}
			status, labels := "offline", []map[string]string{}
			if l.runner[i].Online {
				status = "online"
			}
			names := l.labels[i]
			if x, ok := l.gh.labels[id]; ok {
				names = x
			}
			for _, x := range names {
				labels = append(labels, map[string]string{"name": x, "type": map[bool]string{false: "custom", true: github.OwnLabel}[l.gh.own[id]]})
			}
			list = append(list, map[string]any{"id": id, "name": n, "status": status, "busy": l.runner[i].Busy || l.gh.busy[id], "labels": labels, "runner_group_id": l.gh.group[id]})
		}
		if id := cmp.Or(l.listed, secondID); l.second != nil && id > 0 {
			labels := []map[string]string{}
			for _, x := range l.labels[0] {
				labels = append(labels, map[string]string{"name": x})
			}
			list = append(list, map[string]any{"id": id, "name": "build-1-b", "status": map[bool]string{false: "offline", true: "online"}[l.second.Online], "busy": l.second.Busy, "labels": labels})
		}
		testJSON(l.t, w, map[string]any{"total_count": len(list), "runners": list})
	case strings.HasPrefix(p, "/repos/acme/web/actions/jobs/"):
		if l.gh.noJobs {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if l.gh.stuck {
			l.mu.Unlock()
			<-r.Context().Done()
			l.mu.Lock()
			return
		}
		id, _ := strconv.ParseInt(filepath.Base(p), 10, 64)
		if l.gh.jobRead != nil {
			l.gh.jobRead(id)
		}
		var status, labels string
		var created int64
		if err := l.e.st.DB.QueryRow(`SELECT status, labels_json, created_at FROM jobs WHERE id = ?`, id).Scan(&status, &labels, &created); err != nil {
			http.NotFound(w, r)
			return
		}
		if s, ok := l.gh.job[id]; ok {
			status = s
		}
		run := 1
		if id == l.gh.heldJob {
			run = 2
		}
		testJSON(l.t, w, map[string]any{"id": id, "run_id": run, "status": status, "labels": json.RawMessage(labels), "created_at": time.Unix(created, 0).UTC(), "runner_id": nil, "runner_name": l.gh.assigned})
	case p == "/repos/acme/web/actions/runs/2" && l.gh.heldJob != 0:
		testJSON(l.t, w, map[string]any{"id": 2, "status": "waiting"})
	case p == "/repos/acme/web/actions/runs/1":
		if l.gh.noRuns {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		testJSON(l.t, w, map[string]any{"id": 1, "status": l.gh.runs, "run_attempt": l.gh.attempt})
	case l.gh.groups != nil && p == "/repos/acme/web":
		testJSON(l.t, w, map[string]any{"id": 1, "full_name": "acme/web", "default_branch": "main", "owner": map[string]string{"type": "Organization"}})
	case l.gh.groups != nil && strings.HasPrefix(p, "/orgs/acme/actions/runner-groups"):
		l.gh.groups(w, r)
	case l.runs != nil && (p == "/repos/acme/web" || strings.HasPrefix(p, "/repos/acme/") && strings.Contains(p, "/actions/")):
		l.runs.ServeHTTP(w, r)
	case p == "/repos/acme/web": // a renewed App token is used only when it reads a watched repository
		testJSON(l.t, w, map[string]any{"id": 1, "full_name": "acme/web", "default_branch": "main"})
	default:
		http.NotFound(w, r)
	}
}

// Each gate has its own reason, none can be passed by a password alone, and
// turning off needs neither Azure nor GitHub nor a password.
func TestScalerGates(t *testing.T) {
	l := newLiveFixture(t)
	e := l.e
	off := func() { l.set(l.setUp) }
	patch := func(want int, scaler, password, code string) {
		t.Helper()
		body := map[string]any{"scaler": json.RawMessage(scaler), "password": password}
		if got := string(e.mustStatus(want, "PATCH", "/api/ui/settings", body)); !strings.Contains(got, code) {
			t.Errorf("%s: %s, want %s", scaler, got, code)
		}
	}
	on := `{"stop_enabled":true}`
	off()
	patch(401, on, "", "wrong_password")
	patch(401, on, "nope", "wrong_password")
	for _, c := range []struct {
		code string
		set  func(*api.ScalerSettings)
		then func()
	}{
		{"scaler_no_machines", func(s *api.ScalerSettings) { s.Machines = nil }, nil},
		{"scaler_no_tag", func(s *api.ScalerSettings) { s.Tag = "" }, nil},
		{"scaler_azure", func(s *api.ScalerSettings) { s.Azure.KeyFile = "" }, nil},
		{"scaler_azure_id", func(s *api.ScalerSettings) { s.Machines[1].AzureID = "" }, nil},
		{"scaler_no_limit", nil, func() { l.limit(0) }},
		{"scaler_azure_read", nil, func() {
			l.limit(100)
			l.az.set(func() { l.az.fail["read"] = &azureError{Code: "forbidden", Definite: true} })
		}},
		{"scaler_azure_read", nil, func() { l.az.set(func() { clear(l.az.fail) }); l.az.power(1, vmUnknown) }},
	} {
		l.set(func(s *api.ScalerSettings) {
			l.setUp(s)
			if c.set != nil {
				c.set(s)
			}
		})
		if c.then != nil {
			c.then()
		}
		patch(409, on, testPassword, `"`+c.code+`"`)
	}
	off()
	l.az.power(1, vmDeallocated)
	patch(200, on, testPassword, `"stop_enabled":true`)
	patch(401, `{"start_enabled":true}`, "", "wrong_password") // each on its own
	patch(200, `{"start_enabled":true}`, testPassword, `"start_enabled":true`)
	patch(200, `{"machines":[]}`, "", `"machines":[]`)
	l.live(true, true)
	patch(200, `{"idle_s":900}`, "", `"stop_enabled":true`)

	l.az.set(func() { l.az.fail["read"] = errors.New("down") })
	l.hub(func() { l.gh.down = true })
	patch(200, `{"start_enabled":false}`, "", `"stop_enabled":true,"start_enabled":false`)
	patch(200, `{"mode":"dry_run"}`, "", `"stop_enabled":false`)
	patch(409, on, testPassword, "scaler_azure_read")
	l.live(true, true)
	patch(200, `{"mode":"off"}`, "", `"mode":"off","stop_enabled":false,"start_enabled":false`)
}

// A person's login is no source to act on.
func TestScalerGateLogin(t *testing.T) {
	f := newScalerFixture(t)
	f.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) { t.Error("asked Azure"); return nil, errors.New("no") }
	f.set(func(s *api.ScalerSettings) { (&liveFixture{scalerFixture: f}).setUp(s) })
	if got := string(f.e.mustStatus(409, "PATCH", "/api/ui/settings", map[string]any{"scaler": map[string]any{"start_enabled": true}, "password": testPassword})); !strings.Contains(got, "scaler_github_login") {
		t.Error(got)
	}
}
