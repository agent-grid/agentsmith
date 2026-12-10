package runner

import (
	"errors"
	"io/fs"
	"math/bits"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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
	// Every per-service SID goes, not only the host's: nobody has to say
	// which one that is. A privileged group goes too, should the source hold one.
	view := hostTokenView()
	view.groups = append(view.groups, tokenGroup{"S-1-5-80-0", 0x7})
	view.groups = append(view.groups, tokenGroup{"S-1-5-32-544", 0xF})
	deny, err := jobTokenDenyOnly(view, false)
	if err != nil || !slices.Equal(deny, []string{serviceGroupSID, testHostSID, testLogonSID, "S-1-5-80-0", "S-1-5-32-544"}) {
		t.Fatalf("deny-only groups = %v, %v", deny, err)
	}
	// The fallback keeps the logon SID enabled, and only that.
	deny, err = jobTokenDenyOnly(hostTokenView(), true)
	if err != nil || !slices.Equal(deny, []string{serviceGroupSID, testHostSID}) {
		t.Fatalf("deny-only groups with the logon SID kept = %v, %v", deny, err)
	}
	// A logon SID counts by its attribute or by its form.
	for _, g := range []tokenGroup{{"S-1-5-5-0-7", 0x7}, {"S-1-2-3", groupLogonID}} {
		if !g.serviceOnly(false) || g.serviceOnly(true) {
			t.Errorf("%v is not treated as a logon SID", g)
		}
	}
	// Medium is strictly below the source, so a Medium or lower source is refused.
	for _, level := range []uint32{0x1000, 0x2000} {
		view := hostTokenView()
		view.integrity = level
		if _, err := jobTokenDenyOnly(view, false); err == nil {
			t.Errorf("a source at integrity %#x was accepted", level)
		}
	}
}

