package pause

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// What is in this file only looks at the machine.

// inspect compares the machine with the open pause. It returns what each
// runner does now and the first thing that is not as it should be.
func (e *engine) inspect(p *pause) ([]runnerAnswer, error) {
	held, unseen := e.sys.Held()
	e.held = held
	seen, err := e.look(p.Owner, p.Runners)
	if err != nil {
		return nil, err
	}
	should, code := runnerFrozen, codeRunnerChanged
	if held {
		should, code = runnerHeld, codeKill
	}
	wrong := seen.wrong
	if unseen != nil {
		wrong = refuse(codeState).because(unseen)
	}
	var runners []runnerAnswer
	for i, r := range p.Runners {
		does := seen.runners[i].does(r, held)
		runners = append(runners, runnerAnswer{r.ID, does})
		if wrong == nil && does != should {
			wrong = refuse(code).of(r.ID)
		}
	}
	switch now := e.now(); {
	case now == stateUndoing && p.Code != "":
		wrong = refuse(p.Code).of(p.Runner)
	case now == stateUndoing:
		wrong = refuse(codeUndoing)
	case now == statePaused && p.Boot != e.boot:
		wrong = refuse(codeBoot) // nothing is frozen any more; a thaw tidies up
	}
	return runners, wrong
}

// found is an open pause made up from what the machine shows now, to end one
// whose state is lost: the listed services, and the listener in each. Only a
// listener is ever stopped, so nothing else has to go on. With the hold there,
// a seal may have ended the runners.
func (e *engine) found(o owner, id string) (pause, error) {
	seen, err := e.look(o, nil)
	if err != nil {
		return pause{}, err
	}
	p := pause{ID: id, Boot: e.boot, Owner: o, Ended: e.held}
	for i, r := range o.Runners {
		s := seen.runners[i]
		rec := record{Service: r.Service, ID: r.ID, Cgroup: s.unit.Cgroup}
		for _, q := range s.procs {
			if isListener(q.Exe) {
				rec.Procs[2] = identity{q.PID, q.Start}
			}
		}
		p.Runners = append(p.Runners, rec)
	}
	// Without the owner's program the end says so, and goes on.
	p.GateSum, _ = e.sys.GateSum(o.Gate)
	return p, nil
}

// sight is what one look at the machine shows of one listed runner.
type sight struct {
	unit   unit
	procs  []proc // in its cgroup and in those below it
	frozen bool
}

type view struct {
	runners []sight // in the order of the owner's file
	wrong   error   // the first thing that is not as it must be, apart from what a listed runner's processes show
}

// look sees the whole machine once: the listed runners, and whether there is
// any other runner, or anything else that runs as the account of a listed one
// and could start or continue something. Once a pause is on, was has what the
// runners were at its start: a service that has ended has no cgroup and no
// process that tells its uid.
func (e *engine) look(o owner, was []record) (view, error) {
	units, err := e.sys.Units(o.services()...)
	if err != nil {
		return view{}, refuse(codeSystem).because(err)
	}
	procs, err := e.sys.Procs()
	if err != nil {
		return view{}, refuse(codeSystem).because(err)
	}
	v := view{runners: make([]sight, len(o.Runners))}
	inside, services := map[int]bool{}, map[string]bool{}
	accounts := map[string]bool{} // by name and by uid
	for i, r := range o.Runners {
		s := &v.runners[i]
		s.unit = units[r.Service]
		services[r.Service] = true
		accounts[s.unit.User] = true
		switch {
		case v.wrong != nil:
		case !s.unit.Guarded:
			v.wrong = refuse(codeCondition).of(r.ID)
		case s.unit.Tied:
			v.wrong = refuse(codeOtherStop).of(r.ID)
		}
		cgroup := s.unit.Cgroup
		if was != nil {
			cgroup = was[i].Cgroup
			accounts[was[i].UID] = true
		}
		if cgroup == "" {
			continue
		}
		if s.frozen, err = e.sys.Frozen(cgroup); err != nil {
			return view{}, refuse(codeSystem).because(err)
		}
		for _, q := range procs {
			if q.Cgroup == cgroup || strings.HasPrefix(q.Cgroup, cgroup+"/") {
				inside[q.PID] = true
				s.procs = append(s.procs, q)
				for _, uid := range q.UIDs {
					accounts[strconv.Itoa(uid)] = true
				}
			}
		}
	}
	unknown, active := false, false
	for _, q := range procs {
		if !inside[q.PID] && !q.Dead {
			unknown = unknown || isRunner(q.Exe)
			active = active || slices.ContainsFunc(q.UIDs, func(uid int) bool { return accounts[strconv.Itoa(uid)] })
		}
	}
	for name, u := range units {
		if !services[name] {
			unknown = unknown || strings.HasPrefix(name, runnerService)
			active = active || u.User != "" && accounts[u.User] && !u.ended()
		}
	}
	if unknown {
		v.wrong = refuse(codeRunnerUnknown)
	} else if active {
		v.wrong = refuse(codeAccountActive)
	}
	return v, nil
}

