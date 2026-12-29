package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// list is get_machine's runner list as "as of 10, current, seen 10", in
// seconds after start: of when it is, whether it is current, and last_seen_at.
func (f *idleFixture) list() string {
	f.t.Helper()
	one := structured(f.t, callTool(f.t, f.e.srv, "get_machine", map[string]any{"machine": f.m.MachineID}))
	s := func(v any) string {
		if v == nil {
			return "none"
		}
		at, err := time.Parse(time.RFC3339, fmt.Sprint(v))
		if err != nil {
			f.t.Fatal(err)
		}
		return fmt.Sprint(int(at.Sub(f.start) / time.Second))
	}
	current := "not current"
	if one["runners_current"].(bool) {
		current = "current"
	}
	return fmt.Sprintf("as of %s, %s, seen %s", s(one["runners_as_of"]), current, s(one["machine"].(map[string]any)["last_seen_at"]))
}

func (f *idleFixture) wantList(name, want string) {
	f.t.Helper()
	if got := f.list(); got != want {
		f.t.Errorf("%s: %s, want %s", name, got, want)
	}
}

// get_machine says of when its runner list is and whether it is current: a
// heartbeat whose scan failed moves last_seen_at and leaves the runners.
func TestMCPRunnerListTime(t *testing.T) {
	// The times are the server's, whatever the agent's clock says.
	for _, ahead := range []time.Duration{0, 4 * time.Minute, -10 * time.Minute} {
		t.Run(fmt.Sprint("agent clock ahead by ", ahead), func(t *testing.T) {
			f := newIdleFixture(t)
			f.agent = ahead
			f.wantList("never reported", "as of none, not current, seen none")
			f.noList = true
			f.at(5).beat()
			f.wantList("no list yet", "as of none, not current, seen 5")
			f.noList = false
			f.at(10).beat("a")
			f.wantList("a list", "as of 10, current, seen 10")
			f.at(20).beat("a!")
			f.wantList("the next list", "as of 20, current, seen 20")
			f.noList = true
			f.at(30).beat()
			f.wantList("a failed scan", "as of 20, not current, seen 30")
			f.at(80).beat()
			f.wantList("more failed scans", "as of 20, not current, seen 80")
			f.noList = false
			f.at(90).beat("a")
			f.wantList("a list again", "as of 90, current, seen 90")
			f.at(90 + 91)
			f.wantList("silent since", "as of 90, not current, seen 90")
		})
	}
}

// A list without runners has no time of its own once it is not current.
func TestMCPRunnerListTimeEmpty(t *testing.T) {
	f := newIdleFixture(t)
	f.at(10).beat()
	f.wantList("an empty list", "as of 10, current, seen 10")
	f.noList = true
	f.at(20).beat()
	f.wantList("a failed scan", "as of none, not current, seen 20")
}

// A list older than the stored one is not applied, so its heartbeat leaves the
// list's time.
func TestMCPRunnerListTimeOutOfOrder(t *testing.T) {
	f := newIdleFixture(t)
	f.at(10).beat("a")
	f.agent = -time.Minute
	f.at(20).beat("a!")
	f.wantList("an older list", "as of 10, not current, seen 20")
}

