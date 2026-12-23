package server

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// addJob inserts one confirmed job of the waiting fixture. On the fleet it
// ran on machine's runner; machine "" leaves it queued.
func (f *waitingFixture) addJob(t *testing.T, id int, repo, labels string, ageMin int, machine string) {
	t.Helper()
	now := f.e.now()
	created := now.Add(-time.Duration(ageMin) * time.Minute).Unix()
	var err error
	if machine == "" {
		_, err = f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
			VALUES (?, 1, ?, 'CI', 'test', 'queued', ?, ?, ?)`, id, repo, created, labels, now.Unix())
	} else {
		_, err = f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, conclusion, created_at, started_at, completed_at, labels_json, synced_at, machine_id, ran_on)
			VALUES (?, 1, ?, 'CI', 'test', 'completed', 'success', ?, ?, ?, ?, ?, ?, 'fleet')`, id, repo, created, created+5, created+30, labels, now.Unix(), machine)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func capabilityLine(c api.LabelCapability, now time.Time) string {
	at := func(p *time.Time) string {
		if p == nil {
			return "null"
		}
		return fmt.Sprint(int(now.Sub(*p).Minutes()))
	}
	return fmt.Sprintf("%v %d/%d/%d waiting %d (%d/%d/%d for them) oldest %s can take %d since %s jobs %d", c.Labels, c.Runners, c.Busy, c.Possible,
		c.Waiting, c.WaitingRunners, c.WaitingPossible, c.WaitingUnmatched, at(c.OldestCreatedAt), c.IdleCanTake, at(c.TakeableSince), c.Jobs)
}

func checkCapability(t *testing.T, ov api.Overview, now time.Time, want ...string) {
	t.Helper()
	if len(ov.Capability) != len(want) {
		t.Fatalf("capability: %+v, want %d rows", ov.Capability, len(want))
	}
	for i, w := range want {
		if got := capabilityLine(ov.Capability[i], now); got != w {
			t.Errorf("row %d\n got %s\nwant %s", i, got, w)
		}
	}
}

func TestOverviewCapability(t *testing.T) {
	f := newWaitingFixture(t)
	linux := `["self-hosted","linux"]`
	f.addJob(t, 301, "acme/web", linux, 40, f.build1.MachineID)
	f.addJob(t, 302, "acme/web", linux, 35, f.build1.MachineID)
	f.addJob(t, 303, "acme/web", linux, 7, "")
	overview := func(q string) api.Overview {
		return decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h"+q, nil))
	}
	now := f.e.now()
	ov := overview("")
	checkCapability(t, ov, now,
		"[self-hosted macos mac-ci] 2/2/0 waiting 3 (2/0/0 for them) oldest 12 can take 0 since null jobs 0",
		"[self-hosted linux] 2/0/0 waiting 1 (2/0/0 for them) oldest 7 can take 2 since 7 jobs 2")
	if a := ov.Capability[1].Ask; a.OS != "Linux" || a.Arch != "" || a.Labels == nil || len(a.Labels) != 0 {
		t.Errorf("ask: %+v", a)
	}
	if ov.CapabilityMore != 0 || ov.CapabilityUnlabelled != 0 {
		t.Errorf("more %d, unlabelled %d", ov.CapabilityMore, ov.CapabilityUnlabelled)
	}

	// A project filter narrows the demand.
	if ov = overview("&repos=acme/api"); ov.Capability == nil || len(ov.Capability) != 0 {
		t.Errorf("acme/api: %+v", ov.Capability)
	}

	// At most 20 rows; the rest are counted.
	for i := range 25 {
		f.addJob(t, 400+i, "acme/web", fmt.Sprintf(`["self-hosted","role-%02d"]`, i), 30, f.build1.MachineID)
	}
	if ov = overview(""); len(ov.Capability) != 20 || ov.CapabilityMore != 7 {
		t.Errorf("%d rows, %d more", len(ov.Capability), ov.CapabilityMore)
	}

	// MCP: the same rows, compact.
	sum := structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"}))
	rows := sum["capability"].([]any)
	first, second := rows[0].(map[string]any), rows[1].(map[string]any)
	if len(rows) != 20 || fmt.Sprint(sum["capability_more"]) != "7" ||
		fmt.Sprint(first["runners"], first["busy"], first["waiting"], first["oldest_wait_s"], first["idle_can_take"]) != "2 2 3 720 0" ||
		fmt.Sprint(second["runners"], second["busy"], second["waiting"], second["oldest_wait_s"], second["idle_can_take"]) != "2 0 1 420 2" {
		t.Errorf("fleet_summary: %v %v, more %v", first, second, sum["capability_more"])
	}
	if last := rows[19].(map[string]any); last["oldest_wait_s"] != nil {
		t.Errorf("no job waits, yet oldest_wait_s: %v", last)
	}
}

// A job that names only a runner group has no labels (#495): idle runners
// are called neither able nor unable to take it, and it is only counted.
func TestOverviewUnlabelledJobs(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}
	f.addJob(t, 301, "acme/web", `[]`, 9, "")
	f.addJob(t, 302, "acme/web", `[]`, 30, f.build1.MachineID)
	overview := func() api.Overview {
		return decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	}
	ov := overview()
	if w := ov.Waiting; w.Jobs != 1 || w.IdleRunners != 4 || w.IdleCantTake != 0 || w.IdleCanTake != 0 || w.Groups[0].Cause != api.WaitingNoLabels {
		t.Errorf("unlabelled only: %+v", w)
	}
	if len(ov.Capability) != 0 || ov.CapabilityUnlabelled != 2 {
		t.Errorf("unlabelled only: %+v, unlabelled %d", ov.Capability, ov.CapabilityUnlabelled)
	}

	// Beside a labelled job: the idle counts are about the labelled one.
	f.addJob(t, 303, "acme/web", `["self-hosted","gpu"]`, 3, "")
	ov = overview()
	if w := ov.Waiting; w.Jobs != 2 || w.IdleCantTake != 4 {
		t.Errorf("mixed: %+v", w)
	}
	checkCapability(t, ov, f.e.now(), "[self-hosted gpu] 0/0/0 waiting 1 (0/0/1 for them) oldest 3 can take 0 since null jobs 0")
	if ov.CapabilityUnlabelled != 2 {
		t.Errorf("mixed: unlabelled %d", ov.CapabilityUnlabelled)
	}
	sum := structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"}))
	if fmt.Sprint(sum["capability_unlabelled"]) != "2" {
		t.Errorf("fleet_summary: %v", sum["capability_unlabelled"])
	}
}

// Runners of another repo that asked for the same labels never take the
// waiting job: the row says so, and so does fleet_summary.
func TestOverviewCapabilityOtherRepoRunners(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}
	mac := `["self-hosted","macos","mac-ci"]`
	f.addJob(t, 301, "acme/web", mac, 30, f.mac.MachineID)
	f.addJob(t, 302, "acme/api", mac, 9, "")
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	checkCapability(t, ov, f.e.now(), "[self-hosted macos mac-ci] 2/2/0 waiting 1 (0/0/1 for them) oldest 9 can take 0 since null jobs 1")
	sum := structured(t, callTool(t, f.e.srv, "fleet_summary", map[string]any{"window": "24h"}))
	row := sum["capability"].([]any)[0].(map[string]any)
	if got := fmt.Sprint(row["runners"], row["busy"], row["waiting"], row["waiting_runners"], row["waiting_unmatched"]); got != "2 2 1 0 1" {
		t.Errorf("fleet_summary: %s in %v", got, row)
	}
}
