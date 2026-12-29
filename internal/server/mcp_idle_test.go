package server

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// idleFixture is one machine, build-1, whose times are said from start.
type idleFixture struct {
	t           *testing.T
	e           *testEnv
	m           api.EnrollResponse
	goos        string
	scope       string
	start, boot time.Time
	noList      bool          // reports are without a list of runners
	agent       time.Duration // its clock is ahead by this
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

// beat reports runners: the last digit of its root hash, "=x" when its name
// does not end in that, "#7" for GitHub's id, and how it is. "a" has no job,
// "a!" has one, "a-" has no listener, "a?" can't be seen for sure.
func (f *idleFixture) beat(runners ...string) *idleFixture {
	f.t.Helper()
	h := testHost("build-1")
	h.OS, h.UptimeS = f.goos, uint64(f.e.now().Sub(f.boot)/time.Second)
	hb := api.Heartbeat{SentAt: f.e.now().Add(f.agent), Host: h, RunnersOK: !f.noList}
	for _, r := range runners {
		one := api.RunnerState{RootHash: strings.Repeat("0", 11) + r[:1], Scope: f.scope, Listener: !strings.HasSuffix(r, "-"), Busy: strings.HasSuffix(r, "!")}
		if strings.HasSuffix(r, "?") {
			one.Exposed = []string{api.ExposedUnknown}
		}
		name, id, _ := strings.Cut(strings.TrimRight(r, "!-?"), "#")
		one.Name, one.GitHubRunnerID = "build-1-"+name[len(name)-1:], idOf(id)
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

func idOf(s string) int64 {
	id, _ := strconv.ParseInt(s, 10, 64)
	return id
}

// listed is that GitHub's list of the repository is read now and has these
// runners, each "a#7": build-1-a with the id 7.
func (f *idleFixture) listed(runners ...string) *idleFixture {
	f.t.Helper()
	list := []github.Runner{}
	for _, r := range runners {
		name, id, _ := strings.Cut(r, "#")
		list = append(list, github.Runner{ID: idOf(id), Name: "build-1-" + name})
	}
	if err := f.e.st.SaveGitHubRunners(f.t.Context(), "acme/web", list, f.e.now()); err != nil {
		f.t.Fatal(err)
	}
	return f
}

// owned is the same for the owner's runner groups.
func (f *idleFixture) owned(runners ...string) *idleFixture {
	f.t.Helper()
	g := store.RunnerGroup{ID: 7, Name: "ci", Repos: []string{"acme/web"}, Members: map[int64][]string{}, Names: map[int64]string{}}
	for _, r := range runners {
		name, id, _ := strings.Cut(r, "#")
		g.Members[idOf(id)], g.Names[idOf(id)] = sizeS, "build-1-"+name
	}
	if err := f.e.st.SaveRunnerGroups(f.t.Context(), "acme", store.RunnerGroupSnapshot{AttemptAt: f.e.now(), Watched: []string{"acme/web"}, LastOK: true, Groups: []store.RunnerGroup{g}}); err != nil {
		f.t.Fatal(err)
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
	f.at(20).beat("a").want("a boot between two reports", "since 20, reported 20", "a: since 20, reported 20")
	f.boot = f.start.Add(25 * time.Second)
	f.noList = true
	f.at(30).beat().want("no list of runners since the boot", "no_report", "a: no_report")
}

func TestIdleSinceWithoutAList(t *testing.T) {
	f := newIdleFixture(t)
	f.beat("a")
	f.noList = true
	f.at(20).beat().want("an old list", "since 0, reported 0")
	f.at(31).beat().want("over 30 s old", "no_report", "a: no_report")
}

func TestIdleSinceOfARefusedAgent(t *testing.T) {
	f := newIdleFixture(t)
	f.beat("a")
	f.at(10)
	if err := f.e.st.RecordRefusal(t.Context(), f.m.MachineID, f.e.now(), store.Refusal{ProtocolVersion: 1, Reason: api.ReasonAgentTooOld}); err != nil {
		t.Fatal(err)
	}
	f.want("refused", "no_report", "a: no_report")
	f.at(20).beat("a").want("accepted again", "since 0, reported 20")
}

func TestIdleSinceOfANewRegistration(t *testing.T) {
	f := newIdleFixture(t)
	f.beat("a#1")
	f.at(10).beat("a=b#2").want("in the same folder", "since 10, reported 10")
	f.at(20).beat("a=b#2").want("the next report", "since 10, reported 20")
	f.at(30).beat("a=b#2")
	f.agent = time.Minute // only the server's clock is set back
	f.at(15).beat("a=c#3").want("another, and the clock is set back", "since 15, reported 15")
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

func TestIdleSinceWhenSilentWithoutRunners(t *testing.T) {
	f := newIdleFixture(t)
	f.beat()
	f.at(31).want("silent", "no_report")
}

const idleDay = 24 * 60 * 60

func TestIdleSinceOfAMissingRunner(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(f *idleFixture)
	}{
		{"reported again", func(f *idleFixture) {
			f.beat("a", "b!")
			f.at(10).beat("a").want("missing", "runner_missing", "a: since 0, reported 10")
			f.at(20).beat("a", "b").want("back", "since 20, reported 20")
			f.at(30).beat("a").want("missing again", "runner_missing")
		}},
		{"in another folder", func(f *idleFixture) {
			f.beat("a", "b#7")
			f.at(10).beat("a", "c=b#7").want("in the same report", "since 10, reported 10")
			f.at(20).beat("a").want("missing", "runner_missing")
			f.at(30).beat("a", "d=b#7").want("later", "since 30, reported 30")
		}},
		{"another one in its folder", func(f *idleFixture) {
			f.beat("a", "b#7")
			f.at(10).beat("a")
			f.at(20).beat("a", "b=c#8").want("its folder is used again", "since 20, reported 20")
		}},
		{"another id with its name", func(f *idleFixture) {
			f.listed("a#1", "b#7").beat("a#1", "b#7")
			f.at(10).beat("a#1", "c=b#8").want("registered again elsewhere", "runner_missing")
			f.at(20).beat("a#1", "c=b#8").listed("a#1", "b#8").want("GitHub has only the new one", "since 10, reported 20")
		}},
		{"another name with its id", func(f *idleFixture) {
			f.listed("a#1", "b#7").beat("a#1", "b#7")
			f.at(10).beat("a#1")
			f.at(20).beat("a#1").listed("a#1", "x#7").want("GitHub has another one", "since 10, reported 20")
		}},
		{"removed at GitHub", func(f *idleFixture) {
			f.listed("a#1", "b#2").beat("a", "b!")
			f.at(10).beat("a").want("GitHub's list is from before", "runner_missing")
			f.at(20).beat("a").listed("a#1", "B#2").want("GitHub still has it", "runner_missing")
			f.at(30).beat("a").listed("a#1").want("GitHub no longer has it", "since 10, reported 30", "a: since 0, reported 30")
		}},
		{"a read that began before", func(f *idleFixture) {
			f.listed("a#1", "b#2").beat("a", "b")
			f.at(10).beat("a").listed("a#1").want("read when it went missing", "runner_missing")
		}},
		{"the last one", func(f *idleFixture) {
			f.listed("a#1").beat("a!")
			f.at(10).beat().want("missing", "runner_missing")
			f.at(20).beat().listed().want("removed", "no_runners")
		}},
		{"only down", func(f *idleFixture) {
			f.listed("a#1", "b#2").beat("a", "b")
			f.at(10).beat("a")
			f.at(20).listed("a#1", "b#2")
			f.at(9*idleDay).beat("a").listed("a#1", "b#2").want("days later", "runner_missing")
			// GitHub refuses the list from here on, or it is no longer watched.
			if err := f.e.st.ClearGitHubRunners(f.t.Context(), "Acme/web"); err != nil {
				f.t.Fatal(err)
			}
			f.want("a refusal ends nothing", "runner_missing")
			f.at(10*idleDay).beat("a").want("a day after the last list", "runner_missing")
			f.at(10*idleDay+1).beat("a").want("over a day after it", fmt.Sprintf("since %d, reported %d", 10*idleDay, 10*idleDay+1))
			f.at(10*idleDay+10).beat("a").listed("a#1", "b#2").want("GitHub has it again", "runner_missing")
		}},
		{"no list at all", func(f *idleFixture) {
			f.beat("a", "b")
			f.at(10).beat("a")
			f.at(idleDay+10).beat("a").want("a day", "runner_missing")
			f.at(idleDay+11).beat("a").want("over a day", fmt.Sprintf("since %d, reported %d", idleDay+10, idleDay+11))
		}},
		{"the clock is set back", func(f *idleFixture) {
			f.beat("a", "b")
			f.at(10).beat("a")
			f.at(-3600).beat("a").want("missing", "runner_missing")
			f.at(-3590).beat("a", "b").want("back", "since -3590, reported -3590")
		}},
		{"an organization's under a repository", func(f *idleFixture) {
			f.listed("a#1").beat("a", "b")
			f.at(10).beat("a")
			f.at(20).beat("a").listed("a#1").want("the repository's list never had it", "runner_missing")
			f.at(30).beat("a").owned("b#2").want("its owner has it", "runner_missing")
			f.at(40).beat("a").owned().want("neither has it", "since 10, reported 40")
		}},
		{"an organization's", func(f *idleFixture) {
			f.scope = "acme"
			f.owned("a#1").beat("a", "b")
			f.at(10).beat("a").want("the list is from before", "runner_missing")
			f.at(20).beat("a").owned("a#1", "b#2").want("its owner has it", "runner_missing")
			f.at(30).beat("a").listed("a#1").want("a repository's list says nothing", "runner_missing")
			f.at(40).beat("a").owned("a#1").want("its owner no longer has it", "since 10, reported 40")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(newIdleFixture(t)) })
	}
}

// of is what list_machines says of each machine, by id.
func (f *idleFixture) of() map[string]string {
	f.t.Helper()
	got := map[string]string{}
	for _, m := range items(structured(f.t, callTool(f.t, f.e.srv, "list_machines", nil)), "items") {
		m := m.(map[string]any)
		got[m["id"].(string)] = f.say(m["idle"])
	}
	return got
}

func TestIdleSinceOfARunnerThatMoved(t *testing.T) {
	for _, first := range []bool{true, false} { // the new machine reports it before, or after, the old one does not
		f := newIdleFixture(t)
		f.beat("a", "b#7")
		from, to := f.m, f.e.mustEnroll()
		steps := []func(){func() { f.m = to; f.beat("c=b#7") }, func() { f.m = from; f.beat("a") }}
		if !first {
			slices.Reverse(steps)
		}
		f.at(10)
		for _, step := range steps {
			step()
		}
		want := "since 10, reported 10"
		if first { // only a report from after it went counts
			want = "runner_missing"
		}
		if got := f.of()[from.MachineID]; got != want {
			t.Errorf("the new machine first %v: %q, want %q", first, got, want)
		}
		f.m = to
		f.at(20).beat("c=b#7")
		if got := f.of(); got[from.MachineID] != "since 10, reported 10" || got[to.MachineID] != "since 10, reported 20" {
			t.Errorf("the new machine first %v, its next report: %v", first, got)
		}
	}
}

// What another machine said of the runner before accounts for nothing: it went
// silent, was refused, or started again and can't see its runners. Its next
// report of the runner does, also when that says what its last one said.
func TestIdleSinceWithAnOldReportElsewhere(t *testing.T) {
	for name, then := range map[string]func(f *idleFixture){
		"silent": func(f *idleFixture) { f.at(100) },
		"refused": func(f *idleFixture) {
			if err := f.e.st.RecordRefusal(t.Context(), f.m.MachineID, f.at(5).e.now(), store.Refusal{ProtocolVersion: 1, Reason: api.ReasonAgentTooOld}); err != nil {
				t.Fatal(err)
			}
		},
		"started again": func(f *idleFixture) {
			f.boot, f.noList = f.at(5).e.now(), true
			f.at(8).beat()
			f.boot, f.noList = f.start.Add(-time.Hour), false
		},
		"the clock was set back": func(f *idleFixture) { f.at(-3600) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newIdleFixture(t)
			f.boot = f.start.Add(-2 * time.Hour)
			f.beat("b#7")
			old, m := f.m, f.e.mustEnroll()
			then(f)
			s := int(f.e.now().Sub(f.start) / time.Second)
			f.m = m
			f.beat("a", "b#7").at(s + 10).beat("a")
			if got := f.of()[m.MachineID]; got != "runner_missing" {
				t.Errorf("%q, want runner_missing", got)
			}
			f.m = old
			f.at(s + 12).beat("b#7")
			if got, want := f.of()[m.MachineID], fmt.Sprintf("since %d, reported %d", s+10, s+10); got != want {
				t.Errorf("after the other machine's next report: %q, want %q", got, want)
			}
		})
	}
}

// Whoever asks while a runner goes and comes back finds it missing or busy.
func TestIdleSinceReadsOneMoment(t *testing.T) {
	f := newIdleFixture(t)
	f.beat("a", "b!")
	// The reports are made here: only the test's own goroutine may stop it.
	done, read := make(chan struct{}), make(chan error, 1)
	go func() {
		read <- func() error {
			for asked := 0; ; asked++ {
				rows, err := f.e.st.ListMachines(t.Context())
				if err != nil {
					return err
				}
				idle, _, err := f.e.srv.idleTimes(t.Context(), rows, f.e.now())
				if err != nil {
					return err
				}
				if got := idle[f.m.MachineID]; got.Unknown != "busy" && got.Unknown != "runner_missing" {
					return fmt.Errorf("after %d answers: %+v", asked, got)
				}
				select {
				case <-done:
					return nil
				default:
				}
			}
		}()
	}()
	// Also when a report stops the test: the reads end before the store closes.
	defer func() {
		close(done)
		if err := <-read; err != nil {
			t.Error(err)
		}
	}()
	for range 100 {
		f.beat("a").beat("a", "b!")
	}
}

// The poller's own reads: only a list that GitHub gave can end it.
func TestIdleSinceAfterAPoll(t *testing.T) {
	f := newIdleFixture(t)
	f.listed("a#1", "b#2").beat("a", "b")
	f.at(10).beat("a")
	status, body := 0, ""
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	defer fake.Close()
	client, err := github.New(fake.URL, "asa_TESTPOLL", "test")
	if err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		status     int
		body, want string
	}{
		{403, `{}`, "runner_missing"},
		{500, `{}`, "runner_missing"},
		{200, `{"total_count":2,"runners":[{"id":1,"name":"build-1-a"},{"id":2,"name":"build-1-b"}]}`, "runner_missing"},
		{404, `{}`, "runner_missing"},
		{200, `{"total_count":0,"runners":[]}`, "since 10, reported 60"},
	} {
		f.at(20 + 10*i).beat("a")
		status, body = tc.status, tc.body
		p := &pollCycle{server: f.e.srv, ctx: t.Context(), client: client, now: f.e.now().UTC()}
		p.refreshRunners("acme/web")
		f.want(fmt.Sprint("answer ", i, " is ", tc.status), tc.want)
	}
}
