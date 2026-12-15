package runner

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// ordinaryMember starts this binary as a plain child, which lives until
// stop is called or the test ends.
func ordinaryMember(t *testing.T, exe string) (pid uint32, stop func()) {
	t.Helper()
	member := exec.Command(exe)
	member.Env = append(os.Environ(), jobObjectChild+"=member")
	stdin, err := member.StdinPipe()
	if err == nil {
		err = member.Start()
	}
	if err != nil {
		t.Fatalf("start a member: %v", err)
	}
	var once sync.Once
	stop = func() { once.Do(func() { stdin.Close(); member.Wait() }) }
	t.Cleanup(stop)
	return uint32(member.Process.Pid), stop
}

// assign puts a process in a job through the creator's handle.
func assign(t *testing.T, job windows.Handle, pid uint32) {
	t.Helper()
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err == nil {
		err = windows.AssignProcessToJobObject(job, process)
		windows.CloseHandle(process)
	}
	if err != nil {
		t.Fatalf("assign pid %d to the job: %v", pid, err)
	}
}

// checkMembers requires each of want in the job's list, and nothing else
// there but a console host: a child that gets a hidden console of its own
// brings its conhost.exe into the job with it.
func checkMembers(t *testing.T, job windows.Handle, want ...uint32) {
	t.Helper()
	members, err := jobObjectMembers(job)
	if err != nil {
		t.Fatalf("list the job's members: %v", err)
	}
	for _, pid := range want {
		if !slices.Contains(members, uintptr(pid)) {
			t.Fatalf("pid %d is not in the member list %v", pid, members)
		}
	}
	for _, pid := range members {
		if slices.Contains(want, uint32(pid)) {
			continue
		}
		image := make([]uint16, 1024)
		n := uint32(len(image))
		process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
		if err == nil {
			err = windows.QueryFullProcessImageName(process, 0, &image[0], &n)
			windows.CloseHandle(process)
		}
		if name := filepath.Base(windows.UTF16ToString(image)); err != nil || !strings.EqualFold(name, "conhost.exe") {
			t.Fatalf("pid %d (%q, %v) is in the job: want only %v and their console hosts", pid, name, err, want)
		}
	}
	t.Logf("job members %v: %v and console hosts only", members, want)
}

var jobObjectTestLink = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtCreateSymbolicLinkObject")

