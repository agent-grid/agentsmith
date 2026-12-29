package server

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// scalerFixture: build-1 and build-2 have one runner each in acme's group "ci",
// which acme/web may use. Both are idle since the fixture's first minute.
type scalerFixture struct {
	t      *testing.T
	e      *testEnv
	id     []string
	token  []string
	up     []bool        // its agent reports
	agent  []bool        // busy, as the agent says
	ahead  time.Duration // the server's clock before the agents'
	down   []bool        // no listener, as the agent says
	runner []store.RunnerState
	labels [][]string // of their runners on GitHub
	names  []string
	jobs   int64
	uptime time.Duration // as the agents say; 0: they do not
	cred   string        // what the runner lists were read with
	drain  map[int]*api.DrainReport
	// second is another runner of build-1, "build-1-b", as GitHub and its agent
	// have it; nil: there is none.
	second *store.RunnerState
	listed int64 // the id under which GitHub lists second: 0 for its own, -1 for not at all
	// repoRunners: they are registered at acme/web itself, not at acme.
	repoRunners bool
	// noAccess: their group allows no watched repository.
	noAccess bool
	// managed: AgentSmith registered them, and the agents report this label.
	managed string
	also    []string // read and allowed by their group besides acme/web
}

const secondID = 201

func newScalerFixture(t *testing.T) *scalerFixture {
	t.Helper()
	e := newTestEnv(t)
	e.freezeAtNoon()
	return newScalerFixtureOn(t, e, 2)
}

// buildN is the host name of machine i.
func buildN(i int) string { return fmt.Sprintf("build-%d", i+1) }

// newScalerFixtureOn needs the clock of e stopped (freezeAtNoon).
func newScalerFixtureOn(t *testing.T, e *testEnv, n int) *scalerFixture {
	t.Helper()
	e.watch("acme/web")
	e.login()
	f := &scalerFixture{t: t, e: e, cred: budgetKey("asa_TESTPOLL"), id: make([]string, n), token: make([]string, n), up: make([]bool, n),
		agent: make([]bool, n), down: make([]bool, n), runner: make([]store.RunnerState, n), labels: make([][]string, n), names: make([]string, n)}
	for i := range n {
		host := buildN(i)
		f.up[i], f.labels[i], f.names[i] = true, sizeS, host+"-a"
		tok := e.joinToken(api.JoinTokenRequest{})
		res := decode[api.EnrollResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/agent/v1/enroll", api.EnrollRequest{JoinToken: tok.Token, Host: testHost(host)}))
		f.id[i], f.token[i] = res.MachineID, res.AgentToken
		f.runner[i] = store.RunnerState{OS: "Linux", Online: true}
	}
	f.exec(`INSERT INTO repos (full_name, first_polled_at) VALUES ('acme/web', ?) ON CONFLICT DO UPDATE SET first_polled_at = excluded.first_polled_at`, e.now().Add(-60*24*time.Hour).Unix())
	f.prices(0.01, 0.02)
	f.limit(100)
	connectGitHub(t, e.st)
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTPOLL"); err != nil {
		t.Fatal(err)
	}
	if e.srv.tokens != nil {
		f.cred = e.srv.tokens.key
	}
	f.set(func(s *api.ScalerSettings) {})
	f.minute()
	return f
}

// prices are per hour; below 0 none is known. They are small: hours that are not
// recorded count from midnight, and the fixtures start at noon.
func (f *scalerFixture) prices(usd ...float64) {
	f.t.Helper()
	rows := []api.VMPrice{}
	for i := range usd {
		if usd[i] >= 0 {
			rows = append(rows, api.VMPrice{Names: []string{buildN(i)}, ComputeUSDPerHour: &usd[i]})
		}
	}
	if err := f.e.st.PutSetting(f.t.Context(), store.SettingVMPrices, rows); err != nil {
		f.t.Fatal(err)
	}
}

