//go:build unix

package pause

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// bare takes away what install puts there.
func (s *site) bare() {
	for _, name := range []string{Path, "/usr/local/libexec", rulePath, stateDir} {
		delete(s.files, name)
	}
	s.state = nil
}

// The machine as install and uninstall change it.

func (s *site) Lock() (func(), error) {
	if err := s.step("Lock"); err != nil {
		return nil, err
	}
	if _, ok := s.files[stateDir]; !ok {
		return nil, refuse(codeState).because(fs.ErrNotExist)
	}
	s.mine = true
	return func() { s.mine = false }, nil
}

func (s *site) change(call string) error {
	if !s.mine {
		s.t.Fatalf("%s without the lock", call)
	}
	return s.step(call)
}

func (s *site) MakeFolder() error {
	if err := s.step("MakeFolder"); err != nil {
		return err
	}
	if _, ok := s.files[stateDir]; !ok {
		s.dir(stateDir, 0o700, 0)
	}
	return nil
}

func (s *site) Save(data []byte) error {
	if err := s.change("Save"); err != nil {
		return err
	}
	s.state = data
	return nil
}

func (s *site) Copy() (string, error) {
	if err := s.change("Copy"); err != nil {
		return "", err
	}
	s.put(Path, 0o755, 0, s.self)
	return s.sum(Path), nil
}

func (s *site) Allow(rule string) error {
	if err := s.change("Allow"); err != nil {
		return err
	}
	s.put(rulePath, 0o440, 0, rule)
	return nil
}

func (s *site) Remove(name string) error {
	if err := s.change("Remove"); err != nil {
		return err
	}
	if name == stateDir+"/"+stateName {
		s.state = nil
	}
	delete(s.files, name)
	return nil
}

// allowed tells whether the agent can ask for a pause: sudo goes by the
// checksum of the program that is there.
func (s *site) allowed() bool {
	me, _ := s.Account("agentsmith", nil)
	_, ok := s.files[Path]
	return ok && slices.Contains(me.Rules, rule(s.sum(Path)))
}

// ready fails the test unless the pause is installed without a finding.
func (s *site) ready(when string) {
	s.t.Helper()
	s.hook = nil
	if r := check(s); !r.Installed || len(r.Findings) > 0 || !s.allowed() {
		s.t.Fatalf("%s: %+v", when, r)
	}
}

// Every fault in one part of the installation is found, by its code and thing.
func TestCheckOfTheParts(t *testing.T) {
	for name, c := range map[string]struct {
		plant     func(*site)
		installed bool
		want      []string
	}{
		"in order":               {func(*site) {}, true, nil},
		"nothing is there":       {(*site).bare, false, nil},
		"after it was taken off": {func(s *site) { s.bare(); s.dir(stateDir, 0o700, 0) }, false, nil},
		"a pause is on":          {func(s *site) { s.on(statePaused) }, true, nil},

		"no command":             {func(s *site) { delete(s.files, Path) }, true, []string{"not_installed " + rulePath, "not_installed " + Path}},
		"another program":        {func(s *site) { s.add(Path, "x") }, true, []string{"not_installed " + rulePath}},
		"a program nobody runs":  {func(s *site) { s.mode(Path, 0o644) }, true, []string{"not_installed " + Path}},
		"a program with setuid":  {func(s *site) { s.mode(Path, 0o755|fs.ModeSetuid) }, true, []string{"not_installed " + Path}},
		"no rule":                {func(s *site) { delete(s.files, rulePath) }, true, []string{"not_installed " + rulePath}},
		"a rule for another one": {func(s *site) { s.file.AgentUser = "app"; s.accounts["app"] = account{UID: appID} }, true, []string{"not_installed " + rulePath}},
		"more than the rule":     {func(s *site) { s.add(rulePath, "app ALL=(ALL) ALL\n") }, true, []string{"account_sudo agentsmith", "not_installed " + rulePath}},
		"sudo does not read it":  {func(s *site) { s.deaf = true }, true, []string{"not_installed " + rulePath}},
		"no state":               {func(s *site) { s.state = nil }, true, []string{"state_failed " + stateDir}},
		"a damaged state":        {func(s *site) { s.state = []byte(`{"v":`) }, true, []string{"state_failed " + stateDir}},
		"sealed without a state": {func(s *site) { s.state, s.hold = nil, true }, true, []string{"thaw_failed " + stateDir}},
		"only a hold is left":    {func(s *site) { s.bare(); s.hold = true }, true, []string{"not_installed " + rulePath, "not_installed " + Path, "thaw_failed " + stateDir}},
		"no start condition":     {func(s *site) { s.noCond[serviceB] = true }, true, []string{"start_condition " + serviceB}},

		"no owner's file":                       {func(s *site) { delete(s.files, ownerPath); s.fileErr = fs.ErrNotExist }, true, []string{"owner_file " + ownerPath}},
		"one that is wrong":                     {func(s *site) { s.fileErr = errors.New("no") }, true, []string{"owner_file " + ownerPath}},
		"one that is somebody else's":           {func(s *site) { s.own(ownerPath, appID); s.fileErr = errors.New("no") }, true, []string{"not_roots " + ownerPath}},
		"no owner's file, and nothing is there": {func(s *site) { s.bare(); s.fileErr = fs.ErrNotExist }, false, []string{"owner_file " + ownerPath}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSite(t)
			c.plant(s)
			r := check(s)
			var got []string
			for _, f := range r.Findings {
				got = append(got, f.Code+" "+f.What)
			}
			slices.Sort(got)
			slices.Sort(c.want)
			if r.Installed != c.installed || !slices.Equal(got, c.want) {
				t.Errorf("installed %v, %q\nwant %v, %q", r.Installed, got, c.installed, c.want)
			}
		})
	}
}

