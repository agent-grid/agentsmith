package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// idleFixture is one machine, build-1, whose times are said from start.
type idleFixture struct {
	t           *testing.T
	e           *testEnv
	m           api.EnrollResponse
	goos        string
	scope       string
	start, boot time.Time
}

func newIdleFixture(t *testing.T) *idleFixture {
	t.Helper()
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	return &idleFixture{t: t, e: e, m: e.mustEnroll(), goos: "linux", scope: "acme/web", start: e.now(), boot: e.now().Add(-time.Hour)}
}

// at moves the clock to s seconds after start.
func (f *idleFixture) at(s int) *idleFixture {
	f.e.advance(f.start.Add(time.Duration(s) * time.Second).Sub(f.e.now()))
	return f
}

// beat reports runners, each a hex digit and how it is: "a" has no job, "a!"
// has one, "a-" has no listener, "a?" can't be seen for sure.
func (f *idleFixture) beat(runners ...string) *idleFixture {
	f.t.Helper()
	h := testHost("build-1")
	h.OS, h.UptimeS = f.goos, uint64(f.e.now().Sub(f.boot)/time.Second)
	hb := api.Heartbeat{SentAt: f.e.now(), Host: h, RunnersOK: true}
	for _, r := range runners {
		one := api.RunnerState{RootHash: strings.Repeat("0", 11) + r[:1], Name: "build-1-" + r[:1], Scope: f.scope, Listener: true}
		switch r[1:] {
		case "!":
			one.Busy = true
		case "-":
			one.Listener = false
		case "?":
			one.Exposed = []string{api.ExposedUnknown}
		}
		hb.Runners = append(hb.Runners, one)
	}
	if code, out := f.e.heartbeat(f.m.AgentToken, hb); code != http.StatusOK {
		f.t.Fatalf("heartbeat: %d %s", code, out)
	}
	return f
}

// say is an idle as "since 0, reported 10" or its reason.
func (f *idleFixture) say(v any) string {
	f.t.Helper()
	m, _ := v.(map[string]any)
	if u, ok := m["unknown"]; ok && len(m) == 1 {
		return fmt.Sprint(u)
	}
	s := func(k string) int {
		at, err := time.Parse(time.RFC3339, fmt.Sprint(m[k]))
		if err != nil || len(m) != 2 {
			f.t.Fatalf("idle has neither form: %v", v)
		}
		return int(at.Sub(f.start) / time.Second)
	}
	return fmt.Sprintf("since %d, reported %d", s("since"), s("reported_at"))
}

// want checks the machine's idle in list_machines and in get_machine, and with
// runners also each runner's, by the last digit of its root hash.
func (f *idleFixture) want(name, machine string, runners ...string) {
	f.t.Helper()
	list := items(structured(f.t, callTool(f.t, f.e.srv, "list_machines", nil)), "items")
	if len(list) != 1 {
		f.t.Fatalf("%s: %d machines", name, len(list))
	}
	if got := f.say(list[0].(map[string]any)["idle"]); got != machine {
		f.t.Errorf("%s: list_machines says %q, want %q", name, got, machine)
	}
	one := structured(f.t, callTool(f.t, f.e.srv, "get_machine", map[string]any{"machine": f.m.MachineID}))
	if got := f.say(one["machine"].(map[string]any)["idle"]); got != machine {
		f.t.Errorf("%s: get_machine says %q, want %q", name, got, machine)
	}
	if runners == nil {
		return
	}
	got := map[string]string{}
	for _, r := range items(one, "runners") {
		r := r.(map[string]any)
		root := r["root_hash"].(string)
		got[root[len(root)-1:]] = f.say(r["idle"])
	}
	want := map[string]string{}
	for _, r := range runners {
		id, idle, _ := strings.Cut(r, ": ")
		want[id] = idle
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		f.t.Errorf("%s: runners %v, want %v", name, got, want)
	}
}