func TestCheckRunnerHost(t *testing.T) {
	for _, label := range []string{"S:(ML;;NRNW;;;HI)", "S:(ML;;NWNR;;;HI)", "S:AI(ML;;NRNW;;;HI)"} {
		if err := checkRunnerHost(hostTokenView(), label, testHostSID); err != nil {
			t.Fatalf("a locked-down runner host with label %s: %v", label, err)
		}
	}
	// What Windows gives a token by default is not lockdown, nor is any
	// label below High or without both policies.
	for _, label := range []string{"", "S:(ML;;NW;;;HI)", "S:(ML;;NR;;;HI)", "S:(ML;;NRNW;;;ME)", "S:(ML;;NRNW;;;SI)", "S:(ML;;NRNWNX;;;HI)", "S:AI(ML;;NW;;;HI)", "S:AIAI(ML;;NRNW;;;HI)", "D:(A;;GA;;;WD)S:(ML;;NRNW;;;HI)", "S:(ML;;NRNW;;;HI)(ML;;NW;;;ME)"} {
		if err := checkRunnerHost(hostTokenView(), label, testHostSID); err == nil {
			t.Errorf("label %q accepted as lockdown", label)
		}
	}
	// A token that is not the runner host service's own: an administrator's
	// session, another service, or a wrong idea of the host's SID.
	for missing, sid := range map[string]string{"SERVICE": serviceGroupSID, "the service SID": testHostSID, "a logon SID": testLogonSID} {
		view := hostTokenView()
		view.groups = slices.DeleteFunc(view.groups, func(g tokenGroup) bool { return g.sid == sid })
		if err := checkRunnerHost(view, "S:(ML;;NRNW;;;HI)", testHostSID); err == nil {
			t.Errorf("a source without %s was accepted", missing)
		}
	}
	// A privileged runner host starts nothing: Administrators or another
	// group on the refusal list, enabled or deny-only.
	for _, g := range []tokenGroup{{"S-1-5-32-544", 0x7}, {"S-1-5-32-544", 0x10}, {"S-1-5-32-551", 0x7}, {"S-1-5-32-556", 0x7}} {
		view := hostTokenView()
		view.groups = append(view.groups, g)
		if err := checkRunnerHost(view, "S:(ML;;NRNW;;;HI)", testHostSID); err == nil {
			t.Errorf("a source holding %v was accepted", g)
		}
	}
	for _, hostSID := range []string{"", "S-1-5-80-9-9-9-9-9"} {
		if err := checkRunnerHost(hostTokenView(), "S:(ML;;NRNW;;;HI)", hostSID); err == nil {
			t.Errorf("host SID %q accepted for a token that does not hold it", hostSID)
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
	if err := checkJobToken(good(), false); err != nil {
		t.Fatal(err)
	}
	if err := checkJobToken(tokenView{integrity: integrityMedium}, false); err != nil {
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
		"another service's SID":  func(v *tokenView) { v.groups = append(v.groups, tokenGroup{"S-1-5-80-9-9-9-9-9", 0x7}) },
		"Administrators enabled": func(v *tokenView) { v.groups = append(v.groups, tokenGroup{"S-1-5-32-544", 0x7}) },
		"Backup Operators":       func(v *tokenView) { v.groups = append(v.groups, tokenGroup{"S-1-5-32-551", 0x7}) },
	} {
		view := good()
		change(&view)
		if err := checkJobToken(view, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Deny-only, a privileged group grants nothing: the test path on an
	// administrator's session ends up with this.
	admin := good()
	admin.groups = append(admin.groups, tokenGroup{"S-1-5-32-544", 0x10})
	if err := checkJobToken(admin, false); err != nil {
		t.Errorf("Administrators deny-only: %v", err)
	}
	// With the fallback on, an enabled logon SID is the one thing that changes.
	view := good()
	view.groups[3].attributes = 0xC0000007
	if err := checkJobToken(view, true); err != nil {
		t.Errorf("logon SID kept: %v", err)
	}
	view.groups[1].attributes = 0x7
	if err := checkJobToken(view, true); err == nil {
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
	if err := jobHandles(0x40, 0x44); err != nil {
		t.Fatal(err)
	}
	// As a caller passes them: no handle, and the pseudo-handles. -1 is a
	// failed open and also "this process", -2 "this thread", -4 to -6 this
	// process's and thread's tokens. Then the same handle twice.
	for _, bad := range []uintptr{0, ^uintptr(0), ^uintptr(1), ^uintptr(3), ^uintptr(4), ^uintptr(5), 1 << (bits.UintSize - 1)} {
		for _, pair := range [][2]uintptr{{bad, 0x44}, {0x40, bad}} {
			if err := jobHandles(pair[0], pair[1]); !errors.Is(err, errJobHandles) {
				t.Errorf("jobHandles(%#x, %#x) = %v", pair[0], pair[1], err)
			}
		}
	}
	if err := jobHandles(0x40, 0x40); !errors.Is(err, errJobHandles) {
		t.Errorf("jobHandles with one handle for both = %v", err)
	}

	stdio, err := jobStdioFor(0x40, 0x44, fileTypeChar, fileTypeDisk)
	if err != nil || stdio.stdin != 0x40 || stdio.stdout != 0x44 || stdio.stderr != 0x44 || !slices.Equal(stdio.inherit, []uintptr{0x40, 0x44}) {
		t.Fatalf("jobStdioFor = %+v, %v", stdio, err)
	}
	// 0 is what Windows reports for a process, a thread or a token, and 3
	// for a pipe. Neither may stand in for NUL or the log file.
	for _, types := range [][2]uint32{{0, fileTypeDisk}, {fileTypeChar, 0}, {fileTypeDisk, fileTypeDisk}, {fileTypeChar, fileTypeChar}, {fileTypeDisk, fileTypeChar}, {3, fileTypeDisk}, {fileTypeChar, 3}} {
		if _, err := jobStdioFor(0x40, 0x44, types[0], types[1]); !errors.Is(err, errJobHandles) {
			t.Errorf("jobStdioFor with file types %v = %v", types, err)
		}
	}
	if _, err := jobStdioFor(0x40, ^uintptr(0), fileTypeChar, fileTypeDisk); !errors.Is(err, errJobHandles) {
		t.Errorf("jobStdioFor with a pseudo-handle = %v", err)
	}
}

// startJobProcess holds two inheritable handle copies while it runs. They
// stay out of every other child only because each process start in this
// module passes a handle list: Go's own StartProcess always does, and
// startJobProcess does. A direct call to the Windows API anywhere else could
// pass them on, so a new one fails here until it is looked at and listed.
// This reads the module's own source only: a dependency that starts a
// process directly is not seen.
func TestNoOtherDirectProcessStart(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("the module root is not two directories up: %v", err)
	}
	const apis = `(CreateProcess|ShellExecute|WinExec|NtCreateUserProcess|RtlCreateUserProcess)`
	direct := regexp.MustCompile(`\b` + apis + `\w*\(|NewProc\("` + apis)
	// Each file here starts processes with an explicit handle list.
	listed := map[string]bool{"internal/runner/jobtoken_windows.go": false}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); path != root && (strings.HasPrefix(name, ".") || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !direct.Match(source) {
			return nil
		}
		file, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		file = filepath.ToSlash(file)
		if _, ok := listed[file]; !ok {
			t.Errorf("%s starts a process through the Windows API directly: give it a handle list and list it here, or go through os/exec", file)
		}
		listed[file] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for file, seen := range listed {
		if !seen {
			t.Errorf("%s no longer starts a process directly: the scan has gone blind or the list is stale", file)
		}
	}
}
