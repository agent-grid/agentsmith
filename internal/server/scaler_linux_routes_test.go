//go:build !windows

package server

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
)

func TestLinuxWakeMatches(t *testing.T) {
	work := []string{"general-ci", "chromium", "linux-checks", "linux-no-chromium", "pr-storybook", "light-ci", "light-website", "agentsmith-linux", "agentsmith-light"}
	for _, label := range work {
		if !newNeed("acme/web", []string{label, "SELF-hosted", "LINUX", "Posix", "X64"}).linuxWake(work) {
			t.Error(label)
		}
	}
	for _, labels := range [][]string{nil, {"linux", "x64"}, {"general-ci", "macOS"}, {"release-linux-x64"}, {"windows"}, {"windows-receipt"}, {"windows-release-hold"}, {"general-ci", "windows"}, {"general-ci", "extra"}, {"general-ci", "release-linux-x64"}} {
		if newNeed("acme/web", labels).linuxWake(work) {
			t.Errorf("unwanted start for %q", labels)
		}
	}
	n := newNeed("acme/web", []string{"LIGHT-WEBSITE", "linux"})
	r := routing.Runner{Labels: []string{"light-website", "Linux"}, Scope: "acme"}
	if !n.linuxWake(work) || n.meets(r) {
		t.Fatal("unverified group access")
	}
	r.Repos = []string{"acme/web"}
	if !n.meets(r) {
		t.Fatal("verified access")
	}
	r.Labels = r.Labels[:1]
	if n.meets(r) {
		t.Fatal("missing qualifier")
	}
}

func TestLinuxWakeWithoutRecentJobs(t *testing.T) {
	f := newScalerFixture(t)
	f.labels[0] = []string{"linux", "docs"}
	f.set(func(s *api.ScalerSettings) {
		s.Machines[0].OS = "linux"
		s.Machines[0].LinuxWakeLabels = []string{"check"}
	})
	for range 11 {
		f.minute()
	}
	if !slices.Contains(f.rows(), "stop 1 last_on") {
		t.Fatal(f.rows())
	}
}

func TestLinuxWakeWebsite(t *testing.T) {
	f := newScalerFixture(t)
	for i := range f.labels {
		f.labels[i] = []string{"light-website", "linux"}
	}
	f.set(func(s *api.ScalerSettings) {
		s.Machines = s.Machines[:1]
		s.Machines[0].LinuxWakeLabels = []string{"light-website"}
	})
	f.minute()
	f.off(0)
	f.minute()
	f.minute()
	id := f.job("queued", "", time.Hour)
	f.exec(`UPDATE jobs SET labels_json='["LIGHT-website","Linux"]' WHERE id=?`, id)
	f.minute()
	f.wantRows()
	f.agent[1], f.runner[1].Busy = true, true
	f.minute()
	f.wantRows("start 1")
}

func TestLinuxWakeMatchingButForbidden(t *testing.T) {
	for _, label := range []string{"macOS", "release-linux-x64", "windows-release-hold", "windows", "unknown"} {
		t.Run(label, func(t *testing.T) {
			f := newScalerFixture(t)
			f.labels[0] = []string{"self-hosted", "general-ci", label}
			f.set(func(s *api.ScalerSettings) {
				s.Machines = s.Machines[:1]
				s.Machines[0].LinuxWakeLabels = []string{"general-ci"}
			})
			f.minute()
			f.off(0)
			f.minute()
			f.minute()
			id := f.job("queued", "", time.Hour)
			f.exec(`UPDATE jobs SET labels_json=? WHERE id=?`, fmt.Sprintf(`["self-hosted","general-ci",%q]`, label), id)
			f.minute()
			if !slices.Contains(f.rows(), "start 1 wake_labels") && !slices.Contains(f.rows(), "start 1 reserved") {
				t.Fatal(f.rows())
			}
		})
	}
}

