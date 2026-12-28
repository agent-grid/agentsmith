package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The read API shows the local pause of a machine (SPEC.md §3.10), and never
// an old look as how things are now.
func TestMachinePause(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.login()
	er := e.mustEnroll()
	id := strings.Repeat("a", 32)
	beat := func(look any) {
		t.Helper()
		e.advance(10 * time.Second)
		hb := map[string]any{"protocol_version": api.ProtocolVersion, "sent_at": e.now(), "host": testHost("build-1"), "samples": []any{}, "runners_ok": false}
		if look != nil {
			hb["pause"] = look
		}
		if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	want := func(step, state, reason, open string) api.MachinePause {
		t.Helper()
		list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
		one := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+er.MachineID, nil))
		for _, p := range []api.MachinePause{list.Items[0].Pause, one.Machine.Pause} {
			got := ""
			if p.LastOpen != nil {
				got = p.LastOpen.State
			}
			if p.State != state || p.Reason != reason || got != open {
				t.Fatalf("%s: %+v, last %+v, open %+v", step, p, p.Last, p.LastOpen)
			}
		}
		return one.Machine.Pause
	}
	look := func(state string, uptime int) map[string]any {
		return map[string]any{"state": state, "boot": "0123456789ab", "uptime_s": uptime, "id": id, "at": e.now().Add(10 * time.Second)}
	}

	beat(nil)
	want("an older agent", api.PauseNotReported, "", "")
	beat(look(api.PauseIdle, 100))
	want("idle", api.PauseIdle, "", "")
	e.advance(time.Hour)
	if p := want("silent", api.PauseUnknown, api.PauseOld, ""); p.Last == nil || p.Last.State != api.PauseIdle {
		t.Fatalf("the last look is gone: %+v", p.Last)
	}
	sealed := look(api.PauseSealed, 200)
	sealed["code"], sealed["reason"] = "<script>", "/home/runner/x"
	beat(sealed)
	if p := want("sealed", api.PauseSealed, "", api.PauseSealed); p.Last.Code != api.PauseOtherCode || p.Last.Reason != "" || p.Last.ID != id {
		t.Fatalf("%+v", p.Last)
	}
	beat(look("melting", 210)) // from a later agent
	want("a state this server does not know", api.PauseUnknown, api.PauseBadAnswer, api.PauseSealed)
	beat(nil)
	want("an older agent again", api.PauseNotReported, "", api.PauseSealed)
	e.advance(time.Hour)
	want("and silent", api.PauseNotReported, "", api.PauseSealed)
}
