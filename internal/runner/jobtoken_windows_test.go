package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The real-Windows proof of the job token (#373). It starts processes under
// a derived token, so it runs only with AGENTSMITH_TEST_WINDOWS_JOB_TOKEN=1.
// With the switch set nothing skips: a machine or session it cannot run on
// fails it.
const (
	jobTokenSwitch = "AGENTSMITH_TEST_WINDOWS_JOB_TOKEN"
	jobTokenChild  = "AGENTSMITH_TEST_WINDOWS_JOB_TOKEN_CHILD"
)

// The test starts this binary again under the job token. That process
// reports on itself here and exits before any test runs.
func init() {
	if spec := os.Getenv(jobTokenChild); spec == "exit" {
		os.Exit(0)
	} else if spec != "" {
		os.Exit(jobTokenChildReport(spec))
	}
}

type accessRight struct {
	name   string
	access uint32
	// closed: a read or write right, which the mandatory policy refuses to
	// a Medium process on a higher object whatever the DACL says. The others
	// are rights the policy leaves to the DACL; they are reported, not judged.
	closed bool
}

var parentProcessRights = []accessRight{
	{"PROCESS_VM_READ", windows.PROCESS_VM_READ, true},
	{"PROCESS_VM_WRITE", windows.PROCESS_VM_WRITE, true},
	{"PROCESS_VM_OPERATION", windows.PROCESS_VM_OPERATION, true},
	{"PROCESS_CREATE_THREAD", windows.PROCESS_CREATE_THREAD, true},
	{"PROCESS_DUP_HANDLE", windows.PROCESS_DUP_HANDLE, true},
	{"PROCESS_CREATE_PROCESS", windows.PROCESS_CREATE_PROCESS, true},
	{"PROCESS_SET_INFORMATION", windows.PROCESS_SET_INFORMATION, true},
	{"PROCESS_SET_QUOTA", windows.PROCESS_SET_QUOTA, true},
	{"PROCESS_SUSPEND_RESUME", windows.PROCESS_SUSPEND_RESUME, true},
	{"PROCESS_QUERY_INFORMATION", windows.PROCESS_QUERY_INFORMATION, true},
	{"WRITE_DAC", windows.WRITE_DAC, true},
	{"WRITE_OWNER", windows.WRITE_OWNER, true},
	{"PROCESS_TERMINATE", windows.PROCESS_TERMINATE, false},
	{"SYNCHRONIZE", windows.SYNCHRONIZE, false},
}

// The run decides where TOKEN_DUPLICATE belongs: it is reported, not judged,
// until a real machine has shown whether the label refuses it.
var parentTokenRights = []accessRight{
	{"TOKEN_QUERY", windows.TOKEN_QUERY, true},
	{"TOKEN_QUERY_SOURCE", windows.TOKEN_QUERY_SOURCE, true},
	{"TOKEN_ADJUST_PRIVILEGES", windows.TOKEN_ADJUST_PRIVILEGES, true},
	{"TOKEN_ADJUST_GROUPS", windows.TOKEN_ADJUST_GROUPS, true},
	{"TOKEN_ADJUST_DEFAULT", windows.TOKEN_ADJUST_DEFAULT, true},
	{"TOKEN_ADJUST_SESSIONID", windows.TOKEN_ADJUST_SESSIONID, true},
	{"WRITE_DAC", windows.WRITE_DAC, true},
	{"WRITE_OWNER", windows.WRITE_OWNER, true},
	{"TOKEN_DUPLICATE", windows.TOKEN_DUPLICATE, false},
	{"TOKEN_ASSIGN_PRIMARY", windows.TOKEN_ASSIGN_PRIMARY, false},
	{"TOKEN_IMPERSONATE", windows.TOKEN_IMPERSONATE, false},
}

// jobTokenChildReport runs under the job token. It prints what its own token
// holds and what it can open of its parent, and returns 0 only if every rule
// held. labelled says the parent's token carries the lockdown label.
func jobTokenChildReport(spec string) int {
	var parent uint32
	var leaked uintptr
	var labelled bool
	if _, err := fmt.Sscanf(spec, "%d,%d,%t", &parent, &leaked, &labelled); err != nil {
		fmt.Println("FAIL child arguments:", err)
		return 2
	}
	failed := false
	report := func(rule string, held bool, detail any) {
		verdict := "ok  "
		if !held {
			verdict, failed = "FAIL", true
		}
		fmt.Printf("%s %s: %v\n", verdict, rule, detail)
	}
	view, err := readToken(windows.GetCurrentProcessToken())
	report("read own token", err == nil, err)
	if err == nil {
		report("only SeChangeNotifyPrivilege", slices.Equal(view.privileges, []string{changeNotifyPrivilege}), view.privileges)
		report("Medium integrity", view.integrity == integrityMedium, fmt.Sprintf("%#x", view.integrity))
		var denyOnly []string
		for _, g := range view.groups {
			if g.attributes&groupDenyOnly != 0 {
				denyOnly = append(denyOnly, g.sid)
			}
		}
		report("deny-only groups include the logon SID", slices.ContainsFunc(denyOnly, func(sid string) bool { return strings.HasPrefix(sid, logonSIDPrefix) }), denyOnly)
		report("no privileged group enabled", !slices.ContainsFunc(view.groups, func(g tokenGroup) bool {
			return slices.Contains(privilegedGroups, g.sid) && g.attributes&groupEnabled != 0
		}), "Administrators deny-only: "+fmt.Sprint(slices.Contains(denyOnly, "S-1-5-32-544")))
		err = checkJobToken(view, jobTokenKeepsLogonSID)
		report("job token rules", err == nil, err)
	} else {
		fmt.Println("token metadata unavailable after read failure; no privilege or integrity verdict")
	}
	err = checkJobDefaultDACL(windows.GetCurrentProcessToken())
	report("own token default DACL is user and SYSTEM only", err == nil, err)
	// The read above went through a pseudo-handle, which skips the access
	// check. Tools open their own token and process, so report that too.
	var own windows.Token
	if err = windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &own); err == nil {
		queried, readErr := readToken(own)
		report("read own token through TOKEN_QUERY", readErr == nil, readErr)
		if readErr == nil {
			report("queried token privileges and integrity", slices.Equal(queried.privileges, []string{changeNotifyPrivilege}) && queried.integrity == integrityMedium, fmt.Sprintf("%v, %#x", queried.privileges, queried.integrity))
		}
		held, rawErr := tokenInformation(own, windows.TokenPrivileges)
		report("read raw privilege metadata", rawErr == nil, rawErr)
		if rawErr == nil {
			for _, p := range (*windows.Tokenprivileges)(unsafe.Pointer(&held[0])).AllPrivileges() {
				fmt.Printf("raw privilege LUID high=%d low=%d attributes=%#x\n", p.Luid.HighPart, p.Luid.LowPart, p.Attributes)
			}
		}
		own.Close()
	}
	report("open own token with TOKEN_QUERY", err == nil, err)
	self, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(os.Getpid()))
	if err == nil {
		windows.CloseHandle(self)
	}
	report("open own process by pid", err == nil, err)

	for _, right := range parentProcessRights {
		h, err := windows.OpenProcess(right.access, false, parent)
		if err == nil {
			windows.CloseHandle(h)
		}
		report("parent process "+right.name, !right.closed || errors.Is(err, windows.ERROR_ACCESS_DENIED), err)
	}
	// The parent grants its own user everything through the DACL, and the
	// level does not refuse this right. Without it no token right below is
	// tried, so a refusal here is a failure, not something to report.
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, parent)
	report("parent process PROCESS_QUERY_LIMITED_INFORMATION", err == nil, err)
	if err == nil {
		defer windows.CloseHandle(process)
		for _, right := range parentTokenRights {
			var token windows.Token
			err := windows.OpenProcessToken(process, right.access, &token)
			if err == nil {
				token.Close()
			}
			report("parent token "+right.name, !right.closed || !labelled || errors.Is(err, windows.ERROR_ACCESS_DENIED), err)
		}
	}
	// The parent holds this handle inheritable and left it off the list. If
	// it came along anyway, this write reaches the parent's pipe.
	var n uint32
	err = windows.WriteFile(windows.Handle(leaked), []byte("leaked"), &n, nil)
	report("write to the parent's inheritable handle", true, err)
	if failed {
		return 1
	}
	return 0
}

