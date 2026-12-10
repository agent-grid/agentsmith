package runner

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The real-Windows proof of the job object (#376). It creates named kernel
// objects and starts processes, so it runs only with
// AGENTSMITH_TEST_WINDOWS_JOB_OBJECT=1. With the switch set nothing skips: a
// machine or session it cannot run on fails it.
const (
	jobObjectSwitch = "AGENTSMITH_TEST_WINDOWS_JOB_OBJECT"
	jobObjectChild  = "AGENTSMITH_TEST_WINDOWS_JOB_OBJECT_CHILD"
)

// The test starts this binary again, as a member of the job and as a
// job-like process. Those run here, from init, and exit before TestMain:
// its setup creates a private home directory (main_isolation_test.go),
// which a helper process neither needs nor, at Medium, should be given.
func init() {
	if spec := os.Getenv(jobObjectChild); spec == "member" {
		bufio.NewReader(os.Stdin).ReadByte() // lives until the test closes its stdin
		os.Exit(0)
	} else if spec != "" {
		os.Exit(jobObjectSquatter(spec))
	}
}

var jobObjectTestRestrict = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")

// jobObjectSquatter runs as a job would: the same account at Medium, without
// Administrators. It tries to open the test's job object, to create one of
// its own with our label under another reserved name, and then squats on
// that name with the label it can set, until its stdin closes.
func jobObjectSquatter(spec string) int {
	parts := strings.Split(spec, ",")
	if len(parts) != 4 {
		fmt.Println("FAIL child arguments")
		return 2
	}
	ours, vacant, other, trust := parts[0], parts[1], parts[2], jobTrust{owner: parts[3], service: jobTestServiceSID}
	failed := false
	report := func(what string, held bool, err error) {
		verdict := "ok  "
		if !held {
			verdict, failed = "FAIL", true
		}
		fmt.Printf("%s %s: %v\n", verdict, what, err)
	}
	name, err := jobObjectNamePtr(ours)
	if err != nil {
		fmt.Println("FAIL", err)
		return 2
	}
	for _, right := range []struct {
		name   string
		access uintptr
	}{
		{"JOB_OBJECT_QUERY", 0x4}, {"JOB_OBJECT_ASSIGN_PROCESS", 0x1}, {"JOB_OBJECT_SET_ATTRIBUTES", 0x2},
		{"JOB_OBJECT_TERMINATE", 0x8}, {"JOB_OBJECT_SET_SECURITY_ATTRIBUTES", 0x10}, {"READ_CONTROL", windows.READ_CONTROL},
		{"WRITE_DAC", windows.WRITE_DAC}, {"WRITE_OWNER", windows.WRITE_OWNER}, {"DELETE", windows.DELETE},
		{"SYNCHRONIZE", windows.SYNCHRONIZE}, {"MAXIMUM_ALLOWED", windows.MAXIMUM_ALLOWED},
	} {
		h, _, err := procOpenJobObjectW.Call(right.access, 0, uintptr(unsafe.Pointer(name)))
		if h != 0 {
			windows.CloseHandle(windows.Handle(h))
		}
		report("open the test's job object with "+right.name, h == 0 && errors.Is(err, windows.ERROR_ACCESS_DENIED), err)
	}
	h, err := createJobObject(vacant, trust)
	if err == nil {
		windows.CloseHandle(h)
	}
	report("create a job object with our High label under a reserved name", errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD), err)

	// The same name, owner and DACL, with the highest label a job can set.
	sd, err := windows.SecurityDescriptorFromString(strings.Replace(trust.sddl(), jobObjectLabel.sid, "S-1-16-8192", 1))
	if err != nil {
		fmt.Println("FAIL", err)
		return 2
	}
	attributes := windows.SecurityAttributes{SecurityDescriptor: sd}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	squat, err := jobObjectNamePtr(vacant)
	if err != nil {
		fmt.Println("FAIL", err)
		return 2
	}
	held, _, last := procCreateJobObjectW.Call(uintptr(unsafe.Pointer(&attributes)), uintptr(unsafe.Pointer(squat)))
	report("squat on that name with a Medium label", held != 0 && last != windows.ERROR_ALREADY_EXISTS, last)
	// And on a third reserved name with an object that is not a job.
	event, err := jobObjectName(other)
	if err != nil {
		fmt.Println("FAIL", err)
		return 2
	}
	_, err = windows.CreateEvent(nil, 0, 0, windows.StringToUTF16Ptr(event))
	report("squat on a third name with an event", err == nil, err)
	fmt.Println("squatting")
	bufio.NewReader(os.Stdin).ReadByte()
	if failed {
		return 1
	}
	return 0
}

// jobLikeToken derives what the test needs of a job's token from this
// process's own: Medium integrity, no privileges, Administrators deny-only.
func jobLikeToken(t *testing.T) windows.Token {
	var own, token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_QUERY|windows.TOKEN_ADJUST_DEFAULT, &own); err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	administrators, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	denyOnly := []windows.SIDAndAttributes{{Sid: administrators}}
	const disableMaxPrivilege = 0x1
	if ok, _, err := jobObjectTestRestrict.Call(uintptr(own), disableMaxPrivilege, 1, uintptr(unsafe.Pointer(&denyOnly[0])), 0, 0, 0, 0, uintptr(unsafe.Pointer(&token))); ok == 0 {
		t.Fatalf("restrict own token: %v", err)
	}
	t.Cleanup(func() { token.Close() })
	medium, err := windows.CreateWellKnownSid(windows.WinMediumLabelSid)
	if err != nil {
		t.Fatal(err)
	}
	label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: medium, Attributes: windows.SE_GROUP_INTEGRITY}}
	if err := windows.SetTokenInformation(token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), label.Size()); err != nil {
		t.Fatalf("lower the token to Medium: %v", err)
	}
	return token
}