// on begins a pause and leaves it in that state.
func (s *site) on(state string) {
	s.t.Helper()
	s.locked = false
	s.want(s.ask(doPause), statePaused, "")
	switch state {
	case stateSealed:
		s.want(s.ask(doSeal), stateSealed, "")
	case stateUndoing:
		s.fail["Thaw"] = errors.New("no")
		s.want(s.ask(doThaw), stateUndoing, codeThaw)
		delete(s.fail, "Thaw")
	}
	s.locked = true
}

// changes are the steps of a run that change something.
func (s *site) changes() (steps []string) {
	for _, call := range s.steps {
		if slices.Contains([]string{"MakeFolder", "Save", "Copy", "Allow", "Remove"}, call) {
			steps = append(steps, call)
		}
	}
	return steps
}

func TestInstall(t *testing.T) {
	s := newSite(t)
	s.bare()
	if found, err := install(s); len(found) > 0 || err != nil {
		t.Fatalf("%+v, %v", found, err)
	}
	s.ready("installed")
	if got, want := s.changes(), []string{"MakeFolder", "Save", "Copy", "Allow"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}

	// Nobody knows what an earlier installation has taken, so the first requests
	// that count are those that it could not have.
	s.file.Reviewed = nil // the engine does not look at that
	s.locked = false
	s.want(s.ask(doPause), stateIdle, codeOld)
	s.pass(maxValid)
	s.want(s.ask(doPause), statePaused, "")
	s.want(s.ask(doThaw), stateIdle, "")
	s.locked = true

	// The next one replaces the command and its rule, and keeps the state.
	before := string(s.state)
	s.self, s.steps = "\x7fELF, version 2", nil
	s.file = newSite(t).file
	if found, err := install(s); len(found) > 0 || err != nil {
		t.Fatalf("%+v, %v", found, err)
	}
	s.ready("installed again")
	if s.files[Path].text != s.self || string(s.state) != before {
		t.Errorf("command %q, state %s", s.files[Path].text, s.state)
	}
	if got, want := s.changes(), []string{"MakeFolder", "Copy", "Allow"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

// What install and uninstall don't touch: a machine on which a pause is on, or
// has left something that a person has to look at.
func TestInstallAndUninstallWait(t *testing.T) {
	for name, plant := range map[string]func(*site){
		"a pause is on":               func(s *site) { s.on(statePaused) },
		"one is not undone":           func(s *site) { s.on(stateUndoing) },
		"one is sealed":               func(s *site) { s.on(stateSealed) },
		"one is sealed, but no state": func(s *site) { s.state, s.hold = nil, true },
		"the state is lost":           func(s *site) { s.state = nil },
		"the state is damaged":        func(s *site) { s.state = []byte(`{`) },
		"damaged, and no command":     func(s *site) { s.state = []byte(`{`); delete(s.files, Path) },
		"a hold, and nothing else":    func(s *site) { s.bare(); s.dir(stateDir, 0o700, 0); s.hold = true },
		"another call goes on":        func(s *site) { s.fail["Lock"] = refuse(codeBusy) },
	} {
		s := newSite(t)
		plant(s)
		files, state := maps.Clone(s.files), string(s.state)
		if found, err := install(s); err == nil || len(found) > 0 {
			t.Errorf("%s: installed: %+v, %v", name, found, err)
		}
		if err := uninstall(s); err == nil {
			t.Errorf("%s: uninstalled", name)
		}
		if !maps.Equal(files, s.files) || state != string(s.state) {
			t.Errorf("%s: something was changed", name)
		}
	}
}

// Without the start condition the agent gets no right to ask for a pause.
func TestInstallNeedsTheStartCondition(t *testing.T) {
	s := newSite(t)
	s.bare()
	s.noCond[serviceB] = true
	if found, err := install(s); err == nil || !strings.Contains(err.Error(), serviceB) || len(found) > 0 {
		t.Fatalf("%+v, %v", found, err)
	}
	if _, ok := s.files[rulePath]; ok {
		t.Fatal("the rule is there")
	}
}

// If sudo does not go by the rule, install says so.
func TestInstallLooksAtTheResult(t *testing.T) {
	s := newSite(t)
	s.bare()
	s.deaf = true
	found, err := install(s)
	if err == nil || len(found) != 1 || found[0].Code != codeInstall || found[0].What != rulePath {
		t.Fatalf("%+v, %v", found, err)
	}
}

// interrupted runs do once for each of its steps, and has it crash there, or
// fail. Each time then says what must hold.
func interrupted(t *testing.T, start func() *site, do func(*site), then func(s *site, when string)) {
	t.Helper()
	whole := start()
	do(whole)
	for n := 1; n <= len(whole.steps); n++ {
		for _, how := range []string{"a crash", "a failure"} {
			s, call := start(), whole.steps[n-1]
			s.hook = func(step int, now string) {
				if step != n {
					return
				}
				if how == "a crash" {
					panic(crash{})
				}
				s.fail[now] = errors.New("no")
			}
			s.crashes(func() { do(s) })
			s.hook, s.mine, s.locked = nil, false, true
			clear(s.fail)
			then(s, how+" at "+call)
		}
	}
}

func TestInstallCanBeInterrupted(t *testing.T) {
	bare := func() *site { s := newSite(t); s.bare(); return s }
	older := func() *site { s := newSite(t); s.self += ", newer"; return s }
	for name, start := range map[string]func() *site{"the first": bare, "a later one": older} {
		do := func(s *site) { _, _ = install(s) }
		interrupted(t, start, do, func(s *site, when string) {
			when = name + ", " + when
			if s.allowed() { // then all the rest must be there
				s.ready(when)
			}
			if found, err := install(s); len(found) > 0 || err != nil {
				t.Fatalf("%s: not installed after that: %+v, %v", when, found, err)
			}
			s.ready(when)
		})
		interrupted(t, start, do, func(s *site, when string) {
			if err := uninstall(s); err != nil {
				t.Fatalf("%s, %s: not uninstalled after that: %v", name, when, err)
			}
			s.gone(name + ", " + when)
		})
	}
}

// gone fails the test unless nothing is left that could begin a pause.
func (s *site) gone(when string) {
	s.t.Helper()
	if r := check(s); r.Installed || len(r.Findings) > 0 || s.allowed() || s.state != nil {
		s.t.Fatalf("%s: %+v, state %q", when, r, s.state)
	}
}

func TestUninstall(t *testing.T) {
	s := newSite(t)
	s.put(stateDir+"/audit.log", 0o600, 0, "a release\n")
	for range 2 {
		if err := uninstall(s); err != nil {
			t.Fatal(err)
		}
		s.gone("uninstalled")
	}
	if _, ok := s.files[stateDir+"/audit.log"]; !ok {
		t.Error("the audit file is gone")
	}
	s = newSite(t)
	s.bare()
	if err := uninstall(s); err != nil || len(s.changes()) > 0 {
		t.Errorf("nothing is there: %v, %q", err, s.changes())
	}
	// It needs no owner's file.
	s = newSite(t)
	s.fileErr = errors.New("no")
	if err := uninstall(s); err != nil {
		t.Error(err)
	}

	interrupted(t, func() *site { return newSite(t) }, func(s *site) { _ = uninstall(s) }, func(s *site, when string) {
		if _, ok := s.files[Path]; !ok && s.files[rulePath].text != "" {
			t.Fatalf("%s: the rule is there without the command", when)
		}
		if err := uninstall(s); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		s.gone(when)
	})
}

func TestSetup(t *testing.T) {
	run := func(s *site, verb string, asJSON bool) (string, int, error) {
		var out bytes.Buffer
		err := setup(s, verb, asJSON, &out)
		return out.String(), cliutil.Code(err), err
	}
	fault := func(s *site) *site { s.put("/etc/x\x1b[2J", 0o666, 0, ""); return s }

	out, code, _ := run(newSite(t), "check", false)
	if code != cliutil.OK || !strings.Contains(out, serviceA+": Restart=no KillMode=process TimeoutStopSec=300\n") || !strings.Contains(out, "one moment") {
		t.Errorf("in order: %d\n%s", code, out)
	}
	out, code, err := run(fault(newSite(t)), "check", false)
	if code != cliutil.CheckFailed || !strings.Contains(out, "writable: /etc/x?[2J\n") || strings.Contains(out, "one moment") || cliutil.Reported(err) {
		t.Errorf("with a finding: %d, %v\n%q", code, err, out)
	}

	out, code, _ = run(newSite(t), "check", true)
	if want := `"installed": true,
  "findings": [],
  "services": [
    {
      "service": "` + serviceA + `",
      "restart": "no",
      "kill_mode": "process",
      "timeout_stop_seconds": 300
    },`; code != cliutil.OK || !strings.Contains(out, want) {
		t.Errorf("in order, as JSON: %d\n%s", code, out)
	}
	out, code, err = run(fault(newSite(t)), "check", true)
	var r report
	if json.Unmarshal([]byte(out), &r) != nil || code != cliutil.CheckFailed || !cliutil.Reported(err) || r.V != 1 || r.At.IsZero() ||
		len(r.Findings) != 1 || r.Findings[0].Code != codeWritable || r.Findings[0].What != "/etc/x\x1b[2J" {
		t.Errorf("with a finding, as JSON: %d, %v\n%s", code, err, out)
	}

	s := fault(newSite(t))
	s.bare()
	if out, code, err := run(s, "install", false); code != cliutil.CheckFailed || !strings.Contains(out, "writable: ") ||
		!strings.Contains(err.Error(), "nothing was changed") || strings.Contains(out, "Installed") {
		t.Errorf("install with a finding: %d, %v\n%s", code, err, out)
	}
	s = newSite(t)
	s.fail["Copy"] = errors.New("no space")
	if out, code, err := run(s, "install", false); code != cliutil.Failure || err == nil || out != "" {
		t.Errorf("install that fails: %d, %v\n%s", code, err, out)
	}
	s = newSite(t)
	if out, code, _ := run(s, "install", false); code != cliutil.OK || !strings.HasPrefix(out, "Installed.") {
		t.Errorf("install: %d\n%s", code, out)
	}
	if out, code, _ := run(s, "uninstall", false); code != cliutil.OK || !strings.HasPrefix(out, "Uninstalled.") {
		t.Errorf("uninstall: %d\n%s", code, out)
	}
	s = newSite(t)
	s.state = nil
	if out, code, err := run(s, "uninstall", false); code != cliutil.Failure || err == nil || out != "" {
		t.Errorf("uninstall that waits: %d, %v\n%s", code, err, out)
	}
}
