package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestExclusionNoticeAccount(t *testing.T) {
	for _, tc := range []struct {
		n    store.ExclusionNotice
		want string
	}{
		{store.ExclusionNotice{UID: -1}, "unknown account"},
		{store.ExclusionNotice{UID: -1, Name: "account-b"}, "account-b"},
		{store.ExclusionNotice{UID: 42}, "uid 42"},
		{store.ExclusionNotice{UID: 42, Name: "account-a", Repair: true}, "added by repair"},
	} {
		if !strings.Contains(noticeText(tc.n, time.Time{}), tc.want) {
			t.Fatal("missing", tc.want)
		}
	}
	if id := os.Geteuid(); id >= 0 && !strings.Contains(noticeText(store.ExclusionNotice{UID: int64(id)}, time.Time{}), "no other caller reported") {
		t.Fatal("direct use needs qualification")
	}
}

func ownerExample(seed int) (string, string) {
	var b [32]byte
	for i := range b {
		b[i] = byte(i + seed)
	}
	h := sha256.Sum256(b[:])
	return hex.EncodeToString(b[:]), hex.EncodeToString(h[:])
}

// Notices do not require live power support. Use the portable fixture so
// these cases also run on systems without the Unix credential checks.
func noticeFixture(t *testing.T) (*scalerFixture, string) {
	t.Helper()
	l := newScalerFixture(t)
	l.set(func(s *api.ScalerSettings) {
		s.Mode = api.ScalerOff
		for i := range s.Machines {
			s.Machines[i].AzureID = testVM(i)
		}
	})
	p := store.HandsOff{Controller: "owner"}
	for i, id := range l.id {
		p.Machines = append(p.Machines, store.Restriction{MachineID: id, AzureID: testVM(i), ShutdownProtected: true})
	}
	m := &p.Machines[0]
	m.HandsOff, m.Reason = true, "private_reason"
	_, digest := ownerExample(0)
	got, err := l.e.st.SetHandsOff(t.Context(), p, false, l.e.now(), store.Acquisition{MachineID: m.MachineID, AzureID: m.AzureID, TokenSHA256: digest})
	if err != nil || len(got.Affected) != 1 {
		t.Fatal("acquiring exclusion", err)
	}
	return l, got.Affected[0].ExclusionID
}

func TestExclusionNoticeViews(t *testing.T) {
	l, id := noticeFixture(t)
	ctx := t.Context()
	at := l.e.now()
	l.exec("UPDATE scaler_exclusions SET by_uid=9001, by_name='account-a' WHERE id=?", id)
	token, digest := ownerExample(0)
	machine, vm := l.id[0], testVM(0)
	l.set(func(s *api.ScalerSettings) {
		s.Mode = api.ScalerOff
		s.Machines = s.Machines[1:]
		s.Machines[0].AzureID = testVM(1)
	})
	noLeak := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{"account-a", "private_reason", digest, token, vm} {
			if strings.Contains(string(b), private) {
				t.Fatal("private detail on shared surface")
			}
		}
	}
	check := func(ended bool, dashboard, mcp int) {
		t.Helper()
		overview := decode[api.Overview](t, l.e.mustStatus(200, "GET", "/api/ui/overview", nil))
		noLeak(overview)
		for _, view := range []struct {
			private bool
			alerts  []api.ScalerAlert
		}{{true, l.read().Alerts}, {false, overview.ScalerAlerts}} {
			count := 0
			for _, a := range view.alerts {
				if a.Code != "hands_off_new" {
					continue
				}
				count++
				if a.MachineID != machine || a.Machine != buildN(0) || a.EventID != id || a.Severity != "warning" || a.Since == nil || a.Since.Unix() != at.Unix() {
					t.Fatal("notice identity, severity or time")
				}
				if view.private {
					for _, part := range []string{"account-a", "private_reason", at.UTC().Format("2 Jan 2006 15:04:05 UTC")} {
						if !strings.Contains(a.Text, part) {
							t.Fatal("missing private detail", part)
						}
					}
					if strings.Contains(a.Text, "Ended") != ended || strings.Contains(a.Text, "Active") == ended {
						t.Fatal("wrong lifecycle")
					}
				}
			}
			if count != dashboard {
				t.Fatalf("private %t: got %d notices, want %d", view.private, count, dashboard)
			}
		}
		att, err := l.e.srv.attention(ctx)
		if err != nil {
			t.Fatal(err)
		}
		noLeak(att)
		count := 0
		for _, it := range att.Items {
			if it.Evidence.ScalerCode != "hands_off_new" {
				continue
			}
			count++
			if it.ID != "scaler:hands_off_new:"+machine+":"+id || it.Subject.Machine == nil || it.Subject.Machine.ID != machine {
				t.Fatal("MCP notice identity")
			}
		}
		if count != mcp {
			t.Fatalf("MCP got %d, want %d", count, mcp)
		}
	}
	check(false, 1, 1)
	l.e.advance(-time.Minute)
	check(false, 1, 1)
	l.e.advance(time.Minute)
	// Receipts list configured machines first. Use the actual id for the retained pair.
	current, err := l.e.st.ReadHandsOff(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.e.st.ReleaseExclusion(ctx, store.Release{Version: current.Version, MachineID: machine, AzureID: vm, ExclusionID: id, Token: token}, true, at); err != nil {
		t.Fatal(err)
	}
	check(true, 1, 1)
	l.exec("DELETE FROM settings WHERE key='scaler_handsoff'")
	check(true, 1, 1)
	l.e.advance(24 * time.Hour)
	check(true, 1, 0)
	l.e.advance(6 * 24 * time.Hour)
	check(true, 0, 0)
}