func (f *scalerFixture) limit(usd float64) {
	f.t.Helper()
	if err := f.e.st.PutSetting(f.t.Context(), store.SettingVMLimit, api.VMLimit{USDPerDay: usd}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *scalerFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.e.st.DB.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *scalerFixture) set(change func(*api.ScalerSettings)) {
	f.t.Helper()
	s := api.DefaultScalerSettings()
	s.Mode, s.MaxOn, s.AssumedStart, s.HoldLabels = api.ScalerDryRun, 10, 40, []string{"keep-off"}
	s.Machines = nil
	for _, id := range f.id {
		s.Machines = append(s.Machines, api.ScalerMachine{MachineID: id})
	}
	s.Machines[0].Region, s.Machines[0].OS = "north", "linux"
	change(&s)
	if err := f.e.st.PutSetting(f.t.Context(), store.SettingScaler, s); err != nil {
		f.t.Fatal(err)
	}
}

// minute lets a minute pass: heartbeats, then a sync that reads everything and
// takes the queue sample.
func (f *scalerFixture) minute() {
	f.t.Helper()
	for range 3 {
		f.e.advance(20 * time.Second)
		f.beat()
	}
	f.e.advance(time.Second)
	f.sync()
	f.sample()
}

func (f *scalerFixture) beat() {
	f.t.Helper()
	for i, up := range f.up {
		if !up {
			continue
		}
		h := testHost(buildN(i))
		h.OS, h.Arch = "linux", "amd64"
		h.UptimeS = uint64(f.uptime / time.Second)
		r := api.RunnerState{RootHash: strings.Repeat("abcdef0123456789"[i:i+1], 12), Name: buildN(i) + "-a", GitHubRunnerID: int64(101 + i), Scope: f.scope(), Listener: !f.down[i], Busy: f.agent[i]}
		if f.managed != "" {
			r.Managed, r.Labels = true, []string{f.managed}
		}
		runners := []api.RunnerState{r}
		if f.second != nil && i == 0 {
			runners = append(runners, api.RunnerState{RootHash: "fedcba987654", Name: "build-1-b", GitHubRunnerID: secondID, Scope: f.scope(), Listener: f.second.Online, Busy: f.second.Busy})
		}
		if code, out := f.e.heartbeat(f.token[i], api.Heartbeat{SentAt: f.e.now().Add(-f.ahead), Host: h, RunnersOK: true, Runners: runners, Drain: f.drain[i]}); code != http.StatusOK {
			f.t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
}

func (f *scalerFixture) sync() {
	f.t.Helper()
	ctx, now := f.t.Context(), f.e.now()
	if err := f.e.st.PutState(ctx, "github_status", api.GitHubStatus{Configured: true, LastSuccessAt: &now}); err != nil {
		f.t.Fatal(err)
	}
	// Both reads reach the same lists and runs at the same instant. Write
	// that result once; the full-read flag also clears NeverSynced.
	if err := f.e.st.SaveQueueLists(ctx, now, true, append([]string{"acme/web"}, f.also...), nil); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE runs SET jobs_read_at = ? WHERE jobs_synced_updated_at = updated_at`, now.Unix())
	f.exec(`UPDATE jobs SET synced_at = ? WHERE status <> 'completed'`, now.Unix())
	if err := f.e.st.SaveQueueRead(ctx, api.QueueRead{ReadAt: &now}); err != nil {
		f.t.Fatal(err)
	}
	f.groups(now)
}

// queueRead is a read of the queue that began at at.
func (f *scalerFixture) queueRead(at time.Time) { f.queueState(api.QueueRead{ReadAt: &at}) }

// queueState stores q as the last read of the queue: the full sync, which reads
// it too, was no later.
func (f *scalerFixture) queueState(q api.QueueRead) {
	f.t.Helper()
	f.status(func(g *api.GitHubStatus) {
		if q.ReadAt == nil || g.LastSuccessAt != nil && g.LastSuccessAt.After(*q.ReadAt) {
			g.LastSuccessAt = q.ReadAt
		}
	})
	if err := f.e.st.SaveQueueRead(f.t.Context(), q); err != nil {
		f.t.Fatal(err)
	}
	if q.ReadAt == nil {
		return
	}
	// It got to every list and to every run that is read.
	if err := f.e.st.SaveQueueLists(f.t.Context(), *q.ReadAt, false, []string{"acme/web"}, nil); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE runs SET jobs_read_at = MAX(COALESCE(jobs_read_at, 0), ?) WHERE jobs_synced_updated_at = updated_at`, q.ReadAt.Unix())
}

// scope is where the runners are registered.
func (f *scalerFixture) scope() string {
	if f.repoRunners {
		return "acme/web"
	}
	return "acme"
}

func (f *scalerFixture) groups(at time.Time) {
	f.t.Helper()
	if f.repoRunners {
		list := []github.Runner{}
		for i, n := range f.names {
			if n == "" {
				continue
			}
			r := github.Runner{ID: int64(101 + i), Name: n, OS: "Linux", Status: map[bool]string{false: "offline", true: "online"}[f.runner[i].Online], Busy: f.runner[i].Busy}
			for _, l := range f.labels[i] {
				r.Labels = append(r.Labels, struct {
					Name string `json:"name"`
				}{l})
			}
			list = append(list, r)
		}
		f.exec(`DELETE FROM github_runner_groups`) // from before repoRunners was set
		if err := f.e.st.SaveGitHubRunners(f.t.Context(), "acme/web", list, at); err != nil {
			f.t.Fatal(err)
		}
		if err := f.e.st.PutState(f.t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: at}); err != nil {
			f.t.Fatal(err)
		}
		return
	}
	g := store.RunnerGroup{ID: 7, Name: "ci", Repos: append([]string{"acme/web"}, f.also...), Members: map[int64][]string{}, Names: map[int64]string{}, States: map[int64]store.RunnerState{}}
	if f.noAccess {
		g.Repos = []string{}
	}
	for i, n := range f.names {
		if id := int64(101 + i); n != "" {
			g.Members[id], g.Names[id], g.States[id] = f.labels[i], n, f.runner[i]
		}
	}
	if id := cmp.Or(f.listed, secondID); f.second != nil && id > 0 {
		g.Members[id], g.Names[id], g.States[id] = f.labels[0], "build-1-b", *f.second
	}
	if _, err := f.e.st.DB.Exec(`DELETE FROM github_runner_groups`); err != nil {
		f.t.Fatal(err)
	}
	if err := f.e.st.SaveRunnerGroups(f.t.Context(), "acme", store.RunnerGroupSnapshot{AttemptAt: at, Credential: f.cred,
		Watched: slices.Sorted(slices.Values(append([]string{"acme/web"}, f.also...))), LastOK: true, Groups: []store.RunnerGroup{g}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *scalerFixture) status(change func(*api.GitHubStatus)) {
	f.t.Helper()
	st, err := f.e.st.JobGitHubStatus(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	change(&st)
	if err := f.e.st.PutState(f.t.Context(), "github_status", st); err != nil {
		f.t.Fatal(err)
	}
}

func (f *scalerFixture) sample() {
	f.t.Helper()
	if err := f.e.srv.recordQueueSample(f.t.Context(), f.e.now()); err != nil {
		f.t.Fatal(err)
	}
	f.e.srv.decideNow(f.t.Context())
}

// off turns machine i off, long enough ago for every list to say so.
func (f *scalerFixture) off(i int) {
	f.up[i], f.runner[i].Online = false, false
}

func (f *scalerFixture) job(status, runner string, ago time.Duration) int64 {
	f.t.Helper()
	f.jobs++
	now := f.e.now()
	if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, runner_name, labels_json, synced_at)
		VALUES (?, 1, 'acme/web', 'CI', 'test', ?, ?, ?, '["self-hosted","linux","size-s"]', ?)`, f.jobs, status, now.Add(-ago).Unix(), runner, now.Unix()); err != nil {
		f.t.Fatal(err)
	}
	if status == "queued" {
		f.ready(f.jobs, now.Add(-ago))
	}
	return f.jobs
}

// ready is as if earlier decisions had seen the job queued since at.
func (f *scalerFixture) ready(id int64, at time.Time) {
	f.t.Helper()
	f.exec(`UPDATE state SET value_json = json_set(value_json, '$.ready."'||?||'"', ?) WHERE key = 'scaler'`, id, at.UTC().Format(time.RFC3339))
}

func (f *scalerFixture) read() api.ScalerStatus {
	f.t.Helper()
	return decode[api.ScalerStatus](f.t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/scaler", nil))
}

func (f *scalerFixture) state(i int) string {
	f.t.Helper()
	for _, m := range f.read().Machines {
		if m.MachineID == f.id[i] {
			return m.State
		}
	}
	return ""
}

// rows is every row in short, oldest first, machines as 1 and 2.
func (f *scalerFixture) rows() []string {
	f.t.Helper()
	out := []string{}
	for _, a := range f.read().Actions {
		n := map[string]string{"": "-", f.id[0]: "1", f.id[1]: "2"}[a.MachineID]
		out = append(out, strings.Join(strings.Fields(a.Action+" "+n+" "+a.Refused+" "+strings.TrimPrefix(a.Detail, notCheckedAgain)+" "+a.Ended), " "))
	}
	slices.Reverse(out)
	return out
}

func (f *scalerFixture) wantRows(want ...string) {
	f.t.Helper()
	if got := f.rows(); !slices.Equal(got, want) {
		f.t.Errorf("rows %q\nwant %q", got, want)
	}
}

func TestScalerStartsOnceForAWaitingJob(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.off(1)
	f.minute()
	f.minute()
	if f.state(0) != "off" || f.state(1) != "off" {
		t.Fatalf("states %s %s", f.state(0), f.state(1))
	}
	id := f.job("queued", "", 0)
	f.minute()
	f.wantRows() // one minute
	logs := f.e.captureLogs()
	f.minute()
	f.minute()
	for range 5 {
		f.minute()
	}
	f.wantRows("start 1")
	if n := strings.Count(logs.String(), "msg=scaler"); n != 1 {
		t.Errorf("%d log lines, want one per decision:\n%s", n, logs)
	}
	st := f.read()
	a := st.Actions[0]
	if a.Kind != "dry_run" || *a.WaitedS < 121 || !slices.Equal(a.Demand, []string{"1"}) || !slices.Equal(a.Takes, []string{"1"}) || id != 1 ||
		a.Requires != "acme/web: linux, self-hosted, size-s" || *a.USDPerHour != 0.01 || len(a.Steps) != 2 || a.Steps[1].Machines != 1 || *a.Steps[0].WaitS != 40 {
		t.Errorf("row %+v", a)
	}
	if st.On != 1 || st.Machines[0].State != "would_start" || st.Machines[0].Region != "north" || st.Machines[0].Name == "" || st.TagChecked || st.USDLimit != 100 {
		t.Errorf("status %+v", st)
	}
	// A dry run never says that a machine was turned on.
	var n int
	if err := f.e.st.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM scaler_actions WHERE kind <> 'dry_run') + (SELECT COUNT(*) FROM machine_power WHERE kind <> 'boot')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d rows of a real start or stop or of a power change, %v", n, err)
	}
}

// Without a current read of GitHub nothing is decided, whatever the agents say.
func TestScalerNeedsAFreshRead(t *testing.T) {
	begin := func() *scalerFixture {
		f := newScalerFixture(t)
		f.off(0)
		f.off(1)
		f.minute()
		f.job("queued", "", time.Hour)
		return f
	}
	// Never read at all: no job is known, so there is nothing to say of one. It
	// can't be so again after a read, so this has a server of its own.
	f := begin()
	f.e.advance(time.Minute)
	f.queueState(api.QueueRead{})
	f.sample()
	if st := f.read(); !st.Stale || st.On != 0 || st.DryRunUSD != 0 || st.QueueReadAt != nil || st.QueueAgeS != nil {
		t.Errorf("never read: %+v", st)
	}
	f.wantRows()

	f = begin()
	for name, c := range map[string]struct {
		age    time.Duration
		failed bool
	}{
		"last read an hour ago": {age: time.Hour},
		"last read 91 s ago":    {age: 91 * time.Second},
		"failed since":          {2 * time.Minute, true},
	} {
		f.e.advance(time.Minute)
		f.sync()
		at := f.e.now().Add(-c.age)
		f.queueState(api.QueueRead{Failed: c.failed, ReadAt: &at})
		f.sample()
		if st := f.read(); !st.Stale || st.On != 0 || st.DryRunUSD != 0 {
			t.Errorf("%s: %+v", name, st)
		} else if st.QueueReadAt == nil || st.QueueAgeS == nil {
			t.Errorf("%s: read at %v, age %v", name, st.QueueReadAt, st.QueueAgeS)
		}
		f.wantRows("start 1 jobs_stale") // once
	}
	// The last sync did not read this job, only one before: no demand.
	f.e.advance(time.Minute)
	f.sync()
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET synced_at = synced_at - 60`); err != nil {
		t.Fatal(err)
	}
	f.sample()
	f.wantRows("start 1 jobs_stale")
	f.minute()
	f.wantRows("start 1 jobs_stale", "start 1")
}

func TestScalerStops(t *testing.T) {
	f := newScalerFixture(t)
	f.agent[1], f.runner[1].Busy = true, true
	for range 9 {
		f.minute()
	}
	f.wantRows()
	if f.state(0) != "idle" || f.state(1) != "busy" {
		t.Errorf("states %s %s", f.state(0), f.state(1))
	}
	for range 5 {
		f.minute()
	}
	f.wantRows("stop 1")
	if a := f.read().Actions[0]; a.IdleS == nil || *a.IdleS < 600 || *a.IdleS > 720 {
		t.Errorf("idle before the stop: %+v", a)
	}
	f.agent[0], f.runner[0].Busy = true, true
	f.minute()
	f.wantRows("stop 1 work")
	var n int
	if err := f.e.st.DB.QueryRow(`SELECT COUNT(*) FROM machine_power WHERE kind <> 'boot'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("a dry run wrote %d power changes, %v", n, err)
	}
}

// Only what jobs asked for keeps the last machine on: a set asked for 20 days
// ago does, one older than the window or a label that no job named does not.
func TestScalerCoversWhatJobsAskedFor(t *testing.T) {
	const day = 24 * time.Hour
	for _, c := range []struct {
		name string
		jobs func(*scalerFixture)
		want []string
	}{
		{"nobody asked", func(*scalerFixture) {}, []string{"stop 2", "stop 1"}},
		{"asked 20 days ago", func(f *scalerFixture) { f.job("completed", "", 20*day) }, []string{"stop 2", "stop 1 last_on"}},
		{"asked 31 days ago", func(f *scalerFixture) { f.job("completed", "", 31*day) }, []string{"stop 2", "stop 1"}},
		{"watched for 6 days, nobody asked yet", func(f *scalerFixture) {
			f.exec(`UPDATE repos SET first_polled_at = ?`, f.e.now().Add(-6*day).Unix())
		}, []string{"stop 2 last_on", "stop 1 last_on"}},
		{"history not readable", func(f *scalerFixture) {
			f.job("completed", "", 20*day)
			f.exec(`UPDATE jobs SET labels_json = 'x'`)
		}, []string{"stop 2 history_unknown", "stop 1 history_unknown"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newScalerFixture(t)
			f.labels = [][]string{append(slices.Clone(sizeS), "only-1"), append(slices.Clone(sizeS), "only-2")}
			c.jobs(f)
			f.e.srv.scaler.askedAt = time.Time{} // read again
			for range 12 {
				f.minute()
			}
			f.wantRows(c.want...)
		})
	}
}

// A token acts for its own machine and can only make it busier: "idle" during a
// job stops nothing while GitHub's job or list says otherwise.
func TestScalerFalseIdleHeartbeat(t *testing.T) {
	f := newScalerFixture(t)
	f.agent[1], f.runner[1].Busy = true, true
	id := f.job("in_progress", "build-1-a", time.Minute)
	for range 15 {
		f.minute() // build-1's agent says idle throughout
	}
	f.wantRows()
	if f.state(0) != "busy" {
		t.Errorf("state %s", f.state(0))
	}
	// The job ends: idle counts from there, not from the agent's word.
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET status = 'completed', completed_at = ? WHERE id = ?`, f.e.now().Unix(), id); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		f.minute()
	}
	f.wantRows()
	for range 3 {
		f.minute()
	}
	f.wantRows("stop 1")

	// Only GitHub's list says busy.
	f = newScalerFixture(t)
	f.runner[0].Busy, f.runner[1].Busy = true, true
	for range 15 {
		f.minute()
	}
	f.wantRows()
}

// What can't be read counts as busy, is never stopped and is said once.
func TestScalerCantRead(t *testing.T) {
	for _, c := range []struct {
		name, state, want string
		do                func(f *scalerFixture)
	}{
		{"a runner GitHub's list lacks", "busy_unknown", "stop 1 busy_unknown runner_not_listed", func(f *scalerFixture) { f.names[0] = "" }},
		{"agent silent, runner online", "busy_unknown", "stop 1 busy_unknown agent_silent", func(f *scalerFixture) { f.up[0] = false }},
		{"agent silent, runner not listed", "power_unknown", "stop 1 power_unknown runner_not_listed", func(f *scalerFixture) { f.up[0], f.names[0] = false, "" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newScalerFixture(t)
			f.agent[1], f.runner[1].Busy = true, true
			c.do(f)
			for range 14 {
				f.minute()
			}
			if c.want == "" {
				f.wantRows()
			} else {
				f.wantRows(c.want)
			}
			if silent := slices.Contains(f.read().NotRecorded, f.id[0]); !f.up[0] && !silent {
				t.Error("a silent machine that is not known to be off is missing from not_recorded")
			}
			if f.state(0) != c.state {
				t.Errorf("state %s, want %s", f.state(0), c.state)
			}
		})
	}
	// A list that is too old is no proof either.
	f := newScalerFixture(t)
	f.agent[1], f.runner[1].Busy = true, true
	old := f.e.now()
	for range 45 {
		f.e.advance(20 * time.Second)
		f.beat()
	}
	f.sync()
	f.groups(old)
	f.sample()
	if got := f.rows(); !slices.Contains(got, "stop 1 busy_unknown list_old") || slices.Contains(got, "stop 1") {
		t.Errorf("old list: %q", got)
	}
}

// Off is GitHub's word, from a list read after the last heartbeat.
func TestScalerOffNeedsAListAfterTheLastHeartbeat(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.off(1)
	read := f.e.now().Add(-time.Second) // before the last heartbeat
	f.e.advance(time.Minute)
	f.sync()
	f.groups(read)
	f.job("queued", "", time.Hour)
	f.sample()
	f.wantRows("start 1 power_unknown", "start 2 power_unknown")
	f.minute()
	if got := f.rows(); !slices.Equal(got[2:], []string{"start 1"}) {
		t.Errorf("%q", got)
	}
}

func TestScalerHoldAndReservedLabels(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.off(1)
	f.labels[0] = append(slices.Clone(sizeS), "Keep-Off")
	f.prices(0.01, -1)
	for range 4 { // until build-2 no longer counts as on
		f.minute()
	}
	f.exec(`DELETE FROM machine_hours`)
	f.job("queued", "", time.Hour)
	f.minute()
	f.minute()
	f.wantRows("start 1 held", "start 2 price_unknown")

	f = newScalerFixture(t)
	f.agent[1], f.runner[1].Busy = true, true
	f.labels[0] = append(slices.Clone(sizeS), "release")
	for range 14 {
		f.minute()
	}
	f.wantRows("stop 1 reserved")
}

func TestScalerMoney(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(*scalerFixture)
		want []string
	}{
		{"no limit set", func(f *scalerFixture) { f.exec(`DELETE FROM settings WHERE key = 'vm_limit'`) }, []string{"start - no_limit_set"}},
		{"an hour passes it", func(f *scalerFixture) { f.prices(5, 6); f.limit(4) }, []string{"start - max_usd"}},
		{"what was spent passes it", func(f *scalerFixture) {
			f.prices(3, 3)
			f.limit(5)
			f.exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES (?, ?, 3600, 0)`, f.id[0], f.e.now().Truncate(time.Hour).Unix())
		}, []string{"start - max_usd"}},
		{"not readable", func(f *scalerFixture) { f.exec(`DROP TABLE machine_hours`) }, []string{"start - spend_unknown"}},
		{"no price and on today", func(f *scalerFixture) {
			f.prices(0.01, -1)
			f.exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES (?, ?, 60, 0)`, f.id[1], f.e.now().Truncate(time.Hour).Unix())
		}, []string{"start - spend_unknown ID2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newScalerFixture(t)
			f.off(0)
			f.off(1)
			for range 4 {
				f.minute()
			}
			c.do(f)
			f.job("queued", "", time.Hour)
			f.minute()
			f.minute()
			for i := range c.want {
				c.want[i] = strings.Replace(c.want[i], "ID2", f.id[1], 1)
			}
			f.wantRows(c.want...)
		})
	}
}