// standInJobToken is for tests only: the job token of a session that is not
// the runner host service. An administrator's session holds neither SERVICE
// nor a per-service SID and its token carries no lockdown label, so
// newJobToken refuses it. This leaves out that one check. The derivation and
// the check of the derived token are the production ones.
func standInJobToken() (windows.Token, error) {
	return deriveJobToken(func(tokenView, string) error { return nil })
}

// grantUserOwnObjects makes this process and its token grant their own user
// everything through the DACL, as an unlocked runner host's do: a job runs as
// the host's own account. An administrator's objects grant Administrators
// instead, which the job token holds deny-only. With the user granted, only
// the job's integrity level refuses what the child is refused.
func grantUserOwnObjects(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:(A;;GA;;;" + user.User.Sid.String() + ")(A;;GA;;;SY)(A;;GA;;;BA)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	var own windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.WRITE_DAC, &own); err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	for _, object := range []windows.Handle{windows.CurrentProcess(), windows.Handle(own)} {
		if err := windows.SetSecurityInfo(object, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
			t.Fatalf("grant the user this process and its token: %v", err)
		}
	}
}

func TestWindowsJobToken(t *testing.T) {
	if os.Getenv(jobTokenSwitch) != "1" {
		t.Skip("set " + jobTokenSwitch + "=1 on a real Windows machine, in a session above Medium integrity")
	}
	if token, err := newJobToken(); err == nil {
		token.Close()
		t.Fatal("newJobToken derived a token in a session that is not the runner host service")
	} else {
		t.Logf("newJobToken in this session: %v", err)
	}
	token, err := standInJobToken()
	if err != nil {
		t.Fatalf("derive the job token: %v", err)
	}
	defer token.Close()
	t.Run("default DACL does not inherit the host's", func(t *testing.T) { testJobDefaultDACL(t) })
	grantUserOwnObjects(t)
	t.Run("no start leaves a handle behind", func(t *testing.T) { failedJobStarts(t, token) })
	t.Run("the token alone", func(t *testing.T) { runJobTokenChild(t, token, false) })

	// A stand-in for service lockdown (a later PR), which labels the host's
	// token High with no-read-up and no-write-up. Without that label a
	// Medium process may read the token of any process it can see, and
	// newJobToken refuses to derive from it.
	var own windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.WRITE_OWNER|windows.READ_CONTROL, &own); err != nil {
		t.Fatalf("open own token: %v", err)
	}
	defer own.Close()
	label := func() string {
		sd, err := windows.GetSecurityInfo(windows.Handle(own), windows.SE_KERNEL_OBJECT, windows.LABEL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatalf("read own token's label: %v", err)
		}
		return sd.String()
	}
	before := label()
	if checkRunnerHost(hostTokenView(), before, testHostSID) == nil {
		t.Fatalf("this session's token counts as locked down before the stand-in: %s", before)
	}
	lockdown, err := windows.SecurityDescriptorFromString("S:(ML;;NRNW;;;HI)")
	if err != nil {
		t.Fatal(err)
	}
	sacl, _, err := lockdown.SACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetSecurityInfo(windows.Handle(own), windows.SE_KERNEL_OBJECT, windows.LABEL_SECURITY_INFORMATION, nil, nil, nil, sacl); err != nil {
		t.Fatalf("label own token: %v", err)
	}
	t.Logf("own token's label: %s before, %s with the stand-in", before, label())
	if err := checkRunnerHost(hostTokenView(), label(), testHostSID); err != nil {
		t.Fatalf("the stand-in label is not read back as lockdown: %v", err)
	}
	t.Run("with the lockdown label on the parent's token", func(t *testing.T) { runJobTokenChild(t, token, true) })
}