func TestLinuxWakeSettings(t *testing.T) {
	base := api.DefaultScalerSettings()
	base.Mode, base.StartEnabled = api.ScalerDryRun, true
	change := func(cur api.ScalerSettings, fields string) (api.ScalerSettings, error) {
		return scalerChange(cur, []byte(`{"machines":[{"machine_id":"build-1",`+fields+`}]}`))
	}
	old, err := change(base, `"os":"linux"`)
	if err != nil {
		t.Fatal(err)
	}
	limited, err := change(old, `"os":"linux","linux_wake_labels":["check","Docs","docs"]`)
	if err != nil {
		t.Fatal(err)
	}
	if scalerWidens(old, limited) || !scalerWidens(limited, old) {
		t.Fatal("dropping the restriction alone needs approval")
	}
	mixed, err := scalerChange(limited, []byte(`{"Machines":[{"machine_id":"build-1","os":"linux","linux_wake_labels":["extra"]}]}`))
	if err != nil || !scalerWidens(limited, mixed) || !slices.Equal(limited.Machines[0].LinuxWakeLabels, []string{"check", "docs"}) {
		t.Fatalf("mixed-case replacement changed the previous policy or bypassed approval: %v", err)
	}
	for _, fields := range []string{
		`"os":"linux","linux_wake_labels":[]`, `"os":"linux","linux_wake_labels":[""]`,
		`"os":"windows","linux_wake_labels":["check"]`, `"os":"linux","linux_wake_labels":["Linux"]`,
		`"os":"linux","linux_wake_labels":["release-x64"]`, `"os":"linux","linux_wake_labels":["windows-build"]`,
	} {
		if _, err := change(limited, fields); err == nil {
			t.Errorf("accepted %s", fields)
		}
	}
	narrow, err := change(limited, `"os":"linux","linux_wake_labels":["docs"]`)
	if err != nil || scalerWidens(limited, narrow) || !scalerWidens(narrow, limited) {
		t.Fatalf("narrowing: %v", err)
	}
}

func TestLinuxWakeClientUpdate(t *testing.T) {
	l := waiting(t)
	machines := func(labels string) string {
		return fmt.Sprintf(`{"scaler":{"machines":[{"machine_id":%q,"azure_id":%q,"os":"linux"%s}]}}`, l.id[0], testVM(0), labels)
	}
	patch := func(status int, labels string) {
		t.Helper()
		l.e.mustStatus(status, "PATCH", "/api/ui/settings", machines(labels))
	}
	patch(200, `,"linux_wake_labels":["size-s","docs"]`)
	patch(400, `,"linux_wake_labels":[]`)
	patch(401, "") // a client that does not understand the field
	patch(401, `,"linux_wake_labels":null`)
	l.az.set(func() { l.az.quiet = true })
	l.minute()
	l.wantSent("start 1")
	patch(200, `,"linux_wake_labels":["size-s"]`)
	patch(409, `,"linux_wake_labels":["docs","size-s"]`)
	patch(409, "")
}

func TestLinuxWakeJob(t *testing.T) {
	f := newScalerFixture(t)
	f.labels[0] = []string{"linux", "self-hosted", "size-s", "docs"}
	f.labels[1] = []string{"other"}
	f.minute()
	f.off(0)
	f.minute()
	f.minute()
	set := api.DefaultScalerSettings()
	set.Mode, set.MaxOn = api.ScalerDryRun, 10
	set, err := scalerChange(set, []byte(`{"machines":[{"machine_id":"`+f.id[0]+`","os":"linux","linux_wake_labels":["docs"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	f.set(func(s *api.ScalerSettings) { s.Machines = set.Machines })
	id := f.job("queued", "", 5*time.Minute)
	f.minute()
	if !slices.Contains(f.rows(), "start 1 wake_labels") {
		t.Fatalf("expected a refusal for a disallowed job: %v", f.rows())
	}
	f.exec(`UPDATE jobs SET labels_json='["DoCs","LINUX"]' WHERE id=?`, id)
	f.minute()
	if !slices.Contains(f.rows(), "start 1") {
		t.Fatalf("missing allowed start: %v", f.rows())
	}
}

func TestLinuxWakeReturnAfterReassignment(t *testing.T) {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines = s.Machines[:1]
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
	})
	l.minute()
	l.minute()
	l.wantSent("start 1")
	l.exec(`DELETE FROM jobs`)
	l.restart()
	l.hub(func() {
		l.labels[0] = []string{"linux", "other"}
		l.agent[0] = true
	})
	l.on(0)
	l.minute()
	if a := l.auto()[0]; a.EndedAt != nil {
		t.Fatalf("different listener ended the start: %+v", a)
	}
	l.hub(func() { l.labels[0] = sizeS })
	l.minute()
	if a := l.auto()[0]; a.Ended != "on" {
		t.Fatalf("return did not end the start: %+v", a)
	}
}

func TestLinuxWakeRecheckedAtSend(t *testing.T) {
	for _, retry := range []bool{false, true} {
		l := waiting(t)
		restrict := func(label string) {
			l.set(func(s *api.ScalerSettings) {
				l.liveSet(s)
				s.Machines = s.Machines[:1]
				s.Machines[0].LinuxWakeLabels = []string{label}
			})
		}
		restrict("size-s")
		l.az.set(func() { l.az.quiet = true })
		if retry {
			l.minute()
			l.wantSent("start 1")
		}
		changed := false
		l.e.srv.scaler.checking = func(inside bool) {
			if inside && !changed {
				restrict("docs")
				changed = true
			}
		}
		for range 4 {
			l.minute()
		}
		if !changed {
			t.Fatalf("did not reach the transaction, retry=%v", retry)
		}
		if retry {
			l.wantSent("start 1")
		} else {
			l.wantSent()
		}
	}
}