func TestWindowsJobObject(t *testing.T) {
	if os.Getenv(jobObjectSwitch) != "1" {
		t.Skip("set " + jobObjectSwitch + "=1 on a real Windows machine, in a session at High integrity")
	}
	check := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	check(err, "read the token user")
	trust := jobTrust{owner: user.User.Sid.String(), service: jobTestServiceSID}
	var nonce [24]byte
	rand.Read(nonce[:])
	hash, vacant := hex.EncodeToString(nonce[:6]), hex.EncodeToString(nonce[6:12])
	other, free := hex.EncodeToString(nonce[12:18]), hex.EncodeToString(nonce[18:])
	// taken requires the one refusal a taken name gets and records which
	// answer Windows gave for it: that is a fact of the machine, not assumed.
	taken := func(name, what string) {
		t.Helper()
		h, err := createJobObject(name, trust)
		if err == nil {
			windows.CloseHandle(h)
		}
		if h != 0 || !errors.Is(err, errJobObjectTaken) {
			t.Fatalf("creating over %s: handle %#x, %v", what, h, err)
		}
		t.Logf("creating over %s: %v", what, err)
	}
	exe, err := os.Executable()
	check(err, "find the test binary")

	// New only, no limits, and the security it was given.
	job, err := createJobObject(hash, trust)
	check(err, "create the job object")
	taken(hash, "our own job object")
	if h, err := openJobObject(free, trust); err == nil {
		windows.CloseHandle(h)
		t.Fatal("a job object was opened under a name nobody holds")
	} else {
		t.Logf("opening a vacant name: %v", err)
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = ^uint32(0) // so that zero below was written by Windows
	check(windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil), "query the job's limits")
	if flags := limits.BasicLimitInformation.LimitFlags; flags != 0 {
		t.Fatalf("the job has limit flags %#x: no kill-on-close and no breakaway means none", flags)
	}

	// An ordinary child is its one member. The job outlives its creator's
	// handle while that member lives, and is trusted again only through
	// the checked open.
	member := exec.Command(exe)
	member.Env = append(os.Environ(), jobObjectChild+"=member")
	memberStdin, err := member.StdinPipe()
	check(err, "pipe to the member")
	check(member.Start(), "start the member")
	defer member.Wait()
	defer memberStdin.Close()
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(member.Process.Pid))
	check(err, "open the member")
	err = windows.AssignProcessToJobObject(job, process)
	windows.CloseHandle(process)
	check(err, "assign the member to the job")
	check(windows.CloseHandle(job), "close the creator's handle")
	job, err = openJobObject(hash, trust)
	check(err, "reopen the job object")
	defer windows.CloseHandle(job)
	members, err := jobObjectMembers(job)
	if err != nil || !slices.Equal(members, []uintptr{uintptr(member.Process.Pid)}) {
		t.Fatalf("job members = %v, %v; want only pid %d", members, err, member.Process.Pid)
	}
	sd, err := windows.GetSecurityInfo(job, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	check(err, "read the job object's security")
	t.Logf("job object security, read back: %s", strings.ReplaceAll(sd.String(), trust.owner, "<owner>"))

	// A job-like process gets nothing from our object, cannot make one that
	// passes for ours, and what it can make under a reserved name is refused.
	squatter := exec.Command(exe)
	squatter.Env = append(os.Environ(), jobObjectChild+"="+strings.Join([]string{hash, vacant, other, trust.owner}, ","))
	squatter.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(jobLikeToken(t))}
	squatterStdin, err := squatter.StdinPipe()
	check(err, "pipe to the job-like process")
	said, err := squatter.StdoutPipe()
	check(err, "pipe from the job-like process")
	check(squatter.Start(), "start the job-like process")
	squatting := false
	for lines := bufio.NewScanner(said); !squatting && lines.Scan(); squatting = lines.Text() == "squatting" {
		t.Logf("job-like process: %s", lines.Text())
	}
	if squatting {
		h, err := openJobObject(vacant, trust)
		if err == nil {
			windows.CloseHandle(h)
			t.Error("a squatter's job object was trusted")
		}
		t.Logf("opening the squatter's job object: %v", err)
		taken(vacant, "the squatter's job object")
		if h, err = openJobObject(other, trust); err == nil {
			windows.CloseHandle(h)
			t.Error("an event was opened as a job object")
		}
		t.Logf("opening the squatter's event: %v", err)
		taken(other, "the squatter's event")
	}
	squatterStdin.Close()
	if err := squatter.Wait(); err != nil || !squatting {
		t.Fatalf("the job-like process: %v (reached the squat: %v)", err, squatting)
	}

	memberStdin.Close()
	check(member.Wait(), "the member's exit")
	if members, err := jobObjectMembers(job); err != nil || len(members) != 0 {
		t.Fatalf("job members after the member exited = %v, %v", members, err)
	}
}