var procGetProcessHandleCount = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")

// failedJobStarts takes each failure exit of startJobProcess that a caller
// can provoke, and then a start that succeeds, many times over, and checks
// that the process ends up with no more open handles: a copy left open
// would add one per call.
func failedJobStarts(t *testing.T, token windows.Token) {
	open := func(name string, flag int) windows.Handle {
		f, err := os.OpenFile(name, flag, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return windows.Handle(f.Fd())
	}
	logPath := filepath.Join(t.TempDir(), "job.log")
	log, logReadOnly := open(logPath, os.O_RDWR|os.O_CREATE), open(logPath, os.O_RDONLY)
	nul, nulWriteOnly, nulReadWrite := open(os.DevNull, os.O_RDONLY), open(os.DevNull, os.O_WRONLY), open(os.DevNull, os.O_RDWR)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	handles := func() uint32 {
		var n uint32
		if ok, _, err := procGetProcessHandleCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&n))); ok == 0 {
			t.Fatalf("count own handles: %v", err)
		}
		return n
	}
	env := []string{"A=B"}
	const rounds = 64
	for _, c := range []struct {
		name     string
		exe      string
		env      []string
		nul, log windows.Handle
		want     error // nil: any error
	}{
		{"a relative program path", filepath.Base(exe), env, nul, log, nil},
		// Refused as given, before anything is duplicated.
		{"a failed open as NUL", exe, env, windows.InvalidHandle, log, errJobHandles},
		{"a failed open as the log file", exe, env, nul, windows.InvalidHandle, errJobHandles},
		{"this thread as the log file", exe, env, nul, ^windows.Handle(1), errJobHandles},
		{"no handle as NUL", exe, env, 0, log, errJobHandles},
		// The copies ask for the least access, so these cannot be duplicated:
		// the first before any copy exists, the second with one copy held.
		{"NUL without read access", exe, env, nulWriteOnly, log, windows.ERROR_ACCESS_DENIED},
		{"a log file without append access", exe, env, nul, logReadOnly, windows.ERROR_ACCESS_DENIED},
		// Both copies exist and one is not what it stands for.
		{"a disk file as NUL", exe, env, logReadOnly, log, errJobHandles},
		{"NUL as the log file", exe, env, nul, nulReadWrite, errJobHandles},
		{"a NUL inside the environment", exe, []string{"A=\x00"}, nul, log, errJobEnvironment},
		{"an empty environment entry", exe, []string{"A=B", "", "C=D"}, nul, log, errJobEnvironment},
		{"a program that does not exist", filepath.Join(t.TempDir(), "missing.exe"), env, nul, log, windows.ERROR_FILE_NOT_FOUND},
	} {
		before := handles()
		for range rounds {
			started, err := startJobProcess(token, c.exe, syscall.EscapeArg(c.exe), c.env, 0, c.nul, c.log)
			if err == nil {
				windows.TerminateProcess(started.Process, 3)
				t.Fatalf("%s: a process started", c.name)
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("%s: %v, want %v", c.name, err, c.want)
			}
			if started != (windows.ProcessInformation{}) {
				t.Fatalf("%s: a failed start returned handles: %+v", c.name, started)
			}
		}
		if grew := int64(handles()) - int64(before); grew >= rounds {
			t.Errorf("%s: %d failed starts left %d more handles open", c.name, rounds, grew)
		}
	}
	// A start that succeeds closes its two copies as well.
	before := handles()
	for range rounds {
		started, err := startJobProcess(token, exe, syscall.EscapeArg(exe), append(os.Environ(), jobTokenChild+"=exit"), 0, nul, log)
		if err != nil {
			t.Fatalf("a start that should succeed: %v", err)
		}
		windows.WaitForSingleObject(started.Process, 60_000)
		windows.CloseHandle(started.Thread)
		windows.CloseHandle(started.Process)
	}
	if grew := int64(handles()) - int64(before); grew >= rounds {
		t.Errorf("%d successful starts left %d more handles open", rounds, grew)
	}
}

