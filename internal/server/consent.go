package server

// Runner-order consent, made visible (#192, SPEC.md §3.5, §7). Consent
// stays an on-machine root command (sudo agentsmith agent provision allow);
// the dashboard only shows where it stands and the exact command, always in
// the repo form, never the owner form, with how to undo it.

import (
	"context"
	"slices"
	"sort"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/provcmd"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/version"
)

// placeholderSize marks a size the owner must choose before running the command.
const placeholderSize = "<size>"

func suggestedSize(role string) bool {
	return role == "size-s" || role == "size-m"
}

func allowSizeTemplate(repo string) string {
	cmd, err := provcmd.Allow(repo, nil)
	if err != nil {
		return ""
	}
	return cmd + " --labels " + placeholderSize
}

// placeholderAllow is the allow command when no single repo is the natural
// one: a constant, never built from reported text.
const placeholderAllow = "sudo agentsmith agent provision allow OWNER/REPO --labels " + placeholderSize

// runnerOrders is a machine's consent view. repo is the repo to name in the
// allow command ("" when there is no natural repo); role the role the
// command adds ("" for the <size> placeholder).
func runnerOrders(m store.MachineRow, f store.ProvisionFact, repo, role string) *api.RunnerOrders {
	if f.AdmissionClosed != "" {
		return &api.RunnerOrders{State: api.RunnerOrdersUnsupported, AdmissionClosed: f.AdmissionClosed, Degraded: f.Degraded, Allow: []api.RunnerOrderEntry{}}
	}
	if windowsHost(m) {
		return &api.RunnerOrders{State: api.RunnerOrdersUnsupported, Degraded: f.Degraded, Allow: []api.RunnerOrderEntry{}}
	}
	out := &api.RunnerOrders{Degraded: f.Degraded, Allow: []api.RunnerOrderEntry{}, Repo: repo}
	if !suggestedSize(role) {
		role = ""
	}
	switch {
	case m.Host.RunsAsRoot:
		out.State = api.RunnerOrdersRoot
	case !f.Advertised && version.Compare(m.Host.AgentVersion, api.Version) == version.Older:
		out.State = api.RunnerOrdersTooOld
	case !f.Advertised:
		out.State = api.RunnerOrdersOff
	case f.Roles == nil:
		out.State = api.RunnerOrdersTooOld
	default:
		out.State = api.RunnerOrdersOn
	}
	// Entries and roles are agent-reported: shown and put in a command only
	// when every one passes provcmd's checks (also applied at ingest).
	for _, e := range f.Allow {
		r := runnername.RolesFor(f.Roles, e) // the entry's own roles, ci when it names none
		deny, err := provcmd.Deny(e)
		valid := err == nil
		for _, role := range r {
			valid = valid && provcmd.ValidRole(role)
		}
		if !valid {
			out.Invalid = true
			continue
		}
		out.Allow = append(out.Allow, api.RunnerOrderEntry{Entry: e, Roles: slices.Clone(r)})
		out.DenyCommands = append(out.DenyCommands, deny)
	}
	if out.Invalid {
		out.DenyCommands = nil // a partial undo list would mislead
	}
	out.Role = role
	if repo == "" {
		if out.State != api.RunnerOrdersOn {
			out.AllowCommand = placeholderAllow
		}
		return out
	}
	var roles []string
	if role != "" {
		roles = []string{role}
	}
	if out.State == api.RunnerOrdersOn && allowEntry(f.Allow, repo) != "" {
		// Already allowed: the command keeps its roles (allow replaces them).
		roles = runnername.RolesFor(f.Roles, repo)
	}
	if len(roles) == 0 {
		out.AllowCommand = allowSizeTemplate(repo)
		out.Invalid = out.Invalid || out.AllowCommand == ""
		return out
	}
	cmd, err := provcmd.Allow(repo, roles)
	if err != nil {
		out.Invalid = true
		return out
	}
	if !slices.ContainsFunc(roles, func(role string) bool { return !suggestedSize(role) }) {
		out.AllowCommand = cmd
	}
	return out
}