// Rows, not memory, carry a decision over a restart.
func TestScalerRestart(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.off(1)
	f.minute()
	f.job("queued", "", time.Hour)
	f.minute()
	before, err := f.e.st.ScalerActions(t.Context(), 10)
	if err != nil || len(before) != 1 || !slices.Equal(before[0].Takes, []string{"1"}) {
		t.Fatalf("expected one assigned start before restart, got %+v, %v", before, err)
	}
	now := f.e.srv.Now
	srv, err := New(f.e.srv.Cfg, f.e.st, f.e.srv.Log)
	if err != nil {
		t.Fatal(err)
	}
	srv.Now = now
	f.e.srv = srv
	f.e.advance(time.Minute)
	f.sync()
	f.sample()
	rows, err := f.e.st.ScalerActions(t.Context(), 10)
	if err != nil || len(rows) != 1 || rows[0].ID != before[0].ID || !slices.Equal(rows[0].Takes, before[0].Takes) || rows[0].EndedAt != nil {
		t.Errorf("expected the original start to stay open after restart, got %+v, %v", rows, err)
	}
}

// The clock ran two days ahead and is set right again: decisions go on, a start
// from then is over as any other, and idle time counts from now.
func TestScalerClockSetBack(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.off(1)
	f.minute()
	f.e.advance(48 * time.Hour)
	id := f.job("queued", "", time.Hour)
	f.minute()
	f.wantRows("start 1")
	f.e.advance(-48 * time.Hour)
	logs := f.e.captureLogs()
	f.minute()
	f.minute()
	if n := strings.Count(logs.String(), "clock was set back"); n != 1 {
		t.Errorf("said %d times:\n%s", n, logs)
	}
	if st := f.read(); st.ClockBackAt == nil || st.AsOf.After(f.e.now()) || st.Actions[0].At.After(f.e.now()) {
		t.Errorf("status %+v", st)
	}
	f.exec(`UPDATE jobs SET status = 'completed' WHERE id = ?`, id)
	for range 12 {
		f.minute()
	}
	f.wantRows("start 1 done")

	f = newScalerFixture(t)
	f.agent[1], f.runner[1].Busy = true, true
	f.ahead = 48 * time.Hour
	f.e.advance(f.ahead)
	f.minute()
	f.e.advance(-f.ahead)
	f.ahead = 0
	for range 13 {
		f.minute()
	}
	f.wantRows("stop 1")
}