// runJobTokenChild starts this binary under the job token, while this
// process holds an inheritable handle that is not on the child's list.
func runJobTokenChild(t *testing.T, token windows.Token, labelled bool) {
	check := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	log, err := os.Create(filepath.Join(t.TempDir(), "job.log"))
	check(err, "create the log file")
	defer log.Close()
	nul, err := os.Open(os.DevNull)
	check(err, "open NUL")
	defer nul.Close()
	r, w, err := os.Pipe()
	check(err, "create a pipe")
	defer r.Close()
	defer w.Close()
	check(windows.SetHandleInformation(windows.Handle(w.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT), "make the pipe inheritable")
	exe, err := os.Executable()
	check(err, "find the test binary")
	env := append(os.Environ(), fmt.Sprintf("%s=%d,%d,%t", jobTokenChild, os.Getpid(), w.Fd(), labelled))
	child, err := startJobProcess(token, exe, syscall.EscapeArg(exe), env, 0, windows.Handle(nul.Fd()), windows.Handle(log.Fd()))
	check(err, "start a process under the job token")
	defer windows.CloseHandle(child.Process)
	check(windows.CloseHandle(child.Thread), "close the child's thread handle")
	if event, err := windows.WaitForSingleObject(child.Process, 60_000); event != windows.WAIT_OBJECT_0 {
		windows.TerminateProcess(child.Process, 3)
		t.Fatalf("the child did not exit: %#x, %v", event, err)
	}
	var code uint32
	check(windows.GetExitCodeProcess(child.Process, &code), "read the child's exit code")
	said, err := os.ReadFile(log.Name())
	check(err, "read the child's log")
	t.Logf("the child under the job token said:\n%s", said)
	check(w.Close(), "close the pipe")
	if got, err := io.ReadAll(r); err != nil || len(got) != 0 {
		t.Fatalf("the child wrote %q to a handle outside its list (%v)", got, err)
	}
	if code != 0 {
		t.Fatalf("the child exited %d", code)
	}
}

// A real host will remove the user/logon SID from its own default DACL.
// Poison this test process's default that way before deriving, restore it
// afterward, and require the production derivation to replace the copy.
func testJobDefaultDACL(t *testing.T) {
	var source windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_ADJUST_DEFAULT, &source); err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	original, err := tokenInformation(source, windows.TokenDefaultDacl)
	if err != nil {
		t.Fatal(err)
	}
	set := func(info *jobTokenDefaultDACL) error {
		return windows.SetTokenInformation(source, windows.TokenDefaultDacl, (*byte)(unsafe.Pointer(info)), uint32(unsafe.Sizeof(*info)))
	}
	defer func() {
		if err := set((*jobTokenDefaultDACL)(unsafe.Pointer(&original[0]))); err != nil {
			t.Errorf("restore the source default DACL: %v", err)
		}
	}()
	sd, err := windows.SecurityDescriptorFromString("D:(A;;GA;;;SY)(A;;GA;;;" + testHostSID + ")")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := set(&jobTokenDefaultDACL{acl}); err != nil {
		t.Fatal(err)
	}
	token, err := standInJobToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	if err := checkJobDefaultDACL(token); err != nil {
		t.Fatalf("derived token kept the host-only defaults: %v", err)
	}
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	userSID := user.User.Sid.String()
	// Fail closed on every class of inherited or permissive default.
	for _, c := range []struct {
		name string
		sddl string
	}{
		{"host only", "D:(A;;GA;;;SY)(A;;GA;;;" + testHostSID + ")"},
		{"extra trustee", "D:(A;;GA;;;SY)(A;;GA;;;" + userSID + ")(A;;GA;;;WD)"},
		{"duplicate trustee", "D:(A;;GA;;;SY)(A;;GA;;;SY)"},
		{"read only", "D:(A;;GA;;;SY)(A;;GR;;;" + userSID + ")"},
		{"inherited entry", "D:(A;;GA;;;SY)(A;ID;GA;;;" + userSID + ")"},
		{"deny entry", "D:(A;;GA;;;SY)(D;;GA;;;" + userSID + ")"},
		{"empty", "D:"},
		{"null", "D:NO_ACCESS_CONTROL"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(c.sddl)
			if err != nil {
				t.Fatal(err)
			}
			acl, _, err := sd.DACL()
			if err != nil {
				t.Fatal(err)
			}
			info := jobTokenDefaultDACL{acl}
			if err := windows.SetTokenInformation(token, windows.TokenDefaultDacl, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
				t.Fatal(err)
			}
			if err := checkJobDefaultDACL(token); err == nil {
				t.Fatal("invalid job default DACL accepted")
			}
		})
	}
	t.Log("host-only default replaced; tampered job default refused")
}
