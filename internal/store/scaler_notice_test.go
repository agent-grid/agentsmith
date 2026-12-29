package store

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestExclusionNoticeOrigin(t *testing.T) {
	for _, tc := range []struct {
		value   string
		present bool
		want    int64
	}{
		{"", false, 41}, {"", true, -1}, {"0", true, 0}, {"0003", true, 3},
		{"-5", true, -1}, {"+7", true, -1}, {" 12", true, -1}, {"1.2", true, -1},
		{"９", true, -1}, {"4294967295", true, -1}, {"4294967296", true, -1},
	} {
		if got := reportedUID(tc.value, tc.present, 41); got != tc.want {
			t.Errorf("uid %q = %d, want %d", tc.value, got, tc.want)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	t.Setenv("SUDO_USER", "not_an_authority")
	t.Setenv("SUDO_UID", "bad")
	if o := noticeOrigin(time.Now()); o.uid != -1 || o.name != "" {
		t.Fatal("invalid uid identified as known")
	}
	t.Setenv("SUDO_UID", "0")
	if o := noticeOrigin(time.Now()); o.uid != 0 || o.name == "not_an_authority" {
		t.Fatal("reported uid not used")
	}
	if err := os.Unsetenv("SUDO_UID"); err != nil {
		t.Fatal(err)
	}
	if o := noticeOrigin(time.Now()); o.uid != int64(os.Geteuid()) {
		t.Fatal("own account not recorded")
	}
}

func TestExclusionNoticeReplay(t *testing.T) {
	ctx := t.Context()
	_, p, set, now := handsoffFixture(t)
	path := filepath.Join(t.TempDir(), "store.db")
	s := fileInventory(t, path)
	set.Machines = append(set.Machines, api.ScalerMachine{MachineID: "m3", AzureID: "vm-3"})
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	p.Machines = append(p.Machines, Restriction{MachineID: "m3", AzureID: "vm-3", ShutdownProtected: true})
	var proofs []Acquisition
	for i := range p.Machines {
		p.Machines[i].HandsOff, p.Machines[i].Reason = true, "private_reason"
		a, _ := exampleProof(p.Machines[i], byte(i))
		proofs = append(proofs, a)
	}
	if _, err := s.PlanHandsOff(ctx, p, false, now, proofs...); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHandsOff(ctx, p, false, now, proofs[:2]...); err == nil {
		t.Fatal("accepted partial proof")
	}
	if rows, err := s.ExclusionNotices(ctx, time.Time{}); err != nil || len(rows) != 0 {
		t.Fatal("preview or refusal made notices", err)
	}
	t.Setenv("SUDO_UID", "0")
	first, err := s.SetHandsOff(ctx, p, false, now, proofs...)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.ExclusionNotices(ctx, time.Time{})
	if err != nil || len(before) != 3 {
		t.Fatal("wanted three notices", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = fileInventory(t, path)
	t.Setenv("SUDO_UID", "invalid")
	got, err := s.SetHandsOff(ctx, p, false, now.Add(time.Hour), proofs...)
	if err != nil || got.Outcome != "replayed" || got.Version != first.Version {
		t.Fatal("replay", err)
	}
	after, err := s.ExclusionNotices(ctx, time.Time{})
	if err != nil || len(after) != 3 {
		t.Fatal("replay changed notice count", err)
	}
	for i, n := range after {
		if n != before[i] || n.Reason != "private_reason" || n.Recorded != now.Unix() || n.Repair || n.Ended || n.ID == "" ||
			(runtime.GOOS != "windows" && n.UID != 0) {
			t.Fatal("lost attribution or replay changed notice", i)
		}
	}
}

func TestExclusionNoticeRepair(t *testing.T) {
	s, p, _, now := handsoffFixture(t)
	ctx := t.Context()
	for i := range p.Machines {
		p.Machines[i].HandsOff, p.Machines[i].Reason = true, "maintenance"
	}
	old := publishRules(t, s, &p, now)
	if _, err := s.DB.Exec("DELETE FROM scaler_exclusions WHERE machine_id='m1'"); err != nil {
		t.Fatal(err)
	}
	later := now.Add(30 * 24 * time.Hour)
	r, err := s.RepairHandsOff(ctx, p.Version, true, later)
	if err != nil || r.Since["m1"] != now.Unix() || r.Status[0].ExclusionID == old.Status[0].ExclusionID || r.Status[1].ExclusionID != old.Status[1].ExclusionID {
		t.Fatal("repair", err)
	}
	rows, err := s.ExclusionNotices(ctx, later.Add(-time.Hour))
	if err != nil || len(rows) != 1 || rows[0].ID != r.Status[0].ExclusionID || rows[0].Reason != r.Machines[0].Reason || rows[0].Recorded != later.Unix() || !rows[0].Repair {
		t.Fatal("repair must notify once at repair time", err)
	}
}