// Two decisions at once: one counts. The store refuses the other also when it
// comes from another process.
func TestScalerTwoAtOnce(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.off(1)
	f.minute()
	f.job("queued", "", time.Hour)
	f.e.advance(time.Minute)
	f.sync()
	set, err := f.e.st.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.e.srv.waitingPicture(t.Context(), f.e.now())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { f.e.srv.scale(t.Context(), f.e.now(), p, set) })
	}
	wg.Wait()
	f.wantRows("start 1")

	var last scalerLast
	prev, err := f.e.st.ScalerState(t.Context(), &last)
	if err != nil {
		t.Fatal(err)
	}
	row := []api.ScalerAction{{At: f.e.now(), Action: "stop", Kind: "dry_run"}}
	if err := f.e.st.RecordScaler(t.Context(), f.e.now(), prev, "one", row, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.e.st.RecordScaler(t.Context(), f.e.now(), prev, "two", row, nil); !errors.Is(err, store.ErrScalerMoved) {
		t.Errorf("the second one: %v", err)
	}
	rows, _ := f.e.st.ScalerActions(t.Context(), 10)
	if len(rows) != 2 {
		t.Errorf("%d rows, want 2", len(rows))
	}
}

func TestScalerOffDecidesNothing(t *testing.T) {
	f := newScalerFixture(t)
	f.set(func(s *api.ScalerSettings) { s.Mode = api.ScalerOff })
	f.off(0)
	f.off(1)
	f.job("queued", "", time.Hour)
	f.minute()
	f.minute()
	f.wantRows()
	if st := f.read(); st.Mode != "off" || st.AsOf != nil || len(st.Machines) != 0 {
		t.Errorf("%+v", st)
	}
}