// consentRepo is the repo a machine's allow command names: the watched repo
// most of its runners are registered to, else the only watched repo, else
// "" (the OWNER/REPO placeholder).
func consentRepo(runners []store.RunnerRow, machineID string, watched []string) string {
	count := map[string]int{}
	for _, r := range runners {
		sc := strings.ToLower(r.Scope)
		if r.MachineID == machineID && strings.Count(sc, "/") == 1 && store.JobWatched(watched, sc) {
			count[sc]++
		}
	}
	best := ""
	for repo, n := range count {
		if n > count[best] || (n == count[best] && repo < best) {
			best = repo
		}
	}
	if best == "" && len(watched) == 1 {
		best = strings.ToLower(watched[0])
	}
	return best
}

// consentFor lists, for one waiting group, the idle online machines that
// could host its runners but don't take runner orders for its repo and
// role yet (#192). #195's rule holds: never a machine under pressure or one
// hosting a reserved runner. A group asking for more than one label beyond
// the platform, or for a role other than an explicit size, gets none.
func consentFor(ag *api.WaitingGroup, machines []routeMachine, facts map[string]store.ProvisionFact,
	pressureOf func(routeMachine) (pressureFacts, error), roleCheck func(role, repo string) (string, error),
	inProgress map[[2]string]bool) error {
	if ag.Ask == nil || len(ag.Ask.Labels) != 1 || !suggestedSize(ag.Ask.Labels[0]) {
		return nil
	}
	// Release jobs wait for their own runner (security review, #205): no
	// suggestion when a reserved runner matches the group, here or as a
	// possible org runner, anywhere in the fleet, or when a label has a
	// release-lane word. One whose labels are not known is not said to match.
	if slices.ContainsFunc(ag.ReservedPossible, func(r api.WaitingReserved) bool { return r.Runners > r.LabelsUnknown }) || slices.ContainsFunc(ag.Matching, func(m api.WaitingMachine) bool { return m.Reserved > 0 }) {
		return nil
	}
	for _, l := range ag.Labels {
		if runnername.ReleaseLane(l) != "" {
			return nil
		}
	}
	// A runner whose labels are not known counts here for its proven ones.
	for _, m := range machines {
		for _, r := range m.runners {
			if ok, _ := routing.Match(r.labels, ag.Labels); ok && routing.Reserved(r.labels) {
				return nil
			}
		}
	}
	switch ag.Cause {
	case api.WaitingNoMatch, api.WaitingOrgOnly, api.WaitingRunnerLabels, api.WaitingBusy, api.WaitingSaturated:
	default:
		return nil
	}
	role := ag.Ask.Labels[0]
	// The server's full role checks, as a provision request would apply
	// them: the rule, no machine, repo or owner name, no reserved label.
	if msg, err := roleCheck(role, ag.Repo); err != nil {
		return err
	} else if msg != "" {
		return nil
	}
	owner := strings.ToLower(repoOwner(ag.Repo))
	matching := map[string]bool{}
	for _, mm := range ag.Matching {
		matching[mm.MachineID] = true
	}
	for _, m := range machines {
		// serving, not counted: a machine undrained locally gets no order while the
		// intent stands, so it is never suggested itself. A free runner of it that
		// fits ends the group's suggestions above, as any free runner does: the
		// cause is then idle_match (#682).
		if !m.serving() || m.drained || matching[m.row.ID] || m.row.Host.RunsAsRoot {
			continue
		}
		// An order for this repo is already on its way there: consent was
		// given, the runners are coming (Devin slot 1 on #205).
		if inProgress[[2]string{m.row.ID, strings.ToLower(ag.Repo)}] {
			continue
		}
		// Never a Windows machine: there is no command to suggest (windowsHost).
		if !slices.Contains([]string{"darwin", "linux"}, strings.ToLower(m.row.Host.OS)) {
			continue
		}
		if ag.Ask.OS != "" && !strings.EqualFold(ag.Ask.OS, runnerOSLabel(m.row.Host.OS)) {
			continue
		}
		if ag.Ask.Arch != "" && !strings.EqualFold(ag.Ask.Arch, runnerArchLabel(m.row.Host.Arch)) {
			continue
		}
		idle, managed, reserved := true, 0, false
		// Never steer an admin into merging trust between owners: skip a
		// machine with a runner of another owner's repo, an org runner (its
		// group may allow other repos) or a runner of unknown scope; a scope
		// resolved from a flattened service hint is not a known one.
		if slices.ContainsFunc(m.runners, func(r routeRunner) bool {
			ro, name, ok := strings.Cut(strings.ToLower(r.scope), "/")
			return r.hinted || !ok || name == "" || strings.Contains(name, "/") || !provcmd.ValidRepo(ro+"/"+name) || ro != owner
		}) {
			continue
		}
		for _, r := range m.runners {
			if r.busy {
				idle = false
			}
			if r.managed {
				managed++
			}
			if routing.Reserved(r.labels) {
				reserved = true
			}
		}
		if !idle || reserved || managed+1 > provMaxManaged {
			continue
		}
		p, err := pressureOf(m)
		if err != nil {
			return err
		}
		if len(p.codes) > 0 {
			continue
		}
		f := facts[m.row.ID]
		if f.AdmissionClosed != "" {
			continue
		}
		if !f.Advertised && version.Compare(m.row.Host.AgentVersion, api.Version) == version.Older {
			continue // an upgrade, not consent, comes first
		}
		c := api.WaitingConsent{MachineID: m.row.ID, Machine: m.row.DisplayName, Role: role}
		roles := []string{role}
		switch {
		case !f.Advertised:
			c.Reason = api.ConsentProvisionOff
		case f.Roles == nil:
			continue // too old for role labels
		case allowEntry(f.Allow, ag.Repo) == "":
			c.Reason = api.ConsentRepo
		case !slices.Contains(runnername.RolesFor(f.Roles, ag.Repo), role):
			c.Reason = api.ConsentRole
			roles = append(slices.Clone(runnername.RolesFor(f.Roles, ag.Repo)), role)
			if len(roles) > provcmd.MaxRoles {
				// A 9th role can't be allowed: say so, no command.
				c.Reason = api.ConsentRolesFull
				ag.Consent = append(ag.Consent, c)
				continue
			}
		default:
			continue // allowed: Run this repo on my fleet can add runners now
		}
		// Extending an allowlist must keep its current roles. Leave legacy
		// role lists to the owner so the suggestion never replaces them.
		if slices.ContainsFunc(roles, func(role string) bool { return !suggestedSize(role) }) {
			continue
		}
		c.Command, _ = provcmd.Allow(strings.ToLower(ag.Repo), roles)
		ag.Consent = append(ag.Consent, c)
	}
	sort.SliceStable(ag.Consent, func(i, j int) bool { return ag.Consent[i].Machine < ag.Consent[j].Machine })
	return nil
}

