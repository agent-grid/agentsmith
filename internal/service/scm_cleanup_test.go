package service

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// fakeSCMCleanup is an uninstall against a fake machine: a clock that only
// the waits advance, a hive that unloads after hiveFrees (never, when
// negative), and a profile removal that reports a file in use until
// fileFrees.
type fakeSCMCleanup struct {
	scmCleanup
	calls     []string
	waits     []time.Duration
	waited    time.Duration
	hiveFrees time.Duration
	fileFrees time.Duration
	// stateErr: reading the hive's state fails from stateFails on.
	stateErr   error
	stateFails time.Duration
	// accountAt is the clock when the account was deleted.
	accountAt  time.Duration
	accountErr error
	profileErr error
	homeErr    error
	// touchedLoaded: the profile removal was called while the hive was
	// loaded or its state unknown, which must never happen.
	touchedLoaded bool
}

var errFakeInUse = errors.New("a file is in use")

func newFakeSCMCleanup() *fakeSCMCleanup {
	f := &fakeSCMCleanup{}
	step := func(name string, err *error) func() error {
		return func() error {
			f.calls = append(f.calls, name)
			if err != nil {
				return *err
			}
			return nil
		}
	}
	loaded := func() (bool, error) {
		if f.stateErr != nil && f.waited >= f.stateFails {
			return false, f.stateErr
		}
		return f.hiveFrees < 0 || f.waited < f.hiveFrees, nil
	}
	f.scmCleanup = scmCleanup{
		removeRights: step("rights", nil),
		removeAccount: func() error {
			f.calls = append(f.calls, "account")
			f.accountAt = f.waited
			return f.accountErr
		},
		removeHome: step("home", &f.homeErr), removeBinary: step("binary", nil), finish: step("record", nil),
		removeProfile: func() error {
			f.calls = append(f.calls, "profile")
			if on, err := loaded(); on || err != nil {
				f.touchedLoaded = true
			}
			if f.profileErr != nil {
				return f.profileErr
			}
			if f.waited < f.fileFrees {
				return errFakeInUse
			}
			return nil
		},
		profileLoaded: loaded,
		profileBusy:   func(err error) bool { return errors.Is(err, errFakeInUse) },
		profile:       `C:\Users\agentsmith`,
		now:           func() time.Time { return time.Unix(0, 0).Add(f.waited) },
		wait: func(d time.Duration) {
			f.waits = append(f.waits, d)
			f.waited += d
		},
	}
	return f
}

// check fails the test when a loaded profile was passed to the removal.
func (f *fakeSCMCleanup) check(t *testing.T) {
	t.Helper()
	if f.touchedLoaded {
		t.Errorf("the profile removal was called while the hive was loaded or its state unknown; calls %v", f.calls)
	}
}

func (f *fakeSCMCleanup) count(call string) int {
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

// #365, cause 2: Windows keeps the removed account's registry hive loaded.
// Uninstall waits for it within the bound, never touches a loaded profile,
// finishes everything else, and says once what is left. The run after a
// restart removes the profile and the record and exits 0.
func TestSCMUninstallWithABusyProfileLeavesOnlyTheProfile(t *testing.T) {
	f := newFakeSCMCleanup()
	f.hiveFrees = -1
	err := f.run()
	f.check(t)
	if cliutil.Code(err) != scmProfileBusyExit || f.waited != scmProfileWindow {
		t.Fatalf("busy profile: exit %d after %v: %v", cliutil.Code(err), f.waited, err)
	}
	if want := []string{"rights", "account", "home", "binary"}; !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v: the loaded profile is not touched and the record stays", f.calls, want)
	}
	for _, want := range []string{"uninstalled, with one leftover", `C:\Users\agentsmith`, "Restart Windows", "agentsmith service uninstall agent"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q is missing %q", err, want)
		}
	}
	if strings.Count(err.Error(), "profile in use") != 1 || strings.Contains(err.Error(), "uninstall left") {
		t.Errorf("the leftover is not listed once, as the only one: %q", err)
	}
	// The wait backs off from a quarter of a second to two seconds and ends
	// exactly at the bound.
	want := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second}
	for range 14 {
		want = append(want, 2*time.Second)
	}
	want = append(want, 250*time.Millisecond)
	if !slices.Equal(f.waits, want) {
		t.Errorf("waits = %v, want %v", f.waits, want)
	}

	// After the restart the hive is not loaded.
	f.hiveFrees, f.calls, f.waited = 0, nil, 0
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
	f.check(t)
	if want := []string{"rights", "account", "profile", "home", "binary", "record"}; !slices.Equal(f.calls, want) || f.waited != 0 {
		t.Fatalf("second run = %v after %v, want %v without waiting", f.calls, f.waited, want)
	}
}

