//go:build windows

package runner

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/service"
	"golang.org/x/sys/windows"
)

// Tests that pass a fixture home must never claim a directory in ProgramData.
func init() {
	managedDirectory = func(home string) string {
		if home == "" {
			return ""
		}
		return filepath.Join(home, "runners")
	}
}

func TestManagedRootUsesFixtureHome(t *testing.T) {
	home := t.TempDir()
	if got := ManagedRoot(home, "build-1-abcd"); got != filepath.Join(home, "runners", "build-1-abcd") {
		t.Fatal("managed runner fixture escaped its temporary home")
	}
}

// The child hardens its real process and primary token. Hold an ordinary
// query handle across hardening to test the token DACL independently of the
// process DACL. Running as the same non-admin is stricter than a different SID.
func TestAgentProcessAndTokenDenyJobAccess(t *testing.T) {
	if os.Getenv("AGENTSMITH_TEST_PROTECT_CHILD") == "1" {
		fmt.Println("started")
		input := bufio.NewReader(os.Stdin)
		if _, err := input.ReadByte(); err != nil {
			t.Fatal(err)
		}
		if err := ProtectAgentProcess(); err != nil {
			t.Fatal(err)
		}
		fmt.Println("protected")
		_, _ = input.ReadByte()
		return
	}
	if runnerEUID() == 0 {
		const requirement = "run from an ordinary local user session outside Administrators, without elevated or operator privileges"
		if os.Getenv("AGENTSMITH_TEST_NONADMIN") == "1" {
			t.Fatal(requirement)
		}
		t.Skip(requirement)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestAgentProcessAndTokenDenyJobAccess$")
	cmd.Env = append(os.Environ(), "AGENTSMITH_TEST_PROTECT_CHILD=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	r := bufio.NewScanner(out)
	if !r.Scan() || r.Text() != "started" {
		t.Fatal("child setup failed")
	}
	pid := uint32(cmd.Process.Pid)
	before, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(before)
	if _, err := in.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if !r.Scan() || r.Text() != "protected" {
		t.Fatal("child did not secure its process and token")
	}
	for _, access := range []uint32{windows.PROCESS_VM_WRITE, windows.PROCESS_DUP_HANDLE, windows.PROCESS_CREATE_THREAD, windows.PROCESS_QUERY_LIMITED_INFORMATION} {
		h, err := windows.OpenProcess(access, false, pid)
		if err == nil {
			windows.CloseHandle(h)
		}
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Errorf("OpenProcess(%x) = %v", access, err)
		}
	}
	var token windows.Token
	err = windows.OpenProcessToken(before, windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &token)
	if err == nil {
		token.Close()
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("OpenProcessToken = %v", err)
	}
}
func TestDefaultJobDoesNotKillOnClose(t *testing.T) {
	root := t.TempDir()
	h, err := newJob(root)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	var limit windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(h, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limit)), uint32(unsafe.Sizeof(limit)), nil); err != nil {
		t.Fatal(err)
	}
	if limit.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE != 0 {
		t.Fatal("job kills on close")
	}
}

// On the CI box install the agent service, enable provisioning, register a
// managed runner and route this workflow to that runner. Set
// AGENTSMITH_TEST_MANAGED_JOB=1 to fail if the SCM services or job identity
// are missing. An interactive shell cannot attest the workflow job token.
func TestManagedJobCannotOpenServiceProcessesOrTokens(t *testing.T) {
	required := os.Getenv("AGENTSMITH_TEST_MANAGED_JOB") == "1"
	if !required && os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("requires a VM workflow running on a managed runner")
	}
	host, err := scmIdentity(runnerService)
	if err != nil {
		if required {
			t.Fatalf("cannot identify installed runner host: %v", err)
		}
		t.Skip("runner host not installed on this workflow machine")
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if !user.User.Sid.Equals(host.sid) {
		if required {
			t.Fatal("workflow identity differs from the installed runner account")
		}
		t.Skip("workflow is running on an observed runner")
	}
	if il, err := integrity(token); err != nil || il != 0x2000 {
		t.Fatal("job must run at Medium integrity")
	}
	if ok, err := token.IsRestricted(); err != nil || !ok {
		t.Fatal("job token is not restricted")
	}
	var inJob uint32
	if ok, _, err := kernel.NewProc("IsProcessInJob").Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&inJob))); ok == 0 || inJob == 0 {
		t.Fatalf("process is not in a job: %v", err)
	}
	info, err := tokenInfo(token, windows.TokenPrivileges)
	if err != nil {
		t.Fatal(err)
	}
	if (*windows.Tokenprivileges)(unsafe.Pointer(&info[0])).PrivilegeCount != 0 {
		t.Fatal("job retains privileges")
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups.AllGroups() {
		if denyJobGroup(g) && g.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY == 0 {
			t.Fatal("job retains an enabled service or logon group")
		}
	}
	agent, err := scmIdentity(agentService)
	if err != nil {
		t.Fatal(err)
	}
	if agent.sid.Equals(host.sid) {
		t.Fatal("services share an account")
	}
	for _, peer := range []serviceIdentity{agent, host} {
		for _, access := range []uint32{windows.PROCESS_VM_READ, windows.PROCESS_VM_WRITE, windows.PROCESS_CREATE_THREAD, windows.PROCESS_DUP_HANDLE} {
			h, e := windows.OpenProcess(access, false, peer.pid)
			if e == nil {
				windows.CloseHandle(h)
			}
			if !errors.Is(e, windows.ERROR_ACCESS_DENIED) {
				t.Fatalf("service process right %#x returned %v", access, e)
			}
		}
		h, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, peer.pid)
		if errors.Is(e, windows.ERROR_ACCESS_DENIED) {
			continue
		}
		if e != nil {
			t.Fatal(e)
		}
		for _, right := range []uint32{windows.TOKEN_QUERY, windows.TOKEN_DUPLICATE} {
			var serviceToken windows.Token
			e = windows.OpenProcessToken(h, right, &serviceToken)
			if e == nil {
				serviceToken.Close()
			}
			if !errors.Is(e, windows.ERROR_ACCESS_DENIED) {
				windows.CloseHandle(h)
				t.Fatalf("service token right %#x returned %v", right, e)
			}
		}
		windows.CloseHandle(h)
	}
}

func TestServiceSIDMatchesWindows(t *testing.T) {
	// SCM can derive a service SID before the service is installed.
	system, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	output, err := exec.CommandContext(t.Context(), filepath.Join(system, "sc.exe"), "showsid", runnerService).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(strings.Fields(string(output)), service.RunnerHostSID()) {
		t.Fatal("computed service SID differs from sc.exe showsid")
	}
}

func TestIntegrityReadsTokenLabel(t *testing.T) {
	// Exercise the real Go-backed GetTokenInformation buffer under -race.
	token := windows.GetCurrentProcessToken()
	rid, err := integrity(token)
	if err != nil {
		t.Fatal(err)
	}
	b, err := tokenInfo(token, windows.TokenIntegrityLevel)
	if err != nil {
		t.Fatal(err)
	}
	label := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&b[0])).Label.Sid
	if got := label.String(); got != fmt.Sprintf("S-1-16-%d", rid) {
		t.Fatalf("integrity RID %#x disagrees with token label %q", rid, got)
	}
	for _, value := range []string{"S-1-5-18", "S-1-16-8192-1"} {
		sid, err := windows.StringToSid(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := integrityRID(sid); err == nil {
			t.Errorf("accepted non-label %s", value)
		}
	}
}
