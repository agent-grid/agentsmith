//go:build !windows

package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// What makes a listener "gone" for a shared start, fact by fact.
func TestSharedGoneFacts(t *testing.T) {
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, c := range []struct {
		name               string
		seen               time.Duration // the agent's last accepted call
		refused            time.Duration // and its last refused one, 0 for none
		up, stopped        bool
		idle               time.Duration // since when it shows the listener idle, 0: not shown
		list               time.Duration // age of the list, 0: never read
		listed, online, ok bool
		old                bool
	}{
		{name: "silent, list after its last call", seen: time.Hour, up: true, idle: 2 * time.Hour, list: time.Minute, ok: true},
		{name: "silent, listener was down", seen: time.Hour, list: time.Minute, ok: true},
		{name: "silent, list from before its last call", seen: 40 * time.Second, up: true, idle: time.Hour, list: time.Minute},
		{name: "agent refused, list after its last call", seen: time.Hour, refused: 2 * time.Minute, up: true, idle: 2 * time.Hour, list: time.Minute, ok: true},
		{name: "agent refused, list from before its last call", seen: time.Hour, refused: time.Second, up: true, idle: 2 * time.Hour, list: time.Minute},
		{name: "current, listener down", seen: time.Second, list: time.Minute, ok: true},
		{name: "current, disabled, absent", seen: time.Second, stopped: true, list: time.Minute, ok: true},
		{name: "current, disabled, list old", seen: time.Second, stopped: true, list: 2 * time.Minute, old: true, listed: true, ok: true},
		{name: "current, disabled, never read", seen: time.Second, stopped: true, ok: true},
		{name: "current, up, list from after it came up", seen: time.Second, up: true, idle: 2 * time.Minute, list: time.Minute, ok: true},
		{name: "current, up, list from before it came up", seen: time.Second, up: true, idle: 30 * time.Second, list: time.Minute},
		{name: "current, up, never shown idle", seen: time.Second, up: true, list: time.Minute},
		{name: "silent, absent from an old list", seen: time.Hour, up: true, idle: 2 * time.Hour, list: 2 * time.Minute, old: true},
		{name: "silent, never read", seen: time.Hour, up: true, idle: 2 * time.Hour},
		{name: "silent, listed offline", seen: time.Hour, list: time.Minute, listed: true},
		{name: "current, listed online", seen: time.Second, up: true, idle: 2 * time.Minute, list: time.Minute, listed: true, online: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := scalerFacts{now: now, set: api.DefaultScalerSettings(), lists: map[string]listRead{}, idle: map[[2]string]time.Time{}}
			if c.list > 0 {
				f.lists["acme/web"] = listRead{at: ago(c.list), fresh: true, old: c.old}
			}
			if c.idle > 0 {
				f.idle[[2]string{"p", "r"}] = ago(c.idle)
			}
			rm := routeMachine{runners: []routeRunner{{rootHash: "r", name: "build-2-a", githubID: 202, scope: "acme/web", managed: !c.stopped,
				listener: c.up, stopped: c.stopped, listed: c.listed, ghOnline: c.online, labels: sizeS}}}
			seen := ago(c.seen)
			rm.row.ID, rm.row.LastSeenAt = "p", &seen
			if c.refused > 0 {
				rm.row.Rejected = &api.AgentRejection{LastAt: ago(c.refused)}
			}
			rm.current = rm.row.Current(now)
			got := f.machine(rm, false).Slots[0]
			if got.Gone != c.ok {
				t.Errorf("gone %v, want %v: %+v", got.Gone, c.ok, got)
			}
			if got.Gone && !c.listed && got.Offline {
				t.Error("a missing registration must not read as offline: that is the proof for a stop")
			}
		})
	}
}

// goneFixture: build-1 is shared, build-2 is a peer that is not on the scaler's
// list and has one runner of the repository itself.
type goneFixture struct {
	*liveFixture
	current bool
	runner  api.RunnerState
	listed  bool          // GitHub's list has it, offline
	listAge time.Duration // of the repository's list
	unread  bool          // the last try to read it failed
	works   bool          // another runner of the peer has a job
}

func (g *goneFixture) beatPeer() {
	h := testHost(buildN(1))
	h.OS, h.Arch = "linux", "amd64"
	runners := []api.RunnerState{g.runner}
	if g.works {
		runners = append(runners, api.RunnerState{RootHash: strings.Repeat("d", 12), Name: "build-2-w", GitHubRunnerID: 203, Scope: "acme/web", Managed: true, Listener: true, Busy: true})
	}
	if code, out := g.e.heartbeat(g.token[1], api.Heartbeat{SentAt: g.e.now(), Host: h, RunnersOK: true, Runners: runners}); code != 200 {
		g.t.Fatalf("heartbeat: %d %s", code, out)
	}
}

