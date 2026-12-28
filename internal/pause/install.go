//go:build unix

package pause

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// This file is `agentsmith pause check`, `install` and `uninstall`, which the
// owner of a machine runs as root (SPEC.md §3.10, "Installing it").

// changer is the machine as install and uninstall change it.
type changer interface {
	ground
	MakeFolder() error             // the state folder, if there is none
	Copy() (sum string, err error) // this very program to Path
	Guard(service string) error    // the start condition, as a drop-in of that service
	Reload() error                 // systemd reads its unit files again
	Allow(rule string) error       // the sudo rule, if sudo understands it
	Remove(name string) error      // for good when it returns; no error if it is gone already
}

const rulePath = "/etc/sudoers.d/" + Name

// rule is all that the agent may do as root, as sudo lists it: run the command
// with this checksum. The two quotes allow it no arguments.
func rule(sum string) string { return "(root) NOPASSWD: sha256:" + sum + " " + Path + ` ""` }

var ruleRE = regexp.MustCompile(`^\(root\) NOPASSWD: sha256:[0-9a-f]{64} ` + regexp.QuoteMeta(Path) + ` ""$`)

// ruleFile is the file with that rule.
func ruleFile(account, sum string) string { return account + " ALL=" + rule(sum) + "\n" }

const (
	unitDir    = "/etc/systemd/system"
	dropInName = "zz-" + Name + ".conf" // the last of a service's drop-ins, as a later one could take it back

	dropIn = "# From agentsmith pause install: this runner does not start while a pause is sealed.\n" +
		"[Service]\nExecCondition=" + startCondition + "\n"
)

func dropInFile(service string) string { return unitDir + "/" + service + ".d/" + dropInName }

// guarded are the services that have our drop-in, listed or not.
func guarded(g ground) (services []string, err error) {
	names, err := g.List(unitDir)
	for _, name := range names {
		if service, ok := strings.CutSuffix(name, ".d"); ok && there(g, dropInFile(service)) {
			services = append(services, service)
		}
	}
	return services, err
}

// guard has systemd keep these services from starting while there is a hold,
// and no other.
func guard(c changer, services []string) error {
	for _, service := range services {
		if err := c.Guard(service); err != nil {
			return fmt.Errorf("%s: %w", dropInFile(service), err)
		}
	}
	old, err := guarded(c)
	for _, service := range old {
		if err == nil && !slices.Contains(services, service) {
			err = c.Remove(dropInFile(service))
		}
	}
	if err == nil {
		err = c.Reload()
	}
	if err != nil {
		return fmt.Errorf("%s: %w", unitDir, err)
	}
	return nil
}

// report is the answer of check.
type report struct {
	V         int           `json:"v"`
	At        time.Time     `json:"at"`
	Installed bool          `json:"installed"` // or a part of it
	Findings  []finding     `json:"findings"`
	Services  []serviceInfo `json:"services"`
}

// check only reads.
func check(g ground) report {
	r := report{V: 1, At: g.Now().UTC().Truncate(time.Second), Findings: []finding{}, Services: []serviceInfo{}}
	o, err := g.Owner()
	if err != nil {
		r.Installed = there(g, Path)
		r.Findings = append(r.Findings, badOwner(g, err)...)
		return r
	}
	found, services := audit(g, o)
	installed, more := parts(g, o)
	r.Installed = installed
	r.Findings = append(append(r.Findings, found...), more...)
	r.Services = append(r.Services, services...)
	return r
}

func there(g ground, name string) bool {
	_, err := g.Lstat(name)
	return !errors.Is(err, fs.ErrNotExist)
}

// badOwner says why the owner's file can't be used.
func badOwner(g ground, err error) []finding {
	a := newAuditor(g, owner{})
	if _, ok := a.roots(ownerPath); ok || len(a.found) == 0 {
		a.add(codeOwner, ownerPath, 0, "Write this file as SPEC.md §3.10 has it: "+err.Error()+".")
	}
	return a.found
}

// lastState is what the last pause has left. Its lost says what is wrong.
func lastState(g ground) *engine {
	e := &engine{sys: g, log: slog.New(slog.DiscardHandler)}
	e.load()
	return e
}

// parts judges what install puts in place. Without any of it, nothing is
// missing.
func parts(g ground, o owner) (installed bool, found []finding) {
	a := newAuditor(g, o)
	e := lastState(g)
	old, err := guarded(g)
	a.unread(unitDir, err)
	if !there(g, Path) && !there(g, rulePath) && errors.Is(e.lost, fs.ErrNotExist) && !e.held && len(old) == 0 {
		return false, a.found
	}
	again := func(what, why string) {
		a.add(codeInstall, what, 0, "Run agentsmith pause install again, as "+why+".")
	}
	n, err := g.Lstat(Path)
	sum, err2 := g.GateSum(Path)
	if err != nil || err2 != nil || n.Mode != 0o755 {
		again(Path, "the command is missing or not as it was installed")
	}
	if text, err := g.Text(rulePath); err != nil || string(text) != ruleFile(o.AgentUser, sum) {
		again(rulePath, "this does not let the agent, and nobody else, run the command that is there")
	} else if me, err := g.Account(o.AgentUser, nil); err != nil || !slices.Contains(me.Rules, rule(sum)) {
		a.add(codeInstall, rulePath, 0, "Have sudo read this folder (includedir in /etc/sudoers), as it does not go by this rule.")
	}
	if e.lost != nil {
		a.add(codeOf(e.lost), stateDir, 0, "Look at the runners and have an operator release the last pause, as its state is lost.")
	}
	bare, err := loaded(g, o, func(u unit) bool { return !u.Guarded })
	a.unread("systemd", err)
	for _, service := range o.services() {
		file := dropInFile(service)
		if text, err := g.Text(file); err != nil || string(text) != dropIn {
			again(file, "this has to keep the runner from starting while a pause is sealed")
		} else if slices.Contains(bare, service) {
			a.add(codeCondition, service, 0, "Run agentsmith pause install again and look for a drop-in that takes back "+file+", as systemd does not go by it.")
		}
	}
	return true, a.found
}

