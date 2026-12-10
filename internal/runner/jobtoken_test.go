package runner

import (
	"slices"
	"testing"
)

const (
	testHostSID  = "S-1-5-80-1-2-3-4-5"
	testLogonSID = "S-1-5-5-0-4242"
)

// A runner host's token as the rules see it: its account's groups, and the
// three that identify the service.
func hostTokenView() tokenView {
	return tokenView{
		integrity:  0x3000,
		privileges: []string{changeNotifyPrivilege, "SeImpersonatePrivilege", "SeIncreaseQuotaPrivilege"},
		groups: []tokenGroup{
			{"S-1-1-0", 0x7}, {"S-1-5-32-545", 0x7}, {"S-1-5-11", 0x7},
			{serviceGroupSID, 0x7}, {testHostSID, 0xE}, {testLogonSID, 0xC0000007},
		},
	}
}

func TestServiceSIDMatchesWindows(t *testing.T) {
	// A value Windows publishes: the SID of the TrustedInstaller service.
	if got := serviceSID("TrustedInstaller"); got != "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" {
		t.Fatalf("serviceSID(TrustedInstaller) = %s", got)
	}
	if serviceSID("AgentSmith-Runners") != serviceSID(runnerHostService) {
		t.Fatal("a service SID should not depend on the case of the name")
	}
}

func TestJobTokenDenyOnlyGroups(t *testing.T) {
	deny, err := jobTokenDenyOnly(hostTokenView(), testHostSID, false)
	if err != nil || !slices.Equal(deny, []string{serviceGroupSID, testHostSID, testLogonSID}) {
		t.Fatalf("deny-only groups = %v, %v", deny, err)
	}
	// The fallback keeps the logon SID enabled, and only that.
	deny, err = jobTokenDenyOnly(hostTokenView(), testHostSID, true)
	if err != nil || !slices.Equal(deny, []string{serviceGroupSID, testHostSID}) {
		t.Fatalf("deny-only groups with the logon SID kept = %v, %v", deny, err)
	}
	// A logon SID counts by its attribute or by its form.
	for _, g := range []tokenGroup{{"S-1-5-5-0-7", 0x7}, {"S-1-2-3", groupLogonID}} {
		if !g.serviceOnly(testHostSID, false) || g.serviceOnly(testHostSID, true) {
			t.Errorf("%v is not treated as a logon SID", g)
		}
	}
	// Medium is strictly below the source, so a Medium or lower source is refused.
	for _, level := range []uint32{0x1000, 0x2000} {
		view := hostTokenView()
		view.integrity = level
		if _, err := jobTokenDenyOnly(view, testHostSID, false); err == nil {
			t.Errorf("a source at integrity %#x was accepted", level)
		}
	}
}

func TestCheckJobToken(t *testing.T) {
	good := func() tokenView {
		return tokenView{
			integrity:  integrityMedium,
			privileges: []string{changeNotifyPrivilege},
			groups: []tokenGroup{
				{"S-1-1-0", 0x7}, {serviceGroupSID, 0x10}, {testHostSID, 0x10}, {testLogonSID, 0xC0000010},
			},
		}
	}
	if err := checkJobToken(good(), testHostSID, false); err != nil {
		t.Fatal(err)
	}
	if err := checkJobToken(tokenView{integrity: integrityMedium}, testHostSID, false); err != nil {
		t.Fatalf("a token with no privilege at all: %v", err)
	}
	for name, change := range map[string]func(*tokenView){
		"High integrity":         func(v *tokenView) { v.integrity = 0x3000 },
		"Low integrity":          func(v *tokenView) { v.integrity = 0x1000 },
		"SeImpersonatePrivilege": func(v *tokenView) { v.privileges = append(v.privileges, "SeImpersonatePrivilege") },
		"SERVICE enabled":        func(v *tokenView) { v.groups[1].attributes = 0x7 },
		"service SID enabled":    func(v *tokenView) { v.groups[2].attributes = 0xE },
		"logon SID enabled":      func(v *tokenView) { v.groups[3].attributes = 0xC0000007 },
		"deny-only yet enabled":  func(v *tokenView) { v.groups[1].attributes = 0x14 },
	} {
		view := good()
		change(&view)
		if err := checkJobToken(view, testHostSID, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// With the fallback on, an enabled logon SID is the one thing that changes.
	view := good()
	view.groups[3].attributes = 0xC0000007
	if err := checkJobToken(view, testHostSID, true); err != nil {
		t.Errorf("logon SID kept: %v", err)
	}
	view.groups[1].attributes = 0x7
	if err := checkJobToken(view, testHostSID, true); err == nil {
		t.Error("the fallback let SERVICE stay enabled")
	}
	if jobTokenKeepsLogonSID {
		t.Error("the logon SID fallback is on: the SPEC keeps it off until a real machine decides")
	}
}

func TestIntegrityRID(t *testing.T) {
	for sid, want := range map[string]uint32{"S-1-16-8192": 0x2000, "S-1-16-12288": 0x3000, "S-1-16-16384": 0x4000} {
		if got, err := integrityRID(sid); err != nil || got != want {
			t.Errorf("integrityRID(%s) = %#x, %v", sid, got, err)
		}
	}
	for _, sid := range []string{"", "S-1-16-", "S-1-16-8192-1", "S-1-5-18", "S-1-16--1", "S-1-16-4294967296"} {
		if _, err := integrityRID(sid); err == nil {
			t.Errorf("integrityRID(%q) accepted", sid)
		}
	}
}

func TestJobHandles(t *testing.T) {
	stdio, err := jobHandles(0x40, 0x44)
	if err != nil || stdio.stdin != 0x40 || stdio.stdout != 0x44 || stdio.stderr != 0x44 || !slices.Equal(stdio.inherit, []uintptr{0x40, 0x44}) {
		t.Fatalf("jobHandles = %+v, %v", stdio, err)
	}
	for _, pair := range [][2]uintptr{{0, 0x44}, {0x40, 0}, {^uintptr(0), 0x44}, {0x40, ^uintptr(0)}, {0x40, 0x40}} {
		if _, err := jobHandles(pair[0], pair[1]); err == nil {
			t.Errorf("jobHandles(%#x, %#x) accepted", pair[0], pair[1])
		}
	}
}