// The agent is back a few polls before GitHub's list says so. The start still
// covers its job. A machine turned on without an assignment does not.
func TestScalerListLagsBehindTheAgent(t *testing.T) {
	f := newScalerFixture(t)
	f.set(func(s *api.ScalerSettings) { s.Step = 1 })
	f.off(0)
	f.off(1)
	f.minute()
	f.job("queued", "", time.Hour)
	f.minute()
	f.wantRows("start 1")
	f.up[0] = true // GitHub's list still has its runner offline
	for range 8 {
		f.minute()
	}
	f.wantRows("start 1")
	if f.state(0) != "starting" {
		t.Errorf("state %s", f.state(0))
	}
	for range 3 { // too late
		f.minute()
	}
	f.wantRows("start 1 failed", "start 2") // no runner came back before the deadline

	// Turned on by hand long after its row, and its runner does not come up.
	f = newScalerFixture(t)
	f.set(func(s *api.ScalerSettings) { s.Step = 1 })
	f.off(0)
	f.off(1)
	f.minute()
	f.job("queued", "", time.Hour)
	for range 20 {
		f.minute()
	}
	f.up[0], f.down[0] = true, true
	for range 9 {
		f.minute()
	}
	f.wantRows("start 1")
	for range 2 {
		f.minute()
	}
	f.wantRows("start 1 failed", "start 2", "stop 1 busy_unknown no_listener")

	f = newScalerFixture(t)
	f.off(0)
	f.off(1)
	f.minute()
	read := f.e.now()
	f.up[0] = true
	f.e.advance(20 * time.Second)
	f.beat()
	f.e.advance(20 * time.Second)
	f.beat()
	f.job("queued", "", time.Hour)
	f.sync()
	f.groups(read)
	f.sample()
	f.wantRows("start 2")
}

