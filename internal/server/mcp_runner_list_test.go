package server

import (
	"context"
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
	for _, ahead := range []time.Duration{0, 10 * time.Minute, -10 * time.Minute} {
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

// A time from before the server's clock was set back is not given: it would
// look like a new one.
func TestMCPRunnerListTimeClockSetBack(t *testing.T) {
	f := newIdleFixture(t)
	f.at(3600).beat("a")
	f.at(0)
	f.wantList("ahead of the clock", "as of none, not current, seen 3600")
	if err := f.e.st.ForgetReadsAhead(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.noList = true
	f.at(10).beat()
	f.wantList("a failed scan since", "as of none, not current, seen 10")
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
