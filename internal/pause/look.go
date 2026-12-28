package pause

import (
	"errors"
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
	seen, err := e.look(p.Owner)
	if err != nil {
		return nil, err
	}
	held, err := e.sys.Held()
	if err != nil {
		return nil, refuse(codeState).because(err)
	}
	should := runnerFrozen
	if p.Boot != e.boot {
		should = runnerHeld
	}
	wrong := seen.stray
	var runners []runnerAnswer
	for i, r := range p.Runners {
		does := seen.runners[i].does(r, held)
		accepted, no := e.accepted(seen.runners[i], r)
		runners = append(runners, runnerAnswer{r.ID, does, accepted})
		if wrong == nil && does != should {
			wrong = refuse(codeRunnerChanged).of(r.ID)
		}
		if wrong == nil && no != nil {
			wrong = no.of(r.ID)
		}
		if wrong == nil {
			if err := e.sys.Condition(r.Service); err != nil {
				wrong = refuse(codeCondition).of(r.ID).because(err)
			}
		}
	}
	switch {
	case p.State == stateUndoing && p.Code != "":
		wrong = refuse(p.Code).of(p.Runner)
	case p.State == stateUndoing:
		wrong = refuse(codeUndoing)
	case p.State == statePaused && p.Boot != e.boot:
		wrong = refuse(codeBoot) // nothing is frozen any more; a thaw tidies up
	case p.State == stateSealed && !held:
		wrong = refuse(codeState)
	}
	return runners, wrong
}

// sight is what one look at the machine shows of one listed runner.
type sight struct {
	unit   unit
	procs  []proc // in its cgroup and in those below it
	frozen bool
}

type view struct {
	runners []sight // in the order of the owner's file
	stray   error   // the first thing that belongs to no listed runner and should not be there
}

// look sees the whole machine once: the listed runners, and whether there is
// any other runner, or anything else that runs as the account of a listed one
// and could start or continue something.
func (e *engine) look(o owner) (view, error) {
	units, err := e.sys.Units()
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
		if s.unit.Cgroup == "" {
			continue
		}
		if s.frozen, err = e.sys.Frozen(s.unit.Cgroup); err != nil {
			return view{}, refuse(codeSystem).because(err)
		}
		for _, q := range procs {
			if q.Cgroup == s.unit.Cgroup || strings.HasPrefix(q.Cgroup, s.unit.Cgroup+"/") {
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
		v.stray = refuse(codeRunnerUnknown)
	} else if active {
		v.stray = refuse(codeAccountActive)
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
	name := path.Base(strings.TrimSuffix(exe, " (deleted)"))
	return name == "Runner.Listener" || name == "Runner.Worker"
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
	case s.unit.ended() && len(s.procs) == 0 && held:
		return runnerHeld
	case s.unit.Active == "active" && !s.frozen && !slices.ContainsFunc(s.procs, func(q proc) bool { return q.Stopped }):
		return runnerRunning
	}
	return runnerOther
}

// accepted looks in the log of the recorded listener for a job that it has
// taken and not finished: a stopped listener may hold one of which no process
// is there yet. It says nothing if that listener is gone.
func (e *engine) accepted(s sight, r record) (string, *refusal) {
	i := slices.IndexFunc(s.procs, func(q proc) bool { return r.Procs[2] == identity{q.PID, q.Start} })
	if i < 0 {
		return "", nil
	}
	log, err := e.sys.Log(s.procs[i])
	if err != nil {
		return acceptedUnknown, refuse(codeAccepted).because(err)
	}
	switch lastEntry(log) {
	case acceptedNo:
		return acceptedNo, nil
	case acceptedYes:
		return acceptedYes, refuse(codeRunnerBusy).because(errors.New("its log shows a job"))
	}
	return acceptedUnknown, refuse(codeAccepted).because(errors.New("its log shows neither a job nor the end of one"))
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
	switch {
	case err != nil:
		return refuse(codeSystem).because(err)
	case a.UID == 0:
		return refuse(codeAccountRoot)
	case a.UID == agent.UID:
		return refuse(codeAccountAgent)
	case slices.ContainsFunc(uids, func(uid int) bool { return uid != a.UID }):
		return refuse(codeRunnerChanged)
	case a.Sudo:
		return refuse(codeAccountSudo)
	case slices.ContainsFunc(a.Groups, func(g string) bool { return slices.Contains(rootGroups, g) }):
		return refuse(codeAccountGroup)
	}
	return nil
}