// The hive unloads a few seconds after the service process exits: the same
// run removes everything and exits 0, and the account goes only after the
// wait.
func TestSCMUninstallWaitsForTheProfileToUnload(t *testing.T) {
	f := newFakeSCMCleanup()
	f.hiveFrees = 5 * time.Second
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
	f.check(t)
	if want := []string{"rights", "account", "profile", "home", "binary", "record"}; !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	if f.waited < f.hiveFrees || f.waited >= scmProfileWindow {
		t.Fatalf("waited %v for a hive that unloads after %v", f.waited, f.hiveFrees)
	}
	if f.accountAt < f.hiveFrees {
		t.Fatalf("the account was deleted after %v, before the hive unloaded at %v", f.accountAt, f.hiveFrees)
	}
}

// A file in the profile that something still has open is retried within the
// same bound; one that stays open is the same single leftover.
func TestSCMUninstallRetriesAProfileFileInUse(t *testing.T) {
	f := newFakeSCMCleanup()
	f.fileFrees = 3 * time.Second
	if err := f.run(); err != nil || f.calls[len(f.calls)-1] != "record" {
		t.Fatalf("a file that frees after %v: %v, calls %v", f.fileFrees, err, f.calls)
	}
	f.check(t)

	f = newFakeSCMCleanup()
	f.hiveFrees, f.fileFrees = 20*time.Second, time.Hour
	err := f.run()
	f.check(t)
	if cliutil.Code(err) != scmProfileBusyExit || f.waited != scmProfileWindow || slices.Contains(f.calls, "record") {
		t.Fatalf("a file that stays open: exit %d after %v, calls %v: %v", cliutil.Code(err), f.waited, f.calls, err)
	}
}

// The hive's state is read again before every attempt: a profile that is
// loaded again between two attempts (a file was in use, and meanwhile
// something loaded the hive) is not passed to the removal a second time.
func TestSCMUninstallReadsTheHiveBeforeEveryAttempt(t *testing.T) {
	f := newFakeSCMCleanup()
	f.fileFrees = time.Hour
	reads := 0
	f.profileLoaded = func() (bool, error) {
		reads++
		return reads > 2, nil // unloaded for the wait and the first attempt, then loaded
	}
	err := f.run()
	if cliutil.Code(err) != scmProfileBusyExit || f.count("profile") != 1 || reads != 3 {
		t.Fatalf("exit %d, %d removal attempts after %d reads of the hive's state, want exit 8, one attempt, three reads: %v",
			cliutil.Code(err), f.count("profile"), reads, err)
	}
}

// A leftover from another cause (a foreign entry, a reparse point, an ACL
// that fails the checks) is listed, keeps the record, and exits 1 without
// waiting or asking for a restart. With a busy profile as well, both are
// listed and the exit is still 1: a restart alone would not finish it.
func TestSCMUninstallOtherLeftoverKeepsRecordAndExits1(t *testing.T) {
	f := newFakeSCMCleanup()
	f.homeErr = errors.New(`left service data entry "notes.txt": unexpected file owner`)
	err := f.run()
	f.check(t)
	if cliutil.Code(err) != cliutil.Failure || strings.Contains(err.Error(), "Restart") || f.waited != 0 {
		t.Fatalf("other leftover: %v (code %d, waited %v)", err, cliutil.Code(err), f.waited)
	}
	for _, want := range []string{"agent home", "notes.txt", "installation record", "agentsmith service uninstall agent"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q is missing %q", err, want)
		}
	}
	if want := []string{"rights", "account", "profile", "home", "binary"}; !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v (the record stays)", f.calls, want)
	}

	f = newFakeSCMCleanup()
	f.hiveFrees, f.homeErr = -1, errors.New(`left service data entry "notes.txt": unexpected file owner`)
	err = f.run()
	f.check(t)
	if cliutil.Code(err) != cliutil.Failure {
		t.Fatalf("two leftovers: exit %d: %v", cliutil.Code(err), err)
	}
	for _, want := range []string{"notes.txt", "profile in use", "restart of Windows"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q is missing %q", err, want)
		}
	}
}