func (g *goneFixture) minute() {
	g.t.Helper()
	for range 3 {
		g.e.advance(20 * time.Second)
		g.beat()
		if g.current {
			g.beatPeer()
		}
	}
	g.e.advance(time.Second)
	at := g.e.now().Add(-g.listAge)
	list := []github.Runner{}
	if g.listed {
		r := github.Runner{ID: 202, Name: g.runner.Name, OS: "Linux", Status: "offline"}
		for _, n := range sizeS {
			r.Labels = append(r.Labels, struct {
				Name string `json:"name"`
			}{n})
		}
		list = append(list, r)
	}
	if err := g.e.st.SaveGitHubRunners(g.t.Context(), "acme/web", list, at); err != nil {
		g.t.Fatal(err)
	}
	status := runnerPollStatus{CheckedAt: at}
	if g.unread {
		status.Error, status.Status = "GitHub HTTP 403", http.StatusForbidden
	}
	if err := g.e.st.PutState(g.t.Context(), runnerPollStatusKey+"acme/web", status); err != nil {
		g.t.Fatal(err)
	}
	g.sync()
	g.sample()
	g.e.srv.Wait()
	g.look()
}

func newGoneFixture(t *testing.T, change func(*goneFixture)) *goneFixture {
	l := newLiveFixture(t)
	g := &goneFixture{liveFixture: l, runner: api.RunnerState{RootHash: strings.Repeat("e", 12), Name: "build-2-r", GitHubRunnerID: 202, Scope: "acme/web",
		Managed: true, Labels: []string{"size-s"}}}
	change(g)
	l.hub(func() { l.names[1] = "" })
	l.up[1] = false
	g.quietly(true)
	// A job it ran 90 minutes ago: what proves the labels of a runner that
	// AgentSmith did not install.
	at := l.e.now().Add(-90 * time.Minute).Unix()
	l.exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, conclusion, created_at, started_at, completed_at, runner_id, runner_name, machine_id, labels_json, synced_at)
		VALUES (900, 1, 'acme/web', 'CI', 'test', 'completed', 'success', ?, ?, ?, 202, ?, ?, '["self-hosted","linux","size-s"]', ?)`, at, at, at, g.runner.Name, l.id[1], at)
	g.beatPeer()
	return g
}

func (g *goneFixture) quietly(quiet bool) {
	g.set(func(s *api.ScalerSettings) {
		g.setUp(s)
		s.StopEnabled, s.StartEnabled = !quiet, !quiet
		s.Machines = s.Machines[:1]
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
	})
}

func TestSharedGonePeer(t *testing.T) {
	disabled := func(g *goneFixture) {
		g.current, g.runner.Managed, g.runner.Labels, g.runner.ServiceState = true, false, nil, api.ServiceDisabled
	}
	for _, c := range []struct {
		name   string
		change func(*goneFixture)
	}{
		{"silent, listed offline", func(g *goneFixture) { g.listed = true }},
		{"silent, absent", func(g *goneFixture) {}},
		{"current, listener down, absent", func(g *goneFixture) { g.current = true }},
		{"current, disabled, absent", disabled},
		{"current, disabled, list old", func(g *goneFixture) { disabled(g); g.listed, g.listAge = true, 2*time.Minute }},
		{"current, up and idle, absent", func(g *goneFixture) { g.current, g.runner.Listener = true, true }},
	} {
		t.Run(c.name+"/start", func(t *testing.T) {
			g := newGoneFixture(t, c.change)
			g.off(0)
			for range 3 {
				g.minute()
			}
			g.quietly(false)
			g.job("queued", "", time.Hour)
			g.job("queued", "", time.Hour) // the first may wait for a listener that looks free, as for any machine
			for range 3 {
				g.minute()
			}
			g.wantSent("start 1")
		})
		t.Run(c.name+"/stop", func(t *testing.T) {
			g := newGoneFixture(t, c.change)
			for range 10 {
				g.minute()
			}
			g.stopJobs(map[string]any{"id": 1, "status": "completed"})
			g.quietly(false)
			for range 3 {
				g.minute()
			}
			g.wantSent("deallocate 1")
		})
	}
}

// The peer's listener is up and free, but its registration is on no list that
// says anything about it now. A shared start waits for it, so a stop can't count
// on that start: the stop waits too, until a list settles it. Another listener
// of the peer works, so that the peer as a whole is not busy_unknown.
func TestSharedUnconfirmedPeer(t *testing.T) {
	for _, c := range []struct {
		name  string
		quiet func(*goneFixture) // before anything may be started or stopped
		then  func(*goneFixture)
	}{
		{"absent from an old list", func(g *goneFixture) { g.runner.Listener, g.listAge = true, 2*time.Minute }, func(*goneFixture) {}},
		{"list read before it came up", func(*goneFixture) {}, func(g *goneFixture) { g.runner.Listener, g.listAge = true, 50*time.Second }},
		{"list not read", func(g *goneFixture) { g.runner.Listener, g.unread = true, true }, func(*goneFixture) {}},
	} {
		fixture := func(t *testing.T) *goneFixture {
			return newGoneFixture(t, func(g *goneFixture) { g.current, g.works = true, true; c.quiet(g) })
		}
		t.Run(c.name+"/start", func(t *testing.T) {
			g := fixture(t)
			g.off(0)
			for range 3 {
				g.minute()
			}
			c.then(g)
			g.quietly(false)
			g.job("queued", "", time.Hour)
			g.job("queued", "", time.Hour) // the first has the listener that looks free
			g.minute()
			g.wantSent()
			if got := g.refusal(0, "start"); got != "route_covered" {
				t.Errorf("start refused %q, want route_covered", got)
			}
		})
		t.Run(c.name+"/stop", func(t *testing.T) {
			g := fixture(t)
			for range 11 {
				g.minute()
			}
			g.stopJobs(map[string]any{"id": 1, "status": "completed"})
			c.then(g)
			g.quietly(false)
			g.minute()
			g.wantSent()
			if got := g.refusal(0, "stop"); got != "last_on" {
				t.Errorf("stop refused %q, want last_on", got)
			}
			g.listAge, g.unread = 0, false
			for range 2 {
				g.minute()
			}
			g.wantSent("deallocate 1")
		})
	}
}

// A shared machine with one active and one disabled listener goes off with
// proof that the disabled one is offline, and never without its registration.
func TestSharedDisabledStop(t *testing.T) {
	for _, registered := range []bool{true, false} {
		t.Run(map[bool]string{true: "offline on the list", false: "registration missing"}[registered], func(t *testing.T) {
			l := newLiveFixtureN(t, 3)
			l.hub(func() {
				l.names[1], l.names[2] = "", ""
				if registered {
					l.names[2], l.runner[2].Online = "build-1-b", false
				}
			})
			l.up[0], l.up[1], l.up[2] = false, false, false
			l.exec("DELETE FROM runners WHERE machine_id IN (?, ?)", l.id[1], l.id[2])
			set := func(on bool) {
				l.set(func(s *api.ScalerSettings) {
					l.setUp(s)
					s.StopEnabled, s.StartEnabled = on, on
					s.Machines = s.Machines[:1]
					s.Machines[0].LinuxWakeLabels = []string{"size-s"}
				})
			}
			set(false)
			minute := func() {
				for range 3 {
					l.e.advance(20 * time.Second)
					h := testHost(buildN(0))
					h.OS, h.Arch = "linux", "amd64"
					rs := []api.RunnerState{
						{RootHash: strings.Repeat("a", 12), Name: "build-1-a", GitHubRunnerID: 101, Scope: "acme", Listener: true},
						{RootHash: strings.Repeat("c", 12), Name: "build-1-b", GitHubRunnerID: 103, Scope: "acme", ServiceState: api.ServiceDisabled},
					}
					if code, out := l.e.heartbeat(l.token[0], api.Heartbeat{SentAt: l.e.now(), Host: h, RunnersOK: true, Runners: rs}); code != 200 {
						t.Fatalf("heartbeat: %d %s", code, out)
					}
				}
				l.e.advance(time.Second)
				l.sync()
				l.sample()
				l.e.srv.Wait()
				l.look()
			}
			for range 11 {
				minute()
			}
			l.stopJobs(map[string]any{"id": 1, "status": "completed"})
			set(true)
			for range 2 {
				minute()
			}
			t.Logf("sent %q, refused %q", l.az.calls(), l.refusal(0, "stop"))
			if registered {
				l.wantSent("deallocate 1")
			} else {
				l.wantSent()
			}
		})
	}
}