// A sent_at that the server had to rewrite orders nothing, so a list that was
// held up on the way can take the place of a newer one: none is current then.
func TestMCPRunnerListTimeRewritten(t *testing.T) {
	f := newIdleFixture(t)
	f.at(10).beat("a!") // a usable one first
	f.agent = 10 * time.Minute
	f.at(20).beat("a!")
	f.wantList("too far ahead", "as of 20, not current, seen 20")
	f.at(22).beat("a") // scanned before the last one
	f.wantList("one that was held up", "as of 22, not current, seen 22")
	// Just over the limit: one held up for long enough is not rewritten, but the
	// one it takes the place of was. The next one is current, also when a scan
	// failed in between.
	for _, failed := range []bool{false, true} {
		f = newIdleFixture(t)
		f.agent = 312 * time.Second
		f.at(10).beat("a!")
		f.wantList("just too far ahead", "as of 10, not current, seen 10")
		if failed {
			f.noList = true
			f.at(12).beat()
			f.noList = false
		}
		f.agent = 299 * time.Second // sent at 0 by the same clock
		f.at(13).beat("a")
		f.wantList("one held up for long", "as of 13, not current, seen 13")
		f.at(23).beat("a!")
		f.wantList("the next one", "as of 23, current, seen 23")
	}
	// A failed scan was held up too and came first: its sent_at is usable by then,
	// and above the rewritten one.
	f = newIdleFixture(t)
	f.agent = 312 * time.Second
	f.at(10).beat("a!")
	f.agent, f.noList = 299*time.Second, true // sent at 12
	f.at(25).beat()
	f.agent, f.noList = 286*time.Second, false // sent at 0
	f.at(26).beat("a")
	f.wantList("one held up behind a failed scan", "as of 26, not current, seen 26")
	f.agent = 299 * time.Second
	f.at(36).beat("a!")
	f.wantList("the next one", "as of 36, current, seen 36")
	// Both clocks were an hour ahead, and the server's was set right: the newest
	// usable sent_at is from before that.
	f = newIdleFixture(t)
	f.at(3600).beat("a")
	f.at(0)
	if err := f.e.st.ForgetReadsAhead(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.agent = 312 * time.Second
	f.at(10).beat("a!")
	f.agent = 299 * time.Second // sent at 0 by the same clock
	f.at(13).beat("a")
	f.wantList("one held up after the server's clock was set back", "as of 13, not current, seen 13")
	f.at(23).beat("a!")
	f.wantList("the next one", "as of 23, current, seen 23")
	// The server had the same wrong clock, and only it was set back.
	f = newIdleFixture(t)
	f.at(3600).beat("a")
	f.agent = time.Hour
	f.at(0).beat("a")
	f.wantList("only the server's clock set back", "as of 0, not current, seen 0")

	f = newIdleFixture(t)
	f.at(10)
	hb := api.Heartbeat{Host: testHost("build-1"), RunnersOK: true}
	if code, out := f.e.heartbeat(f.m.AgentToken, hb); code != 200 {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	f.wantList("no sent_at", "as of 10, not current, seen 10")
	f.at(13).beat("a")
	f.wantList("after one without a sent_at", "as of 13, not current, seen 13")
	f.at(23).beat("a")
	f.wantList("the next one", "as of 23, current, seen 23")

	f = newIdleFixture(t)
	f.agent = 312 * time.Second
	f.at(10).beat()
	f.agent = 299 * time.Second
	f.at(13).beat("a")
	f.wantList("after one without runners", "as of 13, not current, seen 13")
}

// A time from before the server's clock was set back is not given, then or
// once the clock gets there: it would look like a new one.
func TestMCPRunnerListTimeClockSetBack(t *testing.T) {
	forget := func(f *idleFixture) {
		if err := f.e.st.ForgetReadsAhead(t.Context()); err != nil { // as each fast queue read does
			t.Fatal(err)
		}
	}
	// The agent's clock was wrong with the server's, or was right.
	for _, ahead := range []time.Duration{0, -time.Hour} {
		f := newIdleFixture(t)
		f.agent = ahead
		f.at(3600).beat("a")
		f.at(0)
		f.wantList("ahead of the clock", "as of none, not current, seen 3600")
		forget(f)
		f.wantList("forgotten", "as of none, not current, seen -31")
		f.at(-2)
		f.wantList("set back again", "as of none, not current, seen -31")
		f.noList = true
		f.at(10).beat()
		f.wantList("a failed scan since", "as of none, not current, seen 10")
		f.at(3605).beat()
		f.wantList("the clock is there again", "as of none, not current, seen 3605")
		f.want("the clock is there again", "no_report", "a: no_report")
		f.noList = false
		f.at(3610).beat("a")
		f.wantList("a list again", "as of 3610, current, seen 3610")
		f.want("a list again", "since 3610, reported 3610")
	}
}

// An agent that is refused reports nothing: its last list is not current.
func TestMCPRunnerListTimeRefused(t *testing.T) {
	f := newIdleFixture(t)
	f.at(10).beat("a")
	f.at(20)
	hb := api.Heartbeat{SentAt: f.e.now(), Host: testHost("build-1"), ProtocolVersion: 99, RunnersOK: true}
	if code, _ := f.e.heartbeat(f.m.AgentToken, hb); code != 426 {
		t.Fatalf("heartbeat: %d, want 426", code)
	}
	f.wantList("refused", "as of 10, not current, seen 10")
}