// A hive state that cannot be read counts as loaded: the profile is never
// passed to the removal, everything else is removed, the record stays, and
// the read error is reported with exit 1 (a restart is not known to help).
// The same holds when the state stops being readable between two attempts.
func TestSCMUninstallUnreadableHiveStateLeavesTheProfile(t *testing.T) {
	for _, c := range []struct {
		name       string
		stateFails time.Duration
		fileFrees  time.Duration
		waited     time.Duration
		attempts   int
	}{
		{"never readable", 0, 0, scmProfileWindow, 0},
		{"unreadable before the second attempt", 250 * time.Millisecond, time.Hour, 250 * time.Millisecond, 1},
	} {
		f := newFakeSCMCleanup()
		f.stateErr, f.stateFails, f.fileFrees = errors.New("registry unavailable"), c.stateFails, c.fileFrees
		err := f.run()
		f.check(t)
		if cliutil.Code(err) != cliutil.Failure || f.waited != c.waited || f.count("profile") != c.attempts || f.count("record") != 0 {
			t.Errorf("%s: exit %d after %v, calls %v: %v", c.name, cliutil.Code(err), f.waited, f.calls, err)
			continue
		}
		for _, want := range []string{"service account profile", "could not be read", "registry unavailable", "installation record"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q is missing %q", c.name, err, want)
			}
		}
		if f.count("home") != 1 || f.count("binary") != 1 {
			t.Errorf("%s: the rest was not removed: calls %v", c.name, f.calls)
		}
	}
}

// When the account cannot be deleted, the profile is not touched: something
// could still log on as the account. Both are listed, exit 1.
func TestSCMUninstallKeepsTheProfileWhenTheAccountStays(t *testing.T) {
	f := newFakeSCMCleanup()
	f.accountErr = errors.New("the account no longer matches the recorded SID")
	err := f.run()
	f.check(t)
	if cliutil.Code(err) != cliutil.Failure || f.count("profile") != 0 || f.count("record") != 0 {
		t.Fatalf("exit %d, calls %v: %v", cliutil.Code(err), f.calls, err)
	}
	for _, want := range []string{"service account (the account no longer matches", "service account profile (not touched: the account could not be deleted)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q is missing %q", err, want)
		}
	}
}

// A profile removal that fails for a reason other than a file in use is not
// retried: it is listed with its reason, the record stays, exit 1.
func TestSCMUninstallListsAProfileRemovalThatFails(t *testing.T) {
	f := newFakeSCMCleanup()
	f.profileErr = errors.New("the profile cannot be deleted")
	err := f.run()
	f.check(t)
	if cliutil.Code(err) != cliutil.Failure || f.waited != 0 {
		t.Fatalf("exit %d after %v: %v", cliutil.Code(err), f.waited, err)
	}
	if want := []string{"rights", "account", "profile", "home", "binary"}; !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v: one attempt, the rest removed, the record kept", f.calls, want)
	}
	if !strings.Contains(err.Error(), "service account profile (the profile cannot be deleted)") || strings.Contains(err.Error(), "Restart") {
		t.Errorf("error %q does not list the profile with its reason", err)
	}
}

// A failure that makes every further step unsafe (the backup and restore
// privileges could not be disabled again) stops uninstall where it is: the
// installation directory and the record are not touched.
func TestSCMUninstallStopsWhenAStepSaysSo(t *testing.T) {
	f := newFakeSCMCleanup()
	f.homeErr = errors.Join(errors.New(`left service data entry "agent.log"`), errSCMStopUninstall)
	err := f.run()
	if cliutil.Code(err) != cliutil.Failure || !strings.Contains(err.Error(), "stopped and removed nothing further") || !strings.Contains(err.Error(), "agent.log") {
		t.Fatalf("exit %d: %v", cliutil.Code(err), err)
	}
	if want := []string{"rights", "account", "profile", "home"}; !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v: nothing after the step that stopped", f.calls, want)
	}
}