// loaded are the listed services of which bad is true as systemd works now. What
// its files say is not enough: another file may say otherwise, or it may not
// have read them.
func loaded(g ground, o owner, bad func(unit) bool) (services []string, err error) {
	units, err := g.Units(o.services()...)
	for _, name := range o.services() {
		if err == nil && bad(units[name]) {
			services = append(services, name)
		}
	}
	return services, err
}

// idle makes sure that no pause is on and that the last one has left nothing.
// It is new if there has been none here. A state that is missing while the
// command is there is lost, not new: only an operator's release ends that.
func idle(g ground) (isNew bool, err error) {
	e := lastState(g)
	switch {
	case e.held || e.st.Open != nil:
		return false, errors.New("a pause is on; it has to end first")
	case e.lost == nil:
		return false, nil
	case errors.Is(e.lost, fs.ErrNotExist) && !there(g, Path):
		return true, nil
	}
	return false, fmt.Errorf("an operator has to release the last pause first, as its state is lost: %w", e.lost)
}

// install puts the parts in place. The sudo rule comes last. Before it the
// agent can't ask for a pause, so wherever this ends early, it can be run again
// or taken back.
func install(c changer) ([]finding, error) {
	refused := errors.New("nothing was changed: every finding has to be settled first")
	o, err := c.Owner()
	if err != nil {
		return badOwner(c, err), refused
	}
	if found, _ := audit(c, o); len(found) > 0 {
		return found, refused
	}
	if err := c.MakeFolder(); err != nil {
		return nil, fmt.Errorf("%s: %w", stateDir, err)
	}
	unlock, err := c.Lock()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", stateDir, err)
	}
	defer unlock()
	isNew, err := idle(c)
	if err != nil {
		return nil, err
	}
	if isNew {
		// Nobody knows which requests an earlier installation has taken.
		data, err := json.Marshal(state{V: 1, Old: c.Now().Add(maxValid).Unix()})
		if err = errors.Join(err, c.Save(data)); err != nil {
			return nil, fmt.Errorf("%s: %w", stateDir, err)
		}
	}
	sum, err := c.Copy()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", Path, err)
	}
	if err := guard(c, o.services()); err != nil {
		return nil, err
	}
	bad, err := loaded(c, o, func(u unit) bool { return !u.Guarded || u.Tied })
	if err == nil && len(bad) > 0 {
		err = errors.New(strings.Join(bad, ", "))
	}
	if err != nil {
		return nil, fmt.Errorf("the sudo rule was not written, as systemd could start or stop a runner during a pause: %w", err)
	}
	if err := c.Allow(ruleFile(o.AgentUser, sum)); err != nil {
		return nil, fmt.Errorf("%s: %w", rulePath, err)
	}
	if _, found := parts(c, o); len(found) > 0 {
		return found, errors.New("it is installed, but can't be used like this")
	}
	return nil, nil
}

// uninstall takes everything back but the audit file. The way in goes first
// and the state last, so it can be run again wherever it ends early.
func uninstall(c changer) error {
	old, err := guarded(c)
	if err == nil && len(old) == 0 && !there(c, stateDir) && !there(c, Path) && !there(c, rulePath) {
		return nil
	}
	unlock, err := c.Lock()
	if err != nil {
		return fmt.Errorf("%s: %w", stateDir, err)
	}
	defer unlock()
	if _, err := idle(c); err != nil {
		return err
	}
	remove := func(name string) error {
		if err := c.Remove(name); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}
	if err := remove(rulePath); err != nil {
		return err
	}
	// No pause can begin any more.
	if err := guard(c, nil); err != nil {
		return err
	}
	if err := remove(Path); err != nil {
		return err
	}
	return remove(stateDir + "/" + stateName)
}

// setup does what the owner asks for.
func setup(c changer, verb string, asJSON bool, out io.Writer) error {
	var r report
	var err error
	done := ""
	switch verb {
	case "check":
		r = check(c)
		err = errors.New("no pause here before every finding is settled")
		done = "No findings. This shows one moment: check again after every change to this machine."
	case "install":
		r.Findings, err = install(c)
		done = "Installed. Run agentsmith pause check after every change to this machine."
	default:
		err = uninstall(c)
		done = "Uninstalled. What operators released is still in " + stateDir + "/audit.log."
	}
	if asJSON {
		if err := cliutil.WriteJSON(out, r); err != nil {
			return err
		}
	} else {
		r.print(out)
	}
	switch {
	case len(r.Findings) > 0:
		if err = cliutil.Wrap(cliutil.CheckFailed, err); asJSON {
			err = cliutil.MarkReported(err)
		}
		return err
	case verb != "check" && err != nil:
		return err
	case !asJSON:
		fmt.Fprintln(out, done)
	}
	return nil
}

func (r report) print(out io.Writer) {
	for _, f := range r.Findings {
		at := f.What
		if f.Line > 0 {
			at += ", line " + strconv.Itoa(f.Line)
		}
		fmt.Fprintf(out, "%s: %s\n    %s\n", f.Code, plain(at), plain(f.Fix))
	}
	for _, s := range r.Services {
		fmt.Fprintf(out, "%s: Restart=%s KillMode=%s TimeoutStopSec=%d\n    needs %s\n", plain(s.Service), plain(s.Restart), plain(s.KillMode), s.Stop,
			plain(strings.Join(s.Needs, ", ")))
	}
}

// plain keeps the name of a file from doing anything to the terminal.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}
