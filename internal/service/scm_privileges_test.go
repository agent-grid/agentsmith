package service

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// fakePrivileges is a process token: which privileges it holds, which are
// enabled, and the failures a test asks for.
type fakePrivileges struct {
	held, on   map[string]bool
	stuck      map[string]bool // set(name, false) reports success and changes nothing
	setFails   map[string]bool // set(name, true) fails
	unreadable map[string]bool
	log        []string
}

func newFakePrivileges(enabled ...string) *fakePrivileges {
	f := &fakePrivileges{held: map[string]bool{}, on: map[string]bool{}, stuck: map[string]bool{}, setFails: map[string]bool{}, unreadable: map[string]bool{}}
	for _, name := range scmBackupPrivileges {
		f.held[name] = true
	}
	for _, name := range enabled {
		f.on[name] = true
	}
	return f
}

func (f *fakePrivileges) token() scmPrivilegeToken {
	return scmPrivilegeToken{
		enabled: func(name string) (bool, error) {
			if f.unreadable[name] {
				return false, errors.New("token unavailable")
			}
			return f.on[name], nil
		},
		set: func(name string, on bool) error {
			if on && f.setFails[name] {
				return errors.New("adjust failed")
			}
			if f.held[name] && !(f.stuck[name] && !on) {
				f.on[name] = on
			}
			if on {
				f.log = append(f.log, "enable "+name)
			} else {
				f.log = append(f.log, "disable "+name)
			}
			return nil
		},
	}
}

func (f *fakePrivileges) enabledNow() []string {
	var names []string
	for _, name := range scmBackupPrivileges {
		if f.on[name] {
			names = append(names, name)
		}
	}
	return names
}

// The command can start with the backup and restore privileges already
// enabled (measured in an SSH session). Uninstall disables both in its own
// process before it opens anything, whichever was enabled, and does not
// start when it cannot show both disabled.
func TestSCMUninstallStartsWithTheBackupPrivilegesDisabled(t *testing.T) {
	for _, enabled := range [][]string{nil, {"SeBackupPrivilege"}, {"SeRestorePrivilege"}, {"SeBackupPrivilege", "SeRestorePrivilege"}} {
		f := newFakePrivileges(enabled...)
		if err := f.token().startDisabled(scmBackupPrivileges); err != nil || len(f.enabledNow()) != 0 {
			t.Errorf("started with %v enabled: %v; still enabled %v", enabled, err, f.enabledNow())
		}
	}

	for _, name := range scmBackupPrivileges {
		f := newFakePrivileges(name)
		f.stuck[name] = true
		err := f.token().startDisabled(scmBackupPrivileges)
		if err == nil || !strings.Contains(err.Error(), name+" is still enabled") || !strings.Contains(err.Error(), "did not start and nothing was removed") ||
			!strings.Contains(err.Error(), "Run as administrator") {
			t.Fatalf("%s cannot be disabled: %v", name, err)
		}
		if other := scmBackupPrivileges[0]; other != name && strings.Contains(err.Error(), other) {
			t.Errorf("the refusal names %s, which was disabled: %v", other, err)
		}

		f = newFakePrivileges()
		f.unreadable[name] = true
		if err := f.token().startDisabled(scmBackupPrivileges); err == nil || !strings.Contains(err.Error(), "the state of "+name+" could not be read") {
			t.Errorf("%s cannot be read: %v", name, err)
		}
	}
}

// The two privileges are enabled for one open and read disabled after it:
// both of them, also one that was enabled before the call, also when the
// open fails, and also when enabling stopped after the first.
func TestSCMBackupPrivilegesAreDisabledAfterTheOneOpen(t *testing.T) {
	both := slices.Clone(scmBackupPrivileges)
	for _, c := range []struct {
		name    string
		before  []string
		openErr error
	}{
		{"both disabled before", nil, nil},
		{"SeBackupPrivilege enabled before", both[:1], nil},
		{"SeRestorePrivilege enabled before", both[1:], nil},
		{"both enabled before", both, nil},
		{"the open fails", nil, errors.New("access is denied")},
	} {
		f := newFakePrivileges(c.before...)
		var during []string
		err := f.token().withEnabled(scmBackupPrivileges, func() error {
			during = f.enabledNow()
			return c.openErr
		})
		if !errors.Is(err, c.openErr) || errors.Is(err, errSCMStopUninstall) {
			t.Errorf("%s: %v, want the open's result", c.name, err)
		}
		if !slices.Equal(during, both) || len(f.enabledNow()) != 0 {
			t.Errorf("%s: enabled during the open %v, after it %v; want both, then none", c.name, during, f.enabledNow())
		}
	}

	// Enabling stops after the first: the open is not made, both are
	// disabled and read back, and the enable error is returned.
	f := newFakePrivileges()
	f.setFails["SeRestorePrivilege"] = true
	opened := false
	err := f.token().withEnabled(scmBackupPrivileges, func() error { opened = true; return nil })
	if err == nil || errors.Is(err, errSCMStopUninstall) || !strings.Contains(err.Error(), "enable SeRestorePrivilege") || opened || len(f.enabledNow()) != 0 {
		t.Errorf("partial enable: %v, opened %v, still enabled %v", err, opened, f.enabledNow())
	}
	if want := []string{"enable SeBackupPrivilege", "disable SeBackupPrivilege", "disable SeRestorePrivilege"}; !slices.Equal(f.log, want) {
		t.Errorf("partial enable: token calls %v, want %v", f.log, want)
	}

	// Either privilege still enabled, or unreadable, after the open stops
	// uninstall, on the success path, the failed-open path and the
	// partial-enable path alike.
	for _, name := range scmBackupPrivileges {
		for _, c := range []struct {
			what  string
			setup func(*fakePrivileges)
			open  error
		}{
			{"stays enabled", func(f *fakePrivileges) { f.stuck[name] = true }, nil},
			{"stays enabled after a failed open", func(f *fakePrivileges) { f.stuck[name] = true }, errors.New("access is denied")},
			{"cannot be read", func(f *fakePrivileges) { f.unreadable[name] = true }, nil},
			{"stays enabled after a partial enable", func(f *fakePrivileges) {
				f.stuck["SeBackupPrivilege"] = true
				f.setFails["SeRestorePrivilege"] = true
			}, nil},
		} {
			f := newFakePrivileges()
			c.setup(f)
			err := f.token().withEnabled(scmBackupPrivileges, func() error { return c.open })
			if !errors.Is(err, errSCMStopUninstall) || !strings.Contains(err.Error(), "could not be disabled again") {
				t.Errorf("%s %s: %v, want uninstall stopped", name, c.what, err)
			}
		}
	}

	// A token that does not hold them: nothing is enabled, the open is made
	// (and Windows refuses it), nothing is left enabled.
	f = newFakePrivileges()
	f.held = map[string]bool{}
	var during []string
	denied := errors.New("access is denied")
	if err := f.token().withEnabled(scmBackupPrivileges, func() error { during = f.enabledNow(); return denied }); !errors.Is(err, denied) || len(during) != 0 {
		t.Errorf("privileges not held: %v, enabled during the open %v", err, during)
	}
}

// stuckToken is the token of f in which name cannot be disabled.
func (f *fakePrivileges) stuckToken(name string) scmPrivilegeToken {
	f.stuck[name] = true
	return f.token()
}