// runnerService begins the name of every service that the runner's own svc.sh
// installs.
const runnerService = "actions.runner."

func (u unit) ended() bool { return u.Active == "inactive" || u.Active == "failed" }

var (
	nodeRE     = regexp.MustCompile(`^(/.+)/externals(?:\.[0-9][0-9A-Za-z.]*)?/node[0-9a-z_]*/bin/node$`)
	listenerRE = regexp.MustCompile(`^(/.+)/bin(?:\.[0-9][0-9A-Za-z.]*)?/Runner\.Listener$`)
)

// isRunner tells a runner's own programs by the file they run from, also when
// an update has removed that file. A process can choose its name, not this.
func isRunner(exe string) bool {
	return isListener(exe) || path.Base(strings.TrimSuffix(exe, " (deleted)")) == "Runner.Worker"
}

func isListener(exe string) bool {
	return path.Base(strings.TrimSuffix(exe, " (deleted)")) == "Runner.Listener"
}

// idle returns the three processes of a service whose runner waits for a job:
// the launcher that systemd started, its node and the listener, each a child
// of the one before. With anything else in the service, such as a worker or an
// update, the runner is not idle.
func (s sight) idle() (procs [3]proc, no *refusal) {
	if s.unit.Active != "active" || s.unit.Sub != "running" {
		return procs, refuse(codeRunnerInactive)
	}
	for _, q := range s.procs {
		if strings.HasPrefix(path.Base(q.Exe), "Runner.Worker") {
			return procs, refuse(codeRunnerBusy)
		}
		if q.PID == s.unit.Main {
			procs[0] = q
		}
	}
	child := func(of proc) (c proc) {
		for _, q := range s.procs {
			if of.PID != 0 && q.Parent == of.PID {
				c = q
			}
		}
		return c
	}
	procs[1] = child(procs[0])
	procs[2] = child(procs[1])
	node, listener := nodeRE.FindStringSubmatch(procs[1].Exe), listenerRE.FindStringSubmatch(procs[2].Exe)
	if len(s.procs) != 3 || procs[0].Parent != 1 || path.Base(procs[0].Exe) != "bash" ||
		node == nil || listener == nil || node[1] != listener[1] {
		return procs, refuse(codeRunnerNotIdle)
	}
	return procs, nil
}

func (r record) same(procs [3]proc) bool {
	for i, q := range procs {
		if r.Procs[i] != (identity{q.PID, q.Start}) {
			return false
		}
	}
	return true
}

// does says what the runner that was recorded as r does now.
func (s sight) does(r record, held bool) string {
	procs, no := s.idle()
	listener := procs[2]
	switch {
	case no == nil && r.same(procs) && s.frozen && listener.Stopped:
		return runnerFrozen
	case held && s.unit.Active == "inactive" && !s.unit.Job && !slices.ContainsFunc(s.procs, func(q proc) bool { return !q.Dead }):
		return runnerHeld
	case s.unit.Active == "active" && !s.frozen && !slices.ContainsFunc(s.procs, func(q proc) bool { return q.Stopped }):
		return runnerRunning
	}
	return runnerOther
}

// Groups whose members can become root without a password.
var rootGroups = []string{"root", "sudo", "wheel", "admin", "docker", "podman", "containerd",
	"lxd", "incus", "incus-admin", "libvirt", "libvirtd", "disk", "shadow"}

// harmless is nil if a job of this runner can't undo a pause or change what
// root runs, as far as the groups and the sudo rights of its account go. The
// groups are those that its processes have now and those that the account has.
func (e *engine) harmless(name string, agent account, procs [3]proc) *refusal {
	var uids, gids []int
	for _, q := range procs {
		uids, gids = append(uids, q.UIDs...), append(gids, q.Groups...)
	}
	if name == "" || slices.Contains(uids, 0) {
		return refuse(codeAccountRoot)
	}
	a, err := e.sys.Account(name, gids)
	if err != nil {
		return refuse(codeSystem).because(err)
	}
	if too := a.tooMuch(agent); len(too) > 0 {
		return refuse(too[0])
	}
	if slices.ContainsFunc(uids, func(uid int) bool { return uid != a.UID }) {
		return refuse(codeRunnerChanged)
	}
	return nil
}

// tooMuch says what the account of a runner is or may do, and must not.
func (a account) tooMuch(agent account) (codes []string) {
	if a.UID == 0 {
		codes = append(codes, codeAccountRoot)
	}
	if a.UID == agent.UID {
		codes = append(codes, codeAccountAgent)
	}
	if a.Sudo {
		codes = append(codes, codeAccountSudo)
	}
	if slices.ContainsFunc(a.Groups, func(g string) bool { return slices.Contains(rootGroups, g) }) {
		codes = append(codes, codeAccountGroup)
	}
	return codes
}
