package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/jobusage"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// usageAgent is an agent whose one runner has a unit in a fake cgroup tree,
// against a server that answers with status and, unless old, acknowledges.
type usageAgent struct {
	a      *agentLoop
	now    time.Time
	busy   bool
	old    bool
	status int
	sent   [][]api.JobUsage
	// restart gives the agent the meter of a new process.
	restart func()
}

func newUsageAgent(t *testing.T) *usageAgent {
	t.Helper()
	u := &usageAgent{now: time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC), status: http.StatusOK}
	srv := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var beat api.Heartbeat
		_ = json.NewDecoder(r.Body).Decode(&beat)
		u.sent = append(u.sent, beat.JobUsage)
		w.WriteHeader(u.status)
		res := api.HeartbeatResponse{ServerTime: u.now}
		if n := len(beat.JobUsage); n > 0 && !u.old {
			res.JobUsageRecorded = beat.JobUsage[n-1].Seq
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(srv.Close)
	home, cgroups := testAgentHome(t), t.TempDir()
	const unit = "actions.runner.acme-web.build-1.service"
	dir := filepath.Join(cgroups, "system.slice", unit)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]string{"cpu.stat": "usage_usec 5\n", "memory.current": "7\n", "cgroup.procs": "10\n11\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.ServerURL, cfg.AllowHTTP, cfg.MachineID, cfg.AgentToken = srv.URL, true, "m_build1", "asa_TESTTOKEN"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg, info, err := config.LoadVersion(home)
	if err != nil {
		t.Fatal(err)
	}
	u.a = &agentLoop{home: home, cfg: cfg, cfgFile: info, client: newClient(), keeper: runner.NewKeeper(),
		sample: func(_ context.Context, now time.Time) (api.Sample, api.Host, error) {
			return api.Sample{T: now}, api.Host{Hostname: "build-1"}, nil
		},
		list: func(context.Context) ([]runner.Process, error) {
			procs := []runner.Process{{PID: 10, Root: "/runners/a"}}
			if u.busy {
				procs = append(procs, runner.Process{PID: 11, PPID: 10, Root: "/runners/a", Worker: true})
			}
			return procs, nil
		},
	}
	u.restart = func() {
		u.a.usage = jobusage.NewAt(cgroups, func(local []runner.Local) map[string]string {
			return map[string]string{local[0].RootHash: unit}
		}, func(int) (time.Time, error) { return u.now.Add(-3 * time.Second), nil })
	}
	u.restart()
	return u
}

func (u *usageAgent) tick(t *testing.T, busy bool) []api.JobUsage {
	t.Helper()
	u.busy, u.now = busy, u.now.Add(10*time.Second)
	u.a.tick(t.Context(), u.now)
	return u.sent[len(u.sent)-1]
}

func TestJobUsageAckRemoves(t *testing.T) {
	u := newUsageAgent(t)
	u.tick(t, false)
	if got := u.tick(t, true); len(got) != 0 {
		t.Fatalf("a running job was sent: %+v", got)
	}
	if got := u.tick(t, false); len(got) != 1 || got[0].Seq != 1 || got[0].EndedAt.Sub(got[0].StartedAt) != 13*time.Second {
		t.Fatalf("sent %+v", got)
	}
	if got := u.tick(t, false); len(got) != 0 {
		t.Fatalf("sent again after the acknowledgement: %+v", got)
	}
}

func TestJobUsageSendFailKeeps(t *testing.T) {
	u := newUsageAgent(t)
	u.tick(t, false)
	u.tick(t, true)
	u.status = http.StatusServiceUnavailable
	u.tick(t, false)
	u.tick(t, true)
	u.status = http.StatusOK
	if got := u.tick(t, false); len(got) != 2 || got[0].Seq != 1 || got[1].Seq != 2 {
		t.Fatalf("sent %+v", got)
	}
}

func TestJobUsageOldServer(t *testing.T) {
	u := newUsageAgent(t)
	u.old = true
	u.tick(t, false)
	u.tick(t, true)
	if got := u.tick(t, false); len(got) != 1 {
		t.Fatalf("sent %+v", got)
	}
	if got := u.tick(t, false); len(got) != 0 {
		t.Fatalf("kept for a server that does not know job usage: %+v", got)
	}
}

// The queue is in memory only: a restart loses the records not yet sent.
func TestJobUsageRestartLosesQueue(t *testing.T) {
	u := newUsageAgent(t)
	u.tick(t, false)
	u.tick(t, true)
	u.status = http.StatusServiceUnavailable
	u.tick(t, false)
	u.restart()
	u.status = http.StatusOK
	if got := u.tick(t, false); len(got) != 0 {
		t.Fatalf("sent after a restart: %+v", got)
	}
}

// Queued records belong to the old enrollment; a job still running when the
// machine is enrolled again is reported to the new one.
func TestJobUsageReEnroll(t *testing.T) {
	u := newUsageAgent(t)
	u.tick(t, false)
	u.tick(t, true)
	u.status = http.StatusServiceUnavailable
	u.tick(t, false)
	u.tick(t, true)
	if err := config.Update(u.a.home, func(cfg *config.Config) error {
		cfg.MachineID, cfg.AgentToken = "m_build2", "asa_TESTTOKEN2"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	u.status = http.StatusOK
	if got := u.tick(t, true); len(got) != 0 {
		t.Fatalf("the old enrollment's records were sent: %+v", got)
	}
	if got := u.tick(t, false); len(got) != 1 || got[0].Seq != 2 {
		t.Fatalf("sent %+v", got)
	}
}