// consentInfo is what the runner-orders view of every machine reads once.
type consentInfo struct {
	facts   map[string]store.ProvisionFact
	runners []store.RunnerRow
	watched []string
}

func (s *Server) consentData(ctx context.Context) (consentInfo, error) {
	var c consentInfo
	var err error
	if c.facts, err = s.Store.ProvisionFacts(ctx); err != nil {
		return c, err
	}
	if c.runners, err = s.registeredRows(ctx); err != nil {
		return c, err
	}
	st, err := s.Store.Settings(ctx)
	if err != nil {
		return c, err
	}
	c.watched = st.WatchedRepos
	return c, nil
}

// of shares the Overview's explicit size suggestion when there is one.
// Otherwise the machine's enable command leaves the size for the owner.
func (c consentInfo) of(m store.MachineRow, w waitPicture) *api.RunnerOrders {
	sug := suggestionFor(w, m.ID)
	if sug == nil || windowsHost(m) || c.facts[m.ID].AdmissionClosed != "" {
		return runnerOrders(m, c.facts[m.ID], consentRepo(c.runners, m.ID, c.watched), "")
	}
	out := runnerOrders(m, c.facts[m.ID], sug.repo, sug.Role)
	out.Repo, out.Role = sug.repo, sug.Role
	out.AllowCommand = sug.Command
	if sug.Reason == api.ConsentRolesFull {
		out.RolesFull, out.AllowCommand = true, ""
	} else if sug.Command == "" {
		out.Invalid = true
	}
	return out
}

// suggestionFor is the waiting picture's consent suggestion for a machine.
func suggestionFor(w waitPicture, id string) *consentSuggestion {
	if s, ok := w.consent[id]; ok {
		return &s
	}
	return nil
}