// A job this sync did not read again causes no start, keeps the start it caused
// open, and blocks the stop of a machine that serves it.
func TestScalerJobNotReadAgain(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.off(1)
	f.minute()
	f.job("queued", "", time.Hour)
	f.minute()
	notRead := func() {
		f.e.advance(time.Minute)
		f.beat()
		f.sync()
		f.exec(`UPDATE jobs SET synced_at = synced_at - 60`)
		f.sample()
	}
	for range 15 {
		notRead()
	}
	f.minute()
	f.wantRows("start 1") // one job, one machine

	f = newScalerFixture(t)
	f.job("queued", "", 0)
	for range 9 { // under the limit of 10 idle minutes
		f.minute()
	}
	for range 5 {
		f.e.advance(20 * time.Second)
		f.beat()
		notRead()
	}
	f.wantRows()
}

// A job that names no labels fits every runner, but it may be meant for a group
// of others: it starts nothing and blocks a stop.
func TestScalerJobWithoutLabels(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.off(1)
	f.minute()
	f.job("queued", "", time.Hour)
	f.exec(`UPDATE jobs SET labels_json = '[]'`)
	f.minute()
	f.minute()
	f.wantRows()

	f = newScalerFixture(t)
	f.job("queued", "", 0)
	f.exec(`UPDATE jobs SET labels_json = '[]'`)
	for range 15 {
		f.minute()
	}
	f.wantRows("stop 2") // one of the label set stays for it

	f = newScalerFixture(t)
	f.labels[1] = append(slices.Clone(sizeS), "more")
	f.job("queued", "", 0)
	f.exec(`UPDATE jobs SET labels_json = '[]'`)
	for range 15 {
		f.minute()
	}
	f.wantRows()
}