// #366: a first install whose enrollment does not succeed is undone, and
// keeps the enrollment's exit code. An installation that was there before
// the run is not, nor an install without enrollment, nor a machine whose
// enrollment succeeded, whatever failed after it.
func TestSCMFirstInstallRollsBackWhenEnrollmentFails(t *testing.T) {
	refused := cliutil.Errorf(cliutil.AuthRefused, "the agent could not enroll; check the dashboard connection and join token")
	unreachable := cliutil.Errorf(cliutil.Unreachable, "the agent could not enroll; check the dashboard connection and join token")
	for _, c := range []struct {
		name              string
		created, enrolled bool
		err               error
		want              bool
	}{
		{"first install, token refused", true, false, refused, true},
		{"first install, dashboard unreachable", true, false, unreachable, true},
		{"first install, the token never reached the agent", true, false, scmJoinNotSent(errors.New("the agent stopped before it could receive the join token")), true},
		{"first install, enrolled", true, true, nil, false},
		{"first install, enrolled without its runner", true, true, ErrWindowsManagedRunnersDisabled, false},
		{"first install, enrolled, the service did not start", true, true, scmEnrolledBut(nil, errors.New("the agent service stopped during startup")), false},
		{"first install, enrolled without its runner, the service did not start", true, true, scmEnrolledBut(ErrWindowsManagedRunnersDisabled, errors.New("start refused")), false},
		{"existing installation, token refused", false, false, refused, false},
	} {
		if got := scmInstallRollsBack(c.created, c.enrolled, c.err); got != c.want {
			t.Errorf("%s: rolls back = %v, want %v", c.name, got, c.want)
		}
	}

	// What the line may say about the dashboard. A refusal the dashboard
	// answered, or a token that never left this machine, leaves it as it
	// was. Anything else may follow an enrollment the dashboard accepted: a
	// request that timed out, a credential that could not be saved.
	const look = "The dashboard may have accepted this machine before the failure"
	for _, c := range []struct {
		name      string
		err       error
		untouched bool
	}{
		{"refused by the dashboard", refused, true},
		{"never sent", scmJoinNotSent(errors.New("could not transfer the join token")), true},
		{"unreachable or timed out", unreachable, false},
		{"not configured", cliutil.Errorf(cliutil.NotConfigured, "the agent could not enroll"), false},
		{"the agent refused the input", cliutil.Usagef("the agent refused the enrollment input"), false},
		{"another failure", errors.New("enrollment failed; retry with service enroll agent after checking the dashboard"), false},
	} {
		if got := scmDashboardUntouched(c.err); got != c.untouched {
			t.Errorf("%s: dashboard known untouched = %v, want %v", c.name, got, c.untouched)
		}
		for what, rollback := range map[string]error{"clean": nil, "another leftover": errors.New("left the agent home")} {
			if line := scmRolledBack(c.err, rollback).Error(); strings.Contains(line, look) == c.untouched {
				t.Errorf("%s, %s rollback: %q", c.name, what, line)
			}
		}
	}

	clean := scmRolledBack(refused, nil)
	if cliutil.Code(clean) != cliutil.AuthRefused ||
		!strings.HasSuffix(clean.Error(), "; the install was undone: the account, the service and the agent data it created are removed, and the executable stays where it was placed") {
		t.Errorf("clean rollback: exit %d: %v", cliutil.Code(clean), clean)
	}
	if strings.Contains(clean.Error(), "nothing was installed") {
		t.Errorf("a clean rollback claims more than this command knows: %q", clean)
	}
	f := newFakeSCMCleanup()
	f.hiveFrees = -1
	partial := scmRolledBack(refused, f.run())
	if cliutil.Code(partial) != cliutil.AuthRefused {
		t.Errorf("rollback with a busy profile: exit %d, want the enrollment's", cliutil.Code(partial))
	}
	// In install's own words: nothing here was "uninstalled".
	for _, want := range []string{"could not enroll", "the install was undone, except that Windows still has the new service account's profile in use",
		`C:\Users\agentsmith`, "Before installing again, restart Windows", "agentsmith service uninstall agent"} {
		if !strings.Contains(partial.Error(), want) {
			t.Errorf("rollback message %q is missing %q", partial, want)
		}
	}
	if strings.Contains(partial.Error(), "uninstalled") || strings.Contains(partial.Error(), "once more") {
		t.Errorf("rollback message %q reads like an uninstall", partial)
	}

	f = newFakeSCMCleanup()
	f.homeErr = errors.New(`left service data entry "notes.txt": unexpected file owner`)
	other := scmRolledBack(refused, f.run())
	if cliutil.Code(other) != cliutil.AuthRefused || !strings.Contains(other.Error(), "the install could not be fully undone: ") ||
		!strings.Contains(other.Error(), "notes.txt") {
		t.Errorf("rollback with another leftover: exit %d: %v", cliutil.Code(other), other)
	}

	// The removal did not start (the two privileges could not be shown
	// disabled): nothing was undone, and the line does not say it was.
	notStarted := scmRolledBack(refused, newFakePrivileges("SeBackupPrivilege").stuckToken("SeBackupPrivilege").startDisabled(scmBackupPrivileges))
	if cliutil.Code(notStarted) != cliutil.AuthRefused || strings.Contains(notStarted.Error(), "was undone") ||
		!strings.Contains(notStarted.Error(), "could not be fully undone: uninstall did not start and nothing was removed") {
		t.Errorf("rollback that did not start: exit %d: %v", cliutil.Code(notStarted), notStarted)
	}
}

