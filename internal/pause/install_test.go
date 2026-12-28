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
	for _, service := range s.file.services() {
		delete(s.files, dropInFile(service))
	}
	s.load()
	s.state = nil
}

// load has systemd read its unit files.
func (s *site) load() {
	for service := range s.units {
		s.noCond[service] = s.files[dropInFile(service)].text != dropIn || s.later == service
	}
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

func (s *site) Guard(service string) error {
	if err := s.change("Guard"); err != nil {
		return err
	}
	s.put(dropInFile(service), 0o644, 0, dropIn)
	return nil
}

func (s *site) Reload() error {
	if err := s.change("Reload"); err != nil {
		return err
	}
	s.load()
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
		"more than the rule":     {func(s *site) { s.add(rulePath, "app ALL=(ALL) ALL\n") }, true, []string{"not_installed " + rulePath}},
		"sudo does not read it":  {func(s *site) { s.deaf = true }, true, []string{"not_installed " + rulePath}},
		"no state":               {func(s *site) { s.state = nil }, true, []string{"state_failed " + stateDir}},
		"a damaged state":        {func(s *site) { s.state = []byte(`{"v":`) }, true, []string{"state_failed " + stateDir}},
		"sealed without a state": {func(s *site) { s.state, s.hold = nil, true }, true, []string{"thaw_failed " + stateDir}},
		"only a hold is left": {func(s *site) { s.bare(); s.hold = true }, true, []string{"not_installed " + dropInFile(serviceA),
			"not_installed " + dropInFile(serviceB), "not_installed " + rulePath, "not_installed " + Path, "thaw_failed " + stateDir}},
		"nobody can tell whether there is a hold": {func(s *site) { s.bare(); s.fail["Held"] = errors.New("no") }, true, []string{"not_installed " + dropInFile(serviceA),
			"not_installed " + dropInFile(serviceB), "not_installed " + rulePath, "not_installed " + Path, "state_failed " + stateDir}},
		"only a drop-in is left": {func(s *site) { s.bare(); s.put(dropInFile(serviceA), 0o644, 0, dropIn); s.load() }, true,
			[]string{"not_installed " + dropInFile(serviceB), "not_installed " + rulePath, "not_installed " + Path, "state_failed " + stateDir}},
		"only the command is left": {func(s *site) { s.bare(); s.put(Path, 0o755, 0, s.self) }, true, []string{"not_installed " + dropInFile(serviceA),
			"not_installed " + dropInFile(serviceB), "not_installed " + rulePath, "state_failed " + stateDir}},
		"only a command is left that can't be looked at": {func(s *site) { s.bare(); s.put(Path, 0o755, 0, s.self); s.broken["lstat "+Path] = errors.New("no") }, true,
			[]string{"not_installed " + dropInFile(serviceA), "not_installed " + dropInFile(serviceB), "not_installed " + rulePath, "not_installed " + Path,
				"state_failed " + stateDir, "unknown " + Path}},
		"only the rule is left": {func(s *site) { rule := s.files[rulePath]; s.bare(); s.files[rulePath] = rule }, true, []string{"not_installed " + dropInFile(serviceA),
			"not_installed " + dropInFile(serviceB), "not_installed " + rulePath, "not_installed " + Path, "state_failed " + stateDir}},
		"only the state is left": {func(s *site) { state := s.state; s.bare(); s.state = state }, true, []string{"not_installed " + dropInFile(serviceA),
			"not_installed " + dropInFile(serviceB), "not_installed " + rulePath, "not_installed " + Path}},
		"no drop-in":                     {func(s *site) { delete(s.files, dropInFile(serviceB)); s.load() }, true, []string{"not_installed " + dropInFile(serviceB)}},
		"no drop-in, but systemd has it": {func(s *site) { delete(s.files, dropInFile(serviceB)) }, true, []string{"not_installed " + dropInFile(serviceB)}},
		"another drop-in":                {func(s *site) { s.add(dropInFile(serviceB), "ExecCondition=\n"); s.load() }, true, []string{"not_installed " + dropInFile(serviceB)}},
		"systemd does not go by it":      {func(s *site) { s.later = serviceB; s.load() }, true, []string{"start_condition " + serviceB}},
		"another unit would stop one":    {func(s *site) { s.tied[serviceB] = true }, true, []string{"other_stop " + serviceB}},
		"systemd does not answer":        {func(s *site) { s.fail["Units"] = errors.New("no") }, true, []string{"unknown services and processes", "unknown systemd"}},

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
		if slices.Contains([]string{"MakeFolder", "Save", "Copy", "Guard", "Reload", "Allow", "Remove"}, call) {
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
	if got, want := s.changes(), []string{"MakeFolder", "Save", "Copy", "Guard", "Guard", "Reload", "Allow"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	if _, ok := s.files["/etc/systemd/system/"+serviceA+".d/zz-agentsmith-pause.conf"]; !ok {
		t.Error("the drop-in has another name, so one of the owner's could come after it")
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
	if got, want := s.changes(), []string{"MakeFolder", "Copy", "Guard", "Guard", "Reload", "Allow"}; !slices.Equal(got, want) {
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

// The agent gets no right to ask for a pause before systemd, after it has read
// its files again, goes by the start condition and by no link that would stop a
// runner.
func TestInstallAsksSystemd(t *testing.T) {
	for name, plant := range map[string]func(*site){
		"a later drop-in takes the condition back": func(s *site) { s.later = serviceB },
		"a link that it had not read yet":          func(s *site) { s.tied[serviceB] = true },
		"no answer":                                func(s *site) { s.fail["Units"] = errors.New(serviceB) },
	} {
		s := newSite(t)
		s.bare()
		s.hook = func(_ int, call string) {
			if call == "Reload" {
				plant(s)
			}
		}
		if found, err := install(s); err == nil || !strings.Contains(err.Error(), serviceB) || len(found) > 0 {
			t.Errorf("%s: %+v, %v", name, found, err)
		}
		if _, ok := s.files[rulePath]; ok || s.steps[len(s.steps)-1] != "Units" {
			t.Errorf("%s: the rule is there %v, last step %s", name, ok, s.steps[len(s.steps)-1])
		}
	}
}

// Only listed runners have the start condition. What else the owner has there
// stays.
func TestOnlyListedRunnersAreGuarded(t *testing.T) {
	own := "/etc/systemd/system/" + serviceB + ".d/own.conf"
	s := newSite(t)
	s.put(own, 0o644, 0, "[Service]\nNice=5\n")
	s.end(serviceB) // this runner was removed, but not its drop-ins
	delete(s.units, serviceB)
	delete(s.files, "/etc/systemd/system/"+serviceB)
	s.sysUnits = slices.DeleteFunc(s.sysUnits, func(u sysUnit) bool { return u.Name == serviceB })
	s.file.Runners = s.file.Runners[:1]
	if found, err := install(s); len(found) > 0 || err != nil {
		t.Fatalf("%+v, %v", found, err)
	}
	s.ready("with one runner less")
	if services, err := guarded(s); err != nil || !slices.Equal(services, []string{serviceA}) {
		t.Errorf("%q, %v", services, err)
	}
	if err := uninstall(s); err != nil {
		t.Fatal(err)
	}
	if services, err := guarded(s); err != nil || len(services) > 0 {
		t.Errorf("uninstalled: %q, %v", services, err)
	}
	if _, ok := s.files[own]; !ok {
		t.Error("a drop-in of the owner's is gone")
	}
}

// Without a good owner's file nothing is installed, and install says what is
// wrong with it.
func TestInstallNeedsTheOwnersFile(t *testing.T) {
	s := newSite(t)
	s.bare()
	s.fileErr = errors.New("no")
	found, err := install(s)
	if err == nil || len(found) != 1 || found[0].Code != codeOwner || found[0].What != ownerPath || len(s.changes()) > 0 {
		t.Fatalf("%+v, %v, %q", found, err, s.changes())
	}
}

// Whatever fails, install names it. To the owner that says more than what is
// missing after it.
func TestInstallSaysWhatFailed(t *testing.T) {
	for call, what := range map[string]string{"MakeFolder": stateDir, "Lock": stateDir, "Save": stateDir, "Copy": Path,
		"Guard": dropInFile(serviceA), "Reload": unitDir, "Allow": rulePath} {
		s := newSite(t)
		s.bare()
		s.fail[call] = errors.New("no")
		if found, err := install(s); err == nil || err.Error() != what+": no" && !strings.HasSuffix(err.Error(), ": "+what+": no") || len(found) > 0 {
			t.Errorf("%s: %+v, %v", call, found, err)
		}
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
// fail. After a failure it must say so and change nothing more. Each time then
// says what else must hold.
func interrupted(t *testing.T, start func() *site, do func(*site) error, then func(s *site, when string)) {
	t.Helper()
	whole := start()
	if err := do(whole); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= len(whole.steps); n++ {
		for _, how := range []string{"a crash", "a failure"} {
			s, call := start(), whole.steps[n-1]
			before := 0
			s.hook = func(step int, now string) {
				if step != n {
					return
				}
				if how == "a crash" {
					panic(crash{})
				}
				s.fail[now], before = errors.New("no"), len(s.changes())
			}
			var err error
			s.crashes(func() { err = do(s) })
			if after := s.changes(); how == "a failure" && (err == nil || len(after) > before) {
				t.Errorf("%s at %s, step %d: %v, and then %q", how, call, n, err, after[before:])
			}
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
		do := func(s *site) error { _, err := install(s); return err }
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
	services, _ := guarded(s)
	if r := check(s); r.Installed || len(r.Findings) > 0 || s.allowed() || s.state != nil || len(services) > 0 || !s.noCond[serviceA] {
		s.t.Fatalf("%s: %+v, state %q, drop-ins %q", when, r, s.state, services)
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

	interrupted(t, func() *site { return newSite(t) }, func(s *site) error { return uninstall(s) }, func(s *site, when string) {
		if s.files[rulePath].text != "" { // then all the rest must be there
			s.ready(when)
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
	if code != cliutil.OK || !strings.Contains(out, serviceA+": Restart=always KillMode=process TimeoutStopSec=300\n"+
		"    needs -.mount, -.slice, sysinit.target, system.slice\n") || !strings.Contains(out, "one moment") {
		t.Errorf("in order: %d\n%s", code, out)
	}
	out, code, err := run(fault(newSite(t)), "check", false)
	if code != cliutil.CheckFailed || !strings.Contains(out, "writable: /etc/x?[2J\n") || strings.Contains(out, "one moment") || cliutil.Reported(err) {
		t.Errorf("with a finding: %d, %v\n%q", code, err, out)
	}

	s := newSite(t)
	s.add("/etc/crontab", "0 1 * * * root /home/runner/x\n")
	if out, _, _ := run(s, "check", false); !strings.Contains(out, "needs_review: /etc/crontab, line 3\n") {
		t.Errorf("without the line that it is about:\n%s", out)
	}

	out, code, _ = run(newSite(t), "check", true)
	if want := `"installed": true,
  "findings": [],
  "services": [
    {
      "service": "` + serviceA + `",
      "restart": "always",
      "kill_mode": "process",
      "timeout_stop_seconds": 300,
      "needs": [
        "-.mount",
        "-.slice",
        "sysinit.target",
        "system.slice"
      ]
    },`; code != cliutil.OK || !strings.Contains(out, want) {
		t.Errorf("in order, as JSON: %d\n%s", code, out)
	}
	out, code, err = run(fault(newSite(t)), "check", true)
	var r report
	if json.Unmarshal([]byte(out), &r) != nil || code != cliutil.CheckFailed || !cliutil.Reported(err) || r.V != 1 || r.At.IsZero() ||
		len(r.Findings) != 1 || r.Findings[0].Code != codeWritable || r.Findings[0].What != "/etc/x\x1b[2J" {
		t.Errorf("with a finding, as JSON: %d, %v\n%s", code, err, out)
	}

	s = fault(newSite(t))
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