// A machine that was removed has its last name there, or none, and never its id.
func TestExclusionNoticeOfARemovedMachine(t *testing.T) {
	l, _ := noticeFixture(t)
	if err := l.e.st.RevokeMachine(t.Context(), l.id[0], l.e.now()); err != nil {
		t.Fatal(err)
	}
	for display, want := range map[string]string{buildN(0): buildN(0) + " (removed)", "": "Removed machine"} {
		l.exec(`UPDATE machines SET display_name = ? WHERE id = ?`, display, l.id[0])
		if got := l.e.srv.exclusionAlerts(t.Context(), l.e.now(), false); len(got) != 1 || got[0].Machine != want {
			t.Errorf("%+v, want %q", got, want)
		}
	}
}

func TestExclusionNoticeUnavailable(t *testing.T) {
	l, _ := noticeFixture(t)
	ctx := t.Context()
	l.exec("ALTER TABLE machines RENAME TO unavailable_machines")
	got := l.e.srv.exclusionAlerts(ctx, l.e.now(), false)
	if len(got) != 1 || got[0].Machine != l.id[0] {
		t.Fatal("lost notice without names")
	}
	l.exec("ALTER TABLE unavailable_machines RENAME TO machines")
	l.exec("ALTER TABLE scaler_exclusions RENAME TO unavailable_exclusions")
	alerts, err := l.e.srv.scalerAlerts(ctx, l.e.now())
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, a := range alerts {
		if a.Code == "hands_off_new" {
			count++
			if a.EventID != "" || a.Severity != "warning" || a.Text != "Cannot read recent hands-off exclusions. Check the owner's audit." {
				t.Fatal("unsafe notice read error")
			}
		}
	}
	if count != 1 {
		t.Fatal("missing notice read failure")
	}
}

// When only the removed machines can't be read, the others keep their names.
func TestExclusionNoticeNamesUnread(t *testing.T) {
	l, _ := noticeFixture(t)
	l.exec(`CREATE TABLE copied AS SELECT * FROM scaler_exclusions`)
	l.exec(`UPDATE copied SET id = 'copy', digest = NULL, machine_id = ?`, l.id[1])
	l.exec(`INSERT INTO scaler_exclusions SELECT * FROM copied`)
	if err := l.e.st.RevokeMachine(t.Context(), l.id[1], l.e.now()); err != nil {
		t.Fatal(err)
	}
	l.exec(`UPDATE machines SET revoked_at = 'unreadable' WHERE id = ?`, l.id[1])
	var got []string
	for _, a := range l.e.srv.exclusionAlerts(t.Context(), l.e.now(), false) {
		got = append(got, a.Machine)
	}
	slices.Sort(got)
	want := []string{buildN(0), l.id[1]}
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}