// Found on a real machine: after an uninstall that kept its record (the
// profile in use), an executable placed again in a new installation directory
// made the uninstall still due refuse. That directory is not the recorded
// one. With the recorded account already gone, uninstall leaves it alone,
// says so, and finishes; it never removes what the record does not name. In
// every other case a directory that cannot be locked still stops uninstall
// before anything changes.
func TestSCMUninstallLeavesADirectoryTheRecordDoesNotName(t *testing.T) {
	const dir = `C:\Program Files\agentsmith`
	foreign := fmt.Errorf("%w: %s", errSCMDirNotRecorded, dir)
	for _, c := range []struct {
		name        string
		err         error
		accountGone bool
		want        bool
	}{
		{"another directory, the account already removed", foreign, true, true},
		{"another directory, the account still there", foreign, false, false},
		{"an upgrade is running", errors.New("an agentsmith upgrade is running; wait for it to finish"), true, false},
		{"a directory that could not be identified", fmt.Errorf("cannot identify the directory %s: %w", dir, errors.New("access is denied")), true, false},
		{"an entry neither install nor upgrade created", errors.New(`unowned installation directory entry "notes.txt"`), true, false},
		{"the recorded directory", nil, true, false},
	} {
		if got := scmForeignBinaryDir(c.err, c.accountGone); got != c.want {
			t.Errorf("%s: goes on without the directory = %v, want %v", c.name, got, c.want)
		}
	}
	if foreign.Error() != "directory no longer matches the installation record: "+dir {
		t.Errorf("the refusal while the account exists changed: %q", foreign)
	}
	note := scmForeignBinaryDirNote(dir)
	for _, want := range []string{dir, "not the directory this installation recorded", "leaves it as it is"} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q is missing %q", note, want)
		}
	}

	// With the directory left alone, the rest of the uninstall is the usual
	// one: here the run after the restart, which removes the profile and the
	// record.
	f := newFakeSCMCleanup()
	var nothing *fakeBinaryDir
	f.removeBinary = nothing.remove
	if err := f.run(); err != nil || f.calls[len(f.calls)-1] != "record" {
		t.Fatalf("uninstall beside a directory it leaves alone: %v, calls %v", err, f.calls)
	}
}

// fakeBinaryDir stands in for the held installation directory: as there, a
// nil one has nothing to remove.
type fakeBinaryDir struct{}

func (d *fakeBinaryDir) remove() error {
	if d == nil {
		return nil
	}
	return errors.New("removed a directory the record does not name")
}
