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
	waited    time.Duration
	hiveFrees time.Duration
	fileFrees time.Duration
	homeErr   error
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
	f.scmCleanup = scmCleanup{
		removeRights: step("rights", nil), removeAccount: step("account", nil),
		removeHome: step("home", &f.homeErr), removeBinary: step("binary", nil), finish: step("record", nil),
		removeProfile: func() error {
			f.calls = append(f.calls, "profile")
			if f.waited < f.fileFrees {
				return errFakeInUse
			}
			return nil
		},
		profileLoaded: func() (bool, error) { return f.hiveFrees < 0 || f.waited < f.hiveFrees, nil },
		profileBusy:   func(err error) bool { return errors.Is(err, errFakeInUse) },
		profile:       `C:\Users\agentsmith`,
		now:           func() time.Time { return time.Unix(0, 0).Add(f.waited) },
		wait:          func(d time.Duration) { f.waited += d },
	}
	return f
}

// #365, cause 2: Windows keeps the removed account's registry hive loaded.
// Uninstall waits for it within the bound, never touches a loaded profile,
// finishes everything else, and says once what is left. The run after a
// restart removes the profile and the record and exits 0.
func TestSCMUninstallWithABusyProfileLeavesOnlyTheProfile(t *testing.T) {
	f := newFakeSCMCleanup()
	f.hiveFrees = -1
	err := f.run()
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

	// After the restart the hive is not loaded.
	f.hiveFrees, f.calls, f.waited = 0, nil, 0
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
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
	if want := []string{"rights", "account", "profile", "home", "binary", "record"}; !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	if f.waited < f.hiveFrees || f.waited >= scmProfileWindow {
		t.Fatalf("waited %v for a hive that unloads after %v", f.waited, f.hiveFrees)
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

	f = newFakeSCMCleanup()
	f.hiveFrees, f.fileFrees = 20*time.Second, time.Hour
	err := f.run()
	if cliutil.Code(err) != scmProfileBusyExit || f.waited != scmProfileWindow || slices.Contains(f.calls, "record") {
		t.Fatalf("a file that stays open: exit %d after %v, calls %v: %v", cliutil.Code(err), f.waited, f.calls, err)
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
	if cliutil.Code(err) != cliutil.Failure {
		t.Fatalf("two leftovers: exit %d: %v", cliutil.Code(err), err)
	}
	for _, want := range []string{"notes.txt", "profile in use", "restart of Windows"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q is missing %q", err, want)
		}
	}
}

// A hive state that cannot be read does not block the uninstall: the removal
// is tried and reports what it finds.
func TestSCMUninstallUnreadableHiveStateTriesTheRemoval(t *testing.T) {
	f := newFakeSCMCleanup()
	f.profileLoaded = func() (bool, error) { return false, errors.New("registry unavailable") }
	if err := f.run(); err != nil || !slices.Contains(f.calls, "profile") || f.waited != 0 {
		t.Fatalf("unreadable hive state: %v, calls %v, waited %v", err, f.calls, f.waited)
	}
}

// #366: a first install whose enrollment fails is undone, and keeps the
// enrollment's exit code. An installation that was there before the run, an
// install without enrollment, and a machine that enrolled without its runner
// are not.
func TestSCMFirstInstallRollsBackWhenEnrollmentFails(t *testing.T) {
	refused := cliutil.Errorf(cliutil.AuthRefused, "the agent could not enroll; check the dashboard connection and join token")
	for _, c := range []struct {
		name    string
		created bool
		err     error
		want    bool
	}{
		{"first install, token refused", true, refused, true},
		{"first install, dashboard unreachable", true, cliutil.Errorf(cliutil.Unreachable, "unreachable"), true},
		{"first install, enrolled", true, nil, false},
		{"first install, enrolled without its runner", true, ErrWindowsManagedRunnersDisabled, false},
		{"existing installation, token refused", false, refused, false},
	} {
		if got := scmInstallRollsBack(c.created, c.err); got != c.want {
			t.Errorf("%s: rolls back = %v, want %v", c.name, got, c.want)
		}
	}

	clean := scmRolledBack(refused, nil)
	if cliutil.Code(clean) != cliutil.AuthRefused || !strings.HasSuffix(clean.Error(), "; nothing was installed") {
		t.Errorf("clean rollback: exit %d: %v", cliutil.Code(clean), clean)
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
	if cliutil.Code(other) != cliutil.AuthRefused || !strings.Contains(other.Error(), "the install was undone, except: ") ||
		!strings.Contains(other.Error(), "notes.txt") {
		t.Errorf("rollback with another leftover: exit %d: %v", cliutil.Code(other), other)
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