// listed is that GitHub's list of the repository was read now and has names.
func (f *idleFixture) listed(names ...string) *idleFixture {
	f.t.Helper()
	if err := f.e.st.PutState(f.t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: f.e.now()}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.e.st.DB.Exec(`DELETE FROM gh_runners`); err != nil {
		f.t.Fatal(err)
	}
	for i, n := range names {
		if _, err := f.e.st.DB.Exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
			VALUES ('acme/web', ?, ?, 'Linux', 'online', 0, '[]', ?)`, 101+i, n, f.e.now().Unix()); err != nil {
			f.t.Fatal(err)
		}
	}
	return f
}

func TestIdleSince(t *testing.T) {
	f := newIdleFixture(t)
	f.want("never reported", "no_report")
	f.beat("a!", "b").want("a job runs", "busy", "a: busy", "b: since 0, reported 0")
	f.at(10).beat("a", "b").want("the job ended", "since 10, reported 10", "a: since 10, reported 10", "b: since 0, reported 10")
	f.at(20).beat("a", "b").want("still idle", "since 10, reported 20")
	f.at(25).want("between two reports", "since 10, reported 20")
	f.at(30).beat("a", "b", "c").want("a runner joins", "since 30, reported 30", "a: since 10, reported 30", "b: since 0, reported 30", "c: since 30, reported 30")
	f.at(40).beat("a", "b-", "c").want("no listener", "no_listener", "a: since 10, reported 40", "b: no_listener", "c: since 30, reported 40")
	f.at(50).beat("a!", "b-", "c").want("two reasons", "busy")
	f.at(60).beat("a", "b", "c").want("all are back", "since 60, reported 60")
}

func TestIdleSinceOverAGap(t *testing.T) {
	f := newIdleFixture(t)
	f.beat("a")
	f.at(30).want("30 s without a report", "since 0, reported 0")
	f.beat("a").want("a restart of the agent within 30 s", "since 0, reported 30")

	// The server starts again on the same data.
	srv, err := New(f.e.srv.Cfg, f.e.st, f.e.srv.Log)
	if err != nil {
		t.Fatal(err)
	}
	srv.Now = f.e.now
	list := items(structured(t, callTool(t, srv, "list_machines", nil)), "items")
	if got := f.say(list[0].(map[string]any)["idle"]); got != "since 0, reported 30" {
		t.Errorf("after a start of the server: %q", got)
	}

	f.at(61).want("over 30 s without a report", "no_report", "a: no_report")
	f.beat("a").want("the first report after it", "since 61, reported 61")
	f.at(71).beat("a").want("and the next", "since 61, reported 71")
}

func TestIdleSinceIsNotBeforeTheBoot(t *testing.T) {
	f := newIdleFixture(t)
	f.beat("a")
	f.boot = f.start.Add(15 * time.Second)
	f.at(20).beat("a").want("a boot between two reports", "since 15, reported 20", "a: since 15, reported 20")
}

func TestIdleSinceNeedsProof(t *testing.T) {
	f := newIdleFixture(t)
	f.goos = "windows"
	f.beat("a?", "b").want("a runner that can't be seen", "not_proven", "a: not_proven", "b: since 0, reported 0")
}

func TestIdleSinceWithoutRunners(t *testing.T) {
	f := newIdleFixture(t)
	f.beat().want("no runners", "no_runners")
}

func TestIdleSinceOfAMissingRunner(t *testing.T) {
	t.Run("reported again", func(t *testing.T) {
		f := newIdleFixture(t)
		f.beat("a", "b!")
		f.at(10).beat("a").want("missing", "runner_missing", "a: since 0, reported 10")
		f.at(20).beat("a", "b").want("back", "since 20, reported 20")
	})
	t.Run("removed at GitHub", func(t *testing.T) {
		f := newIdleFixture(t)
		f.beat("a", "b!")
		f.at(5).listed("build-1-a")
		f.at(10).beat("a").want("GitHub's list is from before", "runner_missing")
		f.at(20).beat("a").listed("build-1-a", "Build-1-B").want("GitHub still has it", "runner_missing")
		f.at(30).beat("a").listed("build-1-a").want("GitHub no longer has it", "since 10, reported 30", "a: since 0, reported 30")
	})
	t.Run("an error is no list", func(t *testing.T) {
		f := newIdleFixture(t)
		f.beat("a", "b")
		f.at(10).beat("a")
		f.at(20).beat("a").listed("build-1-a")
		if err := f.e.st.PutState(t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: f.e.now(), Error: "unreachable"}); err != nil {
			t.Fatal(err)
		}
		f.want("the read failed", "runner_missing")
	})
	t.Run("the last one", func(t *testing.T) {
		f := newIdleFixture(t)
		f.beat("a!")
		f.at(10).beat().want("missing", "runner_missing")
		f.at(20).beat().listed().want("removed", "no_runners")
	})
	t.Run("after a day", func(t *testing.T) {
		const day = 24 * 60 * 60
		f := newIdleFixture(t)
		f.beat("a", "b")
		f.at(5).listed("build-1-a", "build-1-b")
		f.at(10).beat("a")
		f.at(day).beat("a")
		f.at(day+10).beat("a").want("a day, and no list since", "runner_missing")
		f.at(day+11).beat("a").want("over a day, and no list since", fmt.Sprintf("since %d, reported %d", day, day+11))
		f.at(day+20).beat("a").listed("build-1-a", "build-1-b").want("GitHub still has it: it is only down", "runner_missing")
		f.at(9*day).beat("a").want("days later", "runner_missing")
		if err := f.e.st.PutState(t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: f.e.now(), Error: "unreachable"}); err != nil {
			t.Fatal(err)
		}
		f.want("a failed read ends nothing", "runner_missing")
		f.at(9*day+10).beat("a").listed("build-1-a").want("GitHub no longer has it", fmt.Sprintf("since %d, reported %d", 9*day, 9*day+10))
	})
	t.Run("another machine's", func(t *testing.T) {
		f := newIdleFixture(t)
		f.beat("a", "b")
		f.at(10).beat("a")
		first := f.m
		f.m = f.e.mustEnroll()
		f.beat("a")
		got := map[string]string{}
		for _, m := range items(structured(t, callTool(t, f.e.srv, "list_machines", nil)), "items") {
			m := m.(map[string]any)
			got[m["id"].(string)] = f.say(m["idle"])
		}
		if got[first.MachineID] != "runner_missing" || got[f.m.MachineID] != "since 10, reported 10" {
			t.Errorf("idle by machine: %v", got)
		}
	})
}

// An organization's runner is on the owner's list, whose read must be newer too.
func TestIdleSinceOfAMissingOrgRunner(t *testing.T) {
	n := newNoAgentFixture(t)
	f := &idleFixture{t: t, e: n.e, m: n.build, goos: "linux", scope: "acme", start: n.e.now(), boot: n.e.now().Add(-time.Hour)}
	groups := func(names ...string) {
		t.Helper()
		g := store.RunnerGroup{ID: 7, Name: "ci", Repos: []string{"acme/web"}, Members: map[int64][]string{}, Names: map[int64]string{}, States: map[int64]store.RunnerState{}}
		for i, name := range names {
			g.Members[int64(301+i)], g.Names[int64(301+i)] = sizeS, name
		}
		if _, err := f.e.st.DB.Exec(`DELETE FROM github_runner_groups`); err != nil {
			t.Fatal(err)
		}
		if err := f.e.st.SaveRunnerGroups(t.Context(), "acme", store.RunnerGroupSnapshot{AttemptAt: f.e.now(), Credential: budgetKey("asa_TESTPOLL"),
			Watched: []string{"acme/web"}, LastOK: true, Groups: []store.RunnerGroup{g}}); err != nil {
			t.Fatal(err)
		}
	}
	// The fixture's runners go, and GitHub's list no longer has them.
	f.at(10).beat("e", "f")
	f.at(20).beat("e", "f")
	groups("build-1-e", "build-1-f")
	f.want("the fixture's runners are removed", "since 10, reported 20")

	f.at(30).beat("e").want("the list is from before", "runner_missing")
	f.at(40).beat("e")
	groups("build-1-e", "build-1-f")
	f.want("the owner still has it", "runner_missing")
	f.at(50).beat("e")
	groups("build-1-e")
	f.want("the owner no longer has it", "since 30, reported 50")
}