// Off is not proved by a silent agent and offline runners when GitHub still has
// a job on the machine, or when the server just refused its agent.
func TestScalerSilentIsNotOff(t *testing.T) {
	f := newScalerFixture(t)
	f.job("in_progress", "build-1-a", time.Minute)
	f.off(0)
	f.minute()
	f.minute()
	if got := f.state(0); got != "power_unknown" {
		t.Errorf("with a job in progress: %s", got)
	}

	f = newScalerFixture(t)
	f.off(0)
	for range 4 {
		f.exec(`UPDATE machines SET rejected_reason = 'agent_too_old', rejected_since = ?1, rejected_last_at = ?1 + 55 WHERE id = ?2`, f.e.now().Unix(), f.id[0])
		f.minute()
	}
	if got := f.state(0); got != "power_unknown" {
		t.Errorf("refused: %s", got)
	}
	f.minute() // it no longer calls
	f.minute()
	if got := f.state(0); got != "off" {
		t.Errorf("silent since: %s", got)
	}
}

// GitHub has a runner online that the agent sees no listener for: idle is not
// shown for it, whatever the others do.
func TestScalerRunnerTheAgentDoesNotSee(t *testing.T) {
	f := newScalerFixture(t)
	f.agent[1], f.runner[1].Busy = true, true
	f.down[0] = true
	for range 14 {
		f.minute()
	}
	f.wantRows("stop 1 busy_unknown idle_not_shown")
}

// The idle clock is in the store: neither a new server nor an agent that was
// silent for a while starts it again, a boot does.
func TestScalerIdleClockSurvivesAGap(t *testing.T) {
	for _, booted := range []bool{false, true} {
		f := newScalerFixture(t)
		f.uptime = time.Hour
		since := f.e.now()
		for range 5 {
			f.minute()
		}
		f.e.advance(2 * time.Minute) // an upgrade
		f.uptime += 2 * time.Minute
		if booted {
			f.uptime = time.Minute
		}
		f.minute()
		f.wantRows()
		f.minute()
		f.minute()
		if booted {
			f.wantRows()
			continue
		}
		f.wantRows("stop 2", "stop 1")
		a := f.read().Actions[0]
		if d := a.IdleSince.Sub(since).Abs(); d > time.Minute || a.At.Sub(*a.DueAt) > 2*time.Minute {
			t.Errorf("idle since %s after the start, row %+v", d, a)
		}
	}
}