// linkJobName makes one reserved name a symbolic link to another.
func linkJobName(from, to string) (windows.Handle, error) {
	name, err := windows.NewNTUnicodeString(jobObjectKernelPath + from)
	if err != nil {
		return 0, err
	}
	target, err := windows.NewNTUnicodeString(jobObjectKernelPath + to)
	if err != nil {
		return 0, err
	}
	attributes := windows.OBJECT_ATTRIBUTES{ObjectName: name}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	var link windows.Handle
	const symbolicLinkAllAccess = 0xF0001
	if status, _, _ := jobObjectTestLink.Call(uintptr(unsafe.Pointer(&link)), symbolicLinkAllAccess, uintptr(unsafe.Pointer(&attributes)), uintptr(unsafe.Pointer(target))); status != 0 {
		return 0, windows.NTStatus(status)
	}
	return link, nil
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
	// Where this ran: the level, the session and the build decide what the
	// results below mean.
	var session, n uint32
	check(windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session), "read the session")
	windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenIntegrityLevel, nil, 0, &n)
	level := make([]byte, max(n, 64))
	check(windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenIntegrityLevel, &level[0], uint32(len(level)), &n), "read the integrity level")
	major, minor, build := windows.RtlGetNtVersionNumbers()
	t.Logf("session %d, integrity %s, Windows %d.%d.%d", session, (*windows.Tokenmandatorylabel)(unsafe.Pointer(&level[0])).Label.Sid.String(), major, minor, build)

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	check(err, "read the token user")
	trust := jobTrust{owner: user.User.Sid.String(), service: jobTestServiceSID}
	var nonce [48]byte
	rand.Read(nonce[:])
	var names [8]string
	for i := range names {
		names[i] = hex.EncodeToString(nonce[6*i : 6*i+6])
	}
	hash, vacant, other, free, generous, orphan, link, target := names[0], names[1], names[2], names[3], names[4], names[5], names[6], names[7]
	exe, err := os.Executable()
	check(err, "find the test binary")
	// refused requires that a create gives no handle and the refusal that
	// is due, and records which answer Windows gave for it: that is a fact
	// of the machine, not assumed.
	refused := func(name, what string, want error) {
		t.Helper()
		h, err := createJobObject(name, trust)
		if err == nil {
			windows.CloseHandle(h)
		}
		if h != 0 || !errors.Is(err, want) {
			t.Fatalf("creating over %s: handle %#x, %v; want %v", what, h, err, want)
		}
		t.Logf("creating over %s: %v", what, err)
	}

	// New only, no limits, and the security it was given.
	job, err := createJobObject(hash, trust)
	check(err, "create the job object")
	refused(hash, "our own job object", errJobObjectTaken)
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
	// This process owns the object and is at its level, so the label plays
	// no part: OWNER RIGHTS alone refuses the owner the DACL.
	name, err := jobObjectNamePtr(hash)
	check(err, "name the job object")
	if h, _, err := procOpenJobObjectW.Call(windows.WRITE_DAC, 0, uintptr(unsafe.Pointer(name))); h != 0 || !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("the owner opening its object with WRITE_DAC: handle %#x, %v", h, err)
	}
	// A job object that grants the caller everything is the one case where
	// Windows hands back a handle to the existing object. It is closed.
	name, err = jobObjectNamePtr(generous)
	check(err, "name a job object")
	open, _, last := procCreateJobObjectW.Call(0, uintptr(unsafe.Pointer(name)))
	if open == 0 {
		t.Fatalf("create a job object with default security: %v", last)
	}
	refused(generous, "a job object that grants us everything", errJobObjectTaken)
	windows.CloseHandle(windows.Handle(open))

	// Two ordinary children are its members. The name lives only while a
	// handle is open, so a second handle is held, as the custodian will,
	// before the creator's is closed. The object is trusted again only
	// through the checked open.
	first, stopFirst := ordinaryMember(t, exe)
	second, stopSecond := ordinaryMember(t, exe)
	assign(t, job, first)
	assign(t, job, second)
	keeper, err := openJobObject(hash, trust)
	check(err, "open a second handle")
	defer windows.CloseHandle(keeper)
	check(windows.CloseHandle(job), "close the creator's handle")
	job, err = openJobObject(hash, trust)
	check(err, "reopen the job object")
	defer windows.CloseHandle(job)
	checkMembers(t, job, first, second)
	// The real kernel on a buffer that is too small: more processes than
	// pids, which completeJobList answers by asking again.
	assigned, fitted, err := jobObjectMemberQuery(job)(1)
	if err != nil || assigned < 2 || len(fitted) != 1 {
		t.Fatalf("a member list with room for one pid: %d assigned, %v, %v", assigned, fitted, err)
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
		refused(vacant, "the squatter's job object", errJobObjectTaken)
		if h, err = openJobObject(other, trust); err == nil {
			windows.CloseHandle(h)
			t.Error("an event was opened as a job object")
		}
		t.Logf("opening the squatter's event: %v", err)
		refused(other, "the squatter's event", errJobNameNotAJob)
	}
	squatterStdin.Close()
	if err := squatter.Wait(); err != nil || !squatting {
		t.Fatalf("the job-like process: %v (reached the squat: %v)", err, squatting)
	}

	stopFirst()
	stopSecond()
	if members, err := jobObjectMembers(job); err != nil || len(members) != 0 {
		t.Fatalf("job members after both exited = %v, %v", members, err)
	}

	// The other half of the name's lifetime: with no handle open the name
	// is vacant, though a member still runs, and anyone may take it.
	lost, err := createJobObject(orphan, trust)
	check(err, "create a second job object")
	third, _ := ordinaryMember(t, exe)
	assign(t, lost, third)
	check(windows.CloseHandle(lost), "close its only handle")
	if h, err := openJobObject(orphan, trust); err == nil {
		windows.CloseHandle(h)
		t.Fatal("a job object was opened by name with no handle left open")
	} else {
		t.Logf("opening a job object nobody holds, its member alive: %v", err)
	}
	retaken, err := createJobObject(orphan, trust)
	check(err, "take the name of a job object nobody holds")
	if members, err := jobObjectMembers(retaken); err != nil || len(members) != 0 {
		t.Fatalf("the object now under that name has members %v, %v: it is not a new one", members, err)
	}
	windows.CloseHandle(retaken)

	// A link under a reserved name that leads to a vacant one: Windows
	// creates our object at the far end, and only the name read back shows it.
	if session != 0 {
		t.Logf("session %d is not session 0: a link under a reserved name was not tried", session)
		return
	}
	alias, err := linkJobName(link, target)
	check(err, "make a reserved name a link")
	defer windows.CloseHandle(alias)
	h, err := createJobObject(link, trust)
	if err == nil {
		windows.CloseHandle(h)
		t.Fatal("a job object created through a link was trusted")
	}
	t.Logf("creating through a link to a vacant name: %v", err)
}
