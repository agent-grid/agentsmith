package server

// "Run this repo on my fleet", server side (SPEC.md §3.5): eligibility, the
// one-token request, minting one registration token per machine, delivery
// in the heartbeat response and order status.
//
// Registration tokens live only in provState.tokens, keyed by order id. They
// are never written to the database, a log, a response other than the one
// heartbeat reply to that machine, or a URL. The pasted GitHub token is used
// for the calls of one request and dropped when they return.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/provcmd"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/version"
)

// Limits (SPEC.md §3.5 "Limits").
const (
	provMaxPerOrder      = 8
	provMaxManaged       = 16
	provMaxMachines      = 50
	provOrderTTL         = time.Hour
	provRequestShownFor  = 7 * 24 * time.Hour
	provRepoPerHour      = 10
	provDashboardPerHour = 30
)

type provState struct {
	mu     sync.Mutex
	tokens map[string]string // order id → registration (or removal) token

	// beforeCreate, when set, runs just before the request is stored.
	// Tests use it to open a competing request at the last step.
	beforeCreate func()

	// Request timestamps for the rate limits.
	byRepo map[string][]time.Time
	all    []time.Time
}

func (s *Server) initProvision() {
	s.prov = &provState{tokens: map[string]string{}, byRepo: map[string][]time.Time{}}
	s.mux.HandleFunc("GET /api/ui/repos/{owner}/{repo}/runners", s.requireSession(s.handleRepoRunners))
	s.mux.HandleFunc("POST /api/ui/repos/{owner}/{repo}/provision", s.requireSession(s.handleProvisionCreate))
	s.mux.HandleFunc("GET /api/ui/provision-requests/{id}", s.requireSession(s.handleProvisionGet))
	s.mux.HandleFunc("DELETE /api/ui/provision-requests/{id}", s.requireSession(s.handleProvisionDelete))
	s.initProvisionSetup()
}

// startProvision ends the orders whose tokens died with the previous
// process, then expires orders once a minute.
func (s *Server) startProvision(ctx context.Context) {
	if _, err := s.Store.ExpireProvisionOrders(ctx, s.Now(), true); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not expire provision orders from before the restart")
	}
	s.goBackground(func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.expireProvision(ctx)
			}
		}
	})
}

func (s *Server) expireProvision(ctx context.Context) {
	ids, err := s.Store.ExpireProvisionOrders(ctx, s.Now(), false)
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("could not expire provision orders")
		}
		return
	}
	s.prov.drop(ids...)
}

func (p *provState) put(id, token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokens[id] = token
}

func (p *provState) token(id string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tokens[id]
	return t, ok
}

func (p *provState) drop(ids ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range ids {
		delete(p.tokens, id)
	}
}

// admit applies the per-repo and per-dashboard hourly limits. It returns
// the wait when a limit is reached, and records the request otherwise.
func (p *provState) admit(repo string, now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	cut := now.Add(-time.Hour)
	keep := func(ts []time.Time) []time.Time {
		out := ts[:0]
		for _, t := range ts {
			if t.After(cut) {
				out = append(out, t)
			}
		}
		return out
	}
	p.all = keep(p.all)
	p.byRepo[repo] = keep(p.byRepo[repo])
	wait := func(ts []time.Time, limit int) time.Duration {
		if len(ts) < limit {
			return 0
		}
		return ts[len(ts)-limit].Sub(cut)
	}
	if w := max(wait(p.all, provDashboardPerHour), wait(p.byRepo[repo], provRepoPerHour)); w > 0 {
		return w
	}
	p.all = append(p.all, now)
	p.byRepo[repo] = append(p.byRepo[repo], now)
	return 0
}

var errProvisionClient = errors.New("could not set up the GitHub client for this request")

var orderIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

func newOrderID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// pathRepo is the {owner}/{repo} of the path, lower case, or "".
func pathRepo(r *http.Request) string {
	repo := strings.ToLower(r.PathValue("owner") + "/" + r.PathValue("repo"))
	if !validRepo(repo) {
		return ""
	}
	return repo
}

func repoOwner(repo string) string {
	owner, _, _ := strings.Cut(repo, "/")
	return owner
}

// allowEntry is the allowlist entry that names repo (as its owner or the
// exact repo, case-insensitive), or "".
func allowEntry(allow []string, repo string) string {
	for _, e := range allow {
		if strings.EqualFold(e, repo) {
			return e
		}
	}
	for _, e := range allow {
		if !strings.Contains(e, "/") && strings.EqualFold(e, repoOwner(repo)) {
			return e
		}
	}
	return ""
}

// Eligibility reasons (api.ProvisionMachine.Reason), in check order.
const (
	reasonOffline    = "offline"
	reasonWindows    = "windows_unsupported"
	reasonTooOld     = "agent_too_old"
	reasonProvOff    = "provision_off"
	reasonNotAllowed = "repo_not_allowed"
	reasonRoot       = "root"
	reasonDraining   = "draining"
	reasonOS         = "os"
	reasonLimit      = "runner_limit"
	reasonInProgress = "in_progress"
	trustSameOwner   = "same_owner"
	trustOtherOwner  = "other_owner"
	rootFixCommand   = "sudo agentsmith service install agent --user USER"
)

// windowsUnsupported is the fleet list's sentence for a Windows machine and
// the refusal of an order for one: a constant, never agent text.
const windowsUnsupported = "Runners on Windows aren't available yet"

// windowsHost reports a Windows machine. It is watch-only until managed
// runners exist there (SPEC.md §3.6, #227): no runner orders, no consent
// suggestion and no on-machine command, whatever its agent advertises.
func windowsHost(m store.MachineRow) bool { return strings.EqualFold(m.Host.OS, "windows") }

// provMachine is one machine's eligibility plus what submit needs.
type provMachine struct {
	api.ProvisionMachine
	allow string              // the allowlist entry that admits the repo
	roles map[string][]string // the role labels it accepts, per allow entry
	row   store.MachineRow
}

// roleAllowCommand is the consent command that adds role to repo's roles
// (SPEC.md §3.5), in the repo form, built by provcmd from validated parts
// only: have comes from the agent's heartbeat.
func roleAllowCommand(repo string, have []string, role string) (string, error) {
	return provcmd.Allow(repo, append(slices.Clone(have), role))
}

// roleNotAllowed is the 409 for a role a chosen machine doesn't accept. The
// roles it names come from the agent: listed, and put in a command, only
// when every one is valid.
func roleNotAllowed(machine, repo string, have []string, role string) error {
	if len(have) >= provcmd.MaxRoles {
		return provErr(http.StatusConflict, "role_not_allowed",
			"%s doesn't accept the role %s for %s, and it already has the maximum of %d roles for this repo: remove one on the machine first.",
			machine, role, repo, provcmd.MaxRoles)
	}
	cmd, err := roleAllowCommand(repo, have, role)
	if err != nil {
		return provErr(http.StatusConflict, "role_not_allowed",
			"%s doesn't accept the role %s for %s, and the %s, so no command is shown.", machine, role, repo, provcmd.InvalidEntry)
	}
	if !suggestedSize(role) || slices.ContainsFunc(have, func(existing string) bool { return !suggestedSize(existing) }) {
		return provErr(http.StatusConflict, "role_not_allowed",
			"%s doesn't accept the role %s for %s. Choose an allowed role or update the allowlist on the machine and keep all existing roles.",
			machine, role, repo)
	}
	return provErr(http.StatusConflict, "role_not_allowed",
		"%s accepts only the role %s for %s. To allow %s, run this on the machine: %s", machine, strings.Join(have, ", "), repo, role, cmd)
}

// eligibility computes every machine's line for repo (SPEC.md §3.5
// "Eligibility" and step 2's trust rule), eligible ones first.
func (s *Server) eligibility(ctx context.Context, repo string) ([]provMachine, error) {
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return nil, err
	}
	facts, err := s.Store.ProvisionFacts(ctx)
	if err != nil {
		return nil, err
	}
	runners, err := s.registeredRows(ctx)
	if err != nil {
		return nil, err
	}
	open, err := s.Store.OpenOrders(ctx)
	if err != nil {
		return nil, err
	}
	busy := map[string]bool{}
	for _, o := range open {
		busy[o.MachineID] = true
	}
	byMachine := map[string][]store.RunnerRow{}
	for _, r := range runners {
		byMachine[r.MachineID] = append(byMachine[r.MachineID], r)
	}
	now := s.Now()
	out := make([]provMachine, 0, len(machines))
	for _, m := range machines {
		f := facts[m.ID]
		pm := provMachine{row: m, ProvisionMachine: api.ProvisionMachine{
			ID: m.ID, Name: m.DisplayName, OS: m.Host.OS, Arch: m.Host.Arch, OtherRepos: []string{},
		}}
		others := map[string]bool{}
		for _, r := range byMachine[m.ID] {
			if r.Managed {
				pm.ManagedRunners++
			}
			if r.Scope != "" && !strings.EqualFold(r.Scope, repo) {
				others[strings.ToLower(r.Scope)] = true
			}
		}
		for sc := range others {
			pm.OtherRepos = append(pm.OtherRepos, sc)
		}
		sort.Strings(pm.OtherRepos)
		for _, sc := range pm.OtherRepos {
			if !strings.EqualFold(repoOwner(sc), repoOwner(repo)) {
				pm.TrustWarning = trustOtherOwner
				break
			}
			pm.TrustWarning = trustSameOwner
		}
		allowFix := allowSizeTemplate(repo)
		switch {
		case !m.Current(now):
			pm.Reason, pm.OfflineSince = reasonOffline, m.LastSeenAt
		case f.AdmissionClosed != "":
			pm.Reason = f.AdmissionClosed
		case windowsHost(m):
			pm.Reason = reasonWindows // no fix: nothing to run on the machine yet
		case !f.Advertised && m.Host.RunsAsRoot:
			// A root agent takes no orders and so advertises none: the
			// allowlist would not help, running as a user would.
			pm.Reason, pm.Fix = reasonRoot, rootFixCommand
		case !f.Advertised && version.Compare(m.Host.AgentVersion, api.Version) == version.Older:
			pm.Reason, pm.Fix = reasonTooOld, upgradeCommandFor(s.Cfg.PublicURL, m.Host.OS)
		case !f.Advertised:
			pm.Reason, pm.Fix = reasonProvOff, allowFix
		case f.Roles == nil:
			// An agent from before role labels refuses every order that
			// carries one: it needs an upgrade first.
			pm.Reason, pm.Fix = reasonTooOld, upgradeCommandFor(s.Cfg.PublicURL, m.Host.OS)
		case allowEntry(f.Allow, repo) == "":
			pm.Reason, pm.Fix = reasonNotAllowed, allowFix
		case m.Host.RunsAsRoot:
			pm.Reason, pm.Fix = reasonRoot, rootFixCommand
		case f.Draining:
			pm.Reason = reasonDraining
		case !slices.Contains([]string{"darwin", "linux", "windows"}, strings.ToLower(m.Host.OS)):
			pm.Reason = reasonOS
		case pm.ManagedRunners+1 > provMaxManaged:
			pm.Reason = reasonLimit
		case busy[m.ID]:
			pm.Reason = reasonInProgress
		default:
			pm.Eligible = true
			pm.allow = allowEntry(f.Allow, repo)
			pm.roles = f.Roles
		}
		pm.Default = pm.Eligible && pm.TrustWarning != trustOtherOwner
		out = append(out, pm)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Eligible && !out[j].Eligible })
	return out, nil
}

// credential is "provision" when a provision token is remembered.
func (s *Server) provisionCredential(ctx context.Context) (string, string, error) {
	tok, found, err := s.Store.GetSecret(ctx, store.SecretGitHubProvisionToken)
	if err != nil || !found || tok == "" {
		return "none", "", err
	}
	return "provision", tok, nil
}

// handleRepoRunners: GET /api/ui/repos/{owner}/{repo}/runners.
func (s *Server) handleRepoRunners(w http.ResponseWriter, r *http.Request) {
	repo := pathRepo(r)
	if repo == "" {
		notFound(w)
		return
	}
	ctx := r.Context()
	s.expireProvision(ctx)
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	elig, err := s.eligibility(ctx, repo)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := api.RepoRunners{Repo: repo, Watched: store.JobWatched(settings.WatchedRepos, repo),
		Runners: []api.RepoRunner{}, Machines: []api.ProvisionMachine{}, Requests: []api.ProvisionRequestState{}}
	names := map[string]string{}
	for _, m := range elig {
		out.Machines = append(out.Machines, m.ProvisionMachine)
		names[m.ID] = m.Name
	}
	if out.Runners, err = s.repoRunners(ctx, repo, names); err != nil {
		s.internalError(w, r, err)
		return
	}
	if out.LastFleetJobAt, err = s.Store.LastFleetJobAt(ctx, repo); err != nil {
		s.internalError(w, r, err)
		return
	}
	if out.Credential, _, err = s.provisionCredential(ctx); err != nil {
		s.internalError(w, r, err)
		return
	}
	reqs, err := s.Store.RecentProvisionRequests(ctx, repo, s.Now().Add(-provRequestShownFor))
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	for _, rq := range reqs {
		st, err := s.provisionView(ctx, rq)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		out.Requests = append(out.Requests, st)
	}
	writeJSON(w, http.StatusOK, out)
}

// repoRunners merges runner snapshots scoped to repo with GitHub's runner
// list for it (a GitHub runner with the name of a snapshot runner is that
// runner).
func (s *Server) repoRunners(ctx context.Context, repo string, machineNames map[string]string) ([]api.RepoRunner, error) {
	snap, err := s.registeredRows(ctx)
	if err != nil {
		return nil, err
	}
	gh, err := s.Store.GitHubRunners(ctx, repo)
	if err != nil {
		return nil, err
	}
	ghByName := map[string]store.GitHubRunnerRow{}
	for _, g := range gh {
		ghByName[strings.ToLower(g.Name)] = g
	}
	out := []api.RepoRunner{}
	seen := map[string]bool{}
	for _, r := range snap {
		if !strings.EqualFold(r.Scope, repo) {
			continue
		}
		name, ok := machineNames[r.MachineID]
		if !ok {
			continue
		}
		rr := api.RepoRunner{MachineID: r.MachineID, Machine: name, Name: r.Name, Managed: r.Managed, Busy: r.Busy,
			Labels: nonNil(r.Labels), Status: "offline"}
		if r.Listener {
			rr.Status = "online"
		}
		if g, ok := ghByName[strings.ToLower(r.Name)]; ok {
			rr.Status, rr.Busy = g.Status, g.Busy
			if len(g.Labels) > 0 {
				rr.Labels = g.Labels
			}
		}
		if r.Stopped && rr.Status == "offline" {
			rr.Status = "stopped"
		}
		seen[strings.ToLower(r.Name)] = true
		out = append(out, rr)
	}
	for _, g := range gh {
		if seen[strings.ToLower(g.Name)] {
			continue
		}
		out = append(out, api.RepoRunner{Name: g.Name, Status: g.Status, Busy: g.Busy, Labels: nonNil(g.Labels)})
	}
	return out, nil
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// provError answers a request with one line, the SPEC's failure wording.
type provError struct {
	status     int
	code       string
	msg        string
	retryAfter time.Duration
}

func (e *provError) Error() string { return e.msg }

func provErr(status int, code, format string, a ...any) *provError {
	return &provError{status: status, code: code, msg: fmt.Sprintf(format, a...)}
}

// handleProvisionCreate: POST /api/ui/repos/{owner}/{repo}/provision.
func (s *Server) handleProvisionCreate(w http.ResponseWriter, r *http.Request) {
	repo := pathRepo(r)
	if repo == "" {
		notFound(w)
		return
	}
	var req api.ProvisionRequest
	if !readObject(w, r, &req, maxJSONBody) {
		return
	}
	if req.Remember && !s.checkPassword(w, r, nil, func() string { return req.Password }, "provision remember") {
		return
	}
	st, err := s.createProvision(r.Context(), repo, req, clientIP(r))
	var pe *provError
	switch {
	case errors.As(err, &pe):
		if pe.retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(pe.retryAfter.Seconds())+1))
		}
		writeError(w, pe.status, pe.code, pe.msg)
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusAccepted, st)
}

// createProvision runs submit (SPEC.md §3.5 step 4): checks, the live repo
// read, one mint per machine, then the stored request and tokens in memory.
// Any failure stops the whole request and drops what was minted.
func (s *Server) createProvision(ctx context.Context, repo string, req api.ProvisionRequest, ip string) (api.ProvisionRequestState, error) {
	var zero api.ProvisionRequestState
	if s.Cfg.Demo {
		return zero, provErr(http.StatusForbidden, "forbidden", "Adding runners is disabled in demo mode.")
	}
	if s.Cfg.transportRefused() {
		return zero, provErr(http.StatusConflict, "plain_http",
			"Agents reach this dashboard over plain HTTP that was not allowed, so it never sends runner orders. Serve HTTPS, or allow plain HTTP over an encrypted overlay.")
	}
	if n := len(req.Machines); n == 0 || n > provMaxMachines {
		return zero, provErr(http.StatusBadRequest, "bad_request", "Choose between 1 and %d machines.", provMaxMachines)
	}
	if len(req.Token) > 512 {
		return zero, provErr(http.StatusBadRequest, "bad_request", "That token is too long.")
	}
	token := strings.TrimSpace(req.Token)
	req.Token = ""
	if req.Remember && token == "" {
		return zero, provErr(http.StatusBadRequest, "bad_request", "Paste a token to remember.")
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return zero, err
	}
	if !store.JobWatched(settings.WatchedRepos, repo) {
		return zero, provErr(http.StatusConflict, "not_watched", "%s is not on the watch list yet: add it first.", repo)
	}
	// Exactly one role (SPEC.md §3.2): ci unless the request names another.
	if req.Label == "" {
		req.Label = runnername.DefaultRole
	}
	if err := s.checkExtraLabel(ctx, req.Label, repo, settings.WatchedRepos); err != nil {
		return zero, err
	}
	elig, err := s.eligibility(ctx, repo)
	if err != nil {
		return zero, err
	}
	byID := map[string]provMachine{}
	for _, m := range elig {
		byID[m.ID] = m
	}
	chosen := make([]provMachine, 0, len(req.Machines))
	counts := map[string]int{}
	ack := map[string]bool{}
	for _, c := range req.Machines {
		m, ok := byID[c.MachineID]
		if !ok {
			return zero, provErr(http.StatusBadRequest, "bad_request", "Unknown machine.")
		}
		if _, dup := counts[c.MachineID]; dup {
			return zero, provErr(http.StatusBadRequest, "bad_request", "Each machine can be chosen once.")
		}
		if c.Count < 1 || c.Count > provMaxPerOrder {
			return zero, provErr(http.StatusBadRequest, "bad_request", "Choose 1 to %d runners per machine.", provMaxPerOrder)
		}
		if m.Reason != "" && api.ValidAdmissionClosed(m.Reason) {
			return zero, provErr(http.StatusConflict, "ineligible", "%s can't take runners: %s.", m.Name, admissionWords(m.Reason))
		}
		if windowsHost(m.row) {
			return zero, provErr(http.StatusConflict, "ineligible", "%s can't take runners: %s.", m.Name, windowsUnsupported)
		}
		if !m.Eligible {
			return zero, provErr(http.StatusConflict, "ineligible", "%s can't take runners now (%s).", m.Name, m.Reason)
		}
		if m.ManagedRunners+c.Count > provMaxManaged {
			return zero, provErr(http.StatusConflict, "ineligible", "%s would pass the %d-runner limit.", m.Name, provMaxManaged)
		}
		if !slices.Contains(runnername.RolesFor(m.roles, repo), req.Label) {
			return zero, roleNotAllowed(m.Name, repo, runnername.RolesFor(m.roles, repo), req.Label)
		}
		if m.TrustWarning == trustOtherOwner && !c.AckTrust {
			return zero, provErr(http.StatusConflict, "trust_ack",
				"%s runs jobs for another owner: acknowledge that jobs from either can reach the other's runners and secrets.", m.Name)
		}
		counts[c.MachineID], ack[c.MachineID] = c.Count, c.AckTrust
		chosen = append(chosen, m)
	}
	// Release-lane jobs that could land on the new runners need an explicit
	// acknowledgement (SPEC.md §3.5): the role label doesn't keep them off.
	if !req.AckReleaseJobs {
		jm, err := s.jobMatches(ctx, repo, req.Label, platformsOf(chosen))
		if err != nil {
			return zero, err
		}
		if jm.ReleaseLane {
			var names []string
			for _, m := range jm.Items {
				if m.ReleaseWord != "" {
					names = append(names, m.Workflow+" / "+m.Job)
				}
			}
			return zero, provErr(http.StatusConflict, "release_jobs",
				"These release-lane jobs of %s could run on the new runners: %s. Their runs-on labels are all among the runners' labels; the role label doesn't keep them off. Change those workflows first, or acknowledge to continue.",
				repo, strings.Join(names, ", "))
		}
	}
	open, err := s.Store.OpenOrders(ctx)
	if err != nil {
		return zero, err
	}
	for _, o := range open {
		if o.Repo == repo {
			return zero, provErr(http.StatusConflict, "request_open", "A request for %s is still open (%s).", repo, o.RequestID)
		}
	}
	if wait := s.prov.admit(repo, s.Now()); wait > 0 {
		e := provErr(http.StatusTooManyRequests, "rate_limited", "Too many requests in the last hour; try again later.")
		e.retryAfter = wait
		return zero, e
	}
	if token == "" {
		_, remembered, err := s.provisionCredential(ctx)
		if err != nil {
			return zero, err
		}
		if remembered == "" {
			return zero, provErr(http.StatusBadRequest, "token_required", "Paste a GitHub token for %s.", repo)
		}
		token = remembered
	}
	tokens, expires, ghNames, err := s.provisionMint(ctx, token, repo, len(chosen))
	if err != nil {
		return zero, err
	}
	indexes, err := s.assignRunnerIndexes(ctx, repo, chosen, counts, ghNames)
	if err != nil {
		return zero, err
	}
	now := s.Now()
	reqID, err := newOrderID()
	if err != nil {
		return zero, err
	}
	// Capability runners (SPEC.md §3.2): GitHub's default labels plus
	// exactly one role, checked above; never a machine or repo name.
	labels := []string{req.Label}
	row := store.ProvisionRequestRow{ID: reqID, Repo: repo, CreatedAt: now, CreatedBy: store.ActorDashboard, Labels: labels}
	allow, acks := map[string]string{}, map[string]bool{}
	for i, m := range chosen {
		id, err := newOrderID()
		if err != nil {
			return zero, err
		}
		exp := now.Add(provOrderTTL)
		if expires[i].Before(exp) {
			exp = expires[i]
		}
		row.Orders = append(row.Orders, store.ProvisionOrderRow{ID: id, MachineID: m.ID, Kind: api.ProvisionAdd,
			Count: counts[m.ID], Labels: labels, RunnerIndexes: indexes[m.ID], ExpiresAt: exp})
		allow[id], acks[id] = m.allow, ack[m.ID]
	}
	if s.prov.beforeCreate != nil {
		s.prov.beforeCreate()
	}
	err = s.Store.CreateProvisionRequest(ctx, store.ProvisionCreate{Request: row, Allow: allow, Ack: acks, Actor: store.ActorDashboard, IP: ip})
	if errors.Is(err, store.ErrProvisionOpen) {
		return zero, provErr(http.StatusConflict, "request_open", "A request for %s or one of these machines is still open.", repo)
	}
	if err != nil {
		return zero, err
	}
	for i, o := range row.Orders {
		s.prov.put(o.ID, tokens[i])
	}
	// Remembered only once the request exists, so a request refused at the
	// last step (another one opened first) stores nothing.
	if req.Remember {
		if err := s.Store.PutSecret(ctx, store.SecretGitHubProvisionToken, token); err != nil {
			return zero, err
		}
	}
	token = ""
	// The live checks at mint just passed: the exposure watch starts from a
	// known-safe reading.
	if err := s.saveExposure(ctx, repo, api.ExposureSafe, now); err != nil {
		return zero, err
	}
	s.Log.Info("provision request created", "request_id", reqID, "repo", repo, "machines", len(row.Orders))
	stored, err := s.Store.GetProvisionRequest(ctx, reqID)
	if err != nil {
		return zero, err
	}
	return s.provisionView(ctx, stored)
}

// provisionMint reads the repo live with token, refuses public repos and
// private ones that run fork-PR workflows, lists the repo's runners (for
// the names already taken), then mints n registration tokens. The token is
// used only for these calls.
func (s *Server) provisionMint(ctx context.Context, token, repo string, n int) ([]string, []time.Time, []string, error) {
	client, err := github.New(s.jobs.githubBase, token, api.Version)
	if err != nil {
		// A fixed error: nothing from the setup (which saw the token)
		// reaches a log or a response.
		return nil, nil, nil, errProvisionClient
	}
	// The request's own budget, never the poller's.
	s.configureGitHubBudget(client, budgetKey(token), nil, 0, nil)
	info, err := client.Repo(ctx, repo)
	if err != nil {
		return nil, nil, nil, provGitHubError(err, repo, "read")
	}
	if !info.Private || strings.EqualFold(info.Visibility, "public") {
		return nil, nil, nil, provErr(http.StatusConflict, "public_repo",
			"%s is public: a pull request from a fork could run its code on your machines, so AgentSmith doesn't add self-hosted runners to public repos.", repo)
	}
	forkPRs, err := client.RunsForkPRs(ctx, repo)
	if err != nil {
		return nil, nil, nil, provGitHubError(err, repo, "fork_policy")
	}
	if forkPRs == nil {
		return nil, nil, nil, provErr(http.StatusBadRequest, "github_fork_policy",
			"GitHub did not say whether %s runs workflows from fork pull requests, so nothing was created. Check that it is off under Settings → Actions, then try again.", repo)
	}
	if *forkPRs {
		return nil, nil, nil, provErr(http.StatusConflict, "fork_pr_workflows",
			"%s runs workflows from fork pull requests: fork code would reach your machines, as on a public repo. Turn that off under Settings → Actions first.", repo)
	}
	listed, err := client.Runners(ctx, repo)
	if err != nil {
		return nil, nil, nil, provGitHubError(err, repo, "list")
	}
	names := make([]string, 0, len(listed))
	for _, r := range listed {
		names = append(names, r.Name)
	}
	tokens, expires := make([]string, 0, n), make([]time.Time, 0, n)
	for range n {
		reg, err := client.Registration(ctx, repo)
		if err != nil {
			clear(tokens)
			return nil, nil, nil, provGitHubError(err, repo, "mint")
		}
		tokens, expires = append(tokens, reg.Token), append(expires, reg.Expires.UTC())
	}
	return tokens, expires, names, nil
}

// provGitHubError maps a GitHub failure to the SPEC's one-line reasons. It
// never includes upstream text.
func provGitHubError(err error, repo, step string) error {
	var he *github.HTTPError
	if !errors.As(err, &he) {
		return provErr(http.StatusBadGateway, "github", "Could not reach GitHub; nothing was created. Try again.")
	}
	switch {
	case he.Status == http.StatusUnauthorized:
		return provErr(http.StatusBadRequest, "github_token", "GitHub rejected this token: it is wrong or has expired.")
	case he.SSO:
		return provErr(http.StatusBadRequest, "github_sso", "Your organization uses SAML SSO: authorize this token for it on GitHub, then try again.")
	case step == "read" && (he.Status == http.StatusNotFound || he.Status == http.StatusForbidden):
		return provErr(http.StatusBadRequest, "github_repo_access",
			"This token cannot see %s: under Repository access, pick %s. If your organization approves tokens, an owner must approve it first.", repo, repo)
	case step == "fork_policy":
		return provErr(http.StatusBadRequest, "github_fork_policy",
			"Could not read %s's fork pull request policy with this token, so nothing was created. The token needs Administration access to %s.", repo, repo)
	case step == "mint" && he.Status == http.StatusForbidden:
		return provErr(http.StatusBadRequest, "github_mint_forbidden",
			"GitHub refused to create a runner for %s: the token needs Administration: write, your organization may still need to approve it (Settings → Personal access tokens → Pending requests), or its settings don't allow self-hosted runners on this repository.", repo)
	case step == "mint" && he.Status == http.StatusNotFound:
		return provErr(http.StatusBadRequest, "github_mint_forbidden",
			"GitHub refused to create a runner for %s: the token needs Administration: write on it.", repo)
	default:
		return provErr(http.StatusBadGateway, "github", "GitHub returned HTTP %d; nothing was created.", he.Status)
	}
}

// runsOn is the capability line per pool: one `runs-on:` value per OS and
// arch of the chosen machines, GitHub's default labels plus the request's
// extra role label (SPEC.md §3.5). Any job in the repo asking for that
// platform can use these runners. The legacy agentsmith label of older
// requests is left out: those runners have the default labels too.
func runsOn(machines []api.ProvisionMachineState, labels []string) []string {
	// Never bare defaults: they would also match a release runner of the
	// same platform. A request always has its role (or, from before role
	// labels, the legacy agentsmith label its runners carry).
	if runnername.Role(labels) == "" && !slices.Contains(labels, runnername.Legacy) {
		labels = append(slices.Clone(labels), runnername.DefaultRole)
	}
	// The line is copied into a workflow: only label words that pass the
	// rules, and only machines whose OS and arch are GitHub's words (the
	// agent reports them).
	extra := ""
	for _, l := range labels {
		if runnername.Label(l) {
			extra += ", " + l
		}
	}
	pools := map[string]bool{}
	out := []string{}
	for _, m := range machines {
		goos, arch := runnerOSLabel(m.OS), runnerArchLabel(m.Arch)
		if goos == "" || arch == "" {
			continue
		}
		k := "[self-hosted, " + goos + ", " + arch + extra + "]"
		if !pools[k] {
			pools[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// checkExtraLabel checks a request's role label as provErr 400 bad_label.
func (s *Server) checkExtraLabel(ctx context.Context, label, repo string, watched []string) error {
	msg, err := s.roleProblem(ctx, label, repo, watched)
	if err != nil {
		return err
	}
	if msg != "" {
		return provErr(http.StatusBadRequest, "bad_label", "%s", msg)
	}
	return nil
}

// roleProblem checks a new runner's role label, "" when it may be used: the
// shared rule (runnername.RoleLabel), then what only the server knows. A
// role describes a role, never a machine or a repo, and never matches a
// reserved runner's label, so release jobs can't reach these runners. Used
// by provision requests, join tokens and enroll (SPEC.md §3.2).
func (s *Server) roleProblem(ctx context.Context, label, repo string, watched []string) (string, error) {
	if err := runnername.RoleLabel(label); err != nil {
		return fmt.Sprintf("Role label %q: %v.", label, err), nil
	}
	refuse := func(why string) string {
		return fmt.Sprintf("Role label %q %s: it should describe a role, such as size-s or size-m.", label, why)
	}
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return "", err
	}
	for _, m := range machines {
		short, _, _ := strings.Cut(m.Host.Hostname, ".")
		if strings.EqualFold(m.DisplayName, label) || strings.EqualFold(m.Host.Hostname, label) || strings.EqualFold(short, label) {
			return refuse("is a machine's name"), nil
		}
	}
	for _, r := range append(slices.Clone(watched), repo) {
		owner, name, _ := strings.Cut(r, "/")
		if strings.EqualFold(r, label) || strings.EqualFold(name, label) || strings.EqualFold(owner, label) {
			return refuse("is a repository's name"), nil
		}
	}
	reserved := map[string]bool{}
	snap, err := s.Store.AllRunners(ctx)
	if err != nil {
		return "", err
	}
	for _, r := range snap {
		if routing.Reserved(r.Labels) {
			for _, l := range r.Labels {
				reserved[strings.ToLower(l)] = true
			}
		}
	}
	for _, w := range watched {
		gh, err := s.Store.GitHubRunners(ctx, w)
		if err != nil {
			return "", err
		}
		for _, g := range gh {
			if routing.Reserved(g.Labels) {
				for _, l := range g.Labels {
					reserved[strings.ToLower(l)] = true
				}
			}
		}
	}
	if reserved[strings.ToLower(label)] {
		return refuse("is a reserved runner's label"), nil
	}
	return "", nil
}

// specProblem checks a join token's runner spec labels (create and, again,
// enroll): defaults kept, rule labels plus exactly one role (ci when none),
// and the role passes roleProblem. "" when fine; the spec's labels gain the
// default role.
func (s *Server) specProblem(ctx context.Context, spec *api.RunnerSpec, watched []string) (string, error) {
	if spec.NoDefaultLabels {
		return "new runners keep GitHub's default labels (self-hosted, OS, arch); no_default_labels is no longer supported", nil
	}
	if err := runnername.ValidateLabels(spec.Labels); err != nil {
		return "runner labels: " + err.Error(), nil
	}
	spec.Labels = runnername.WithRole(spec.Labels)
	role := runnername.Role(spec.Labels)
	if role == "" { // legacy agentsmith only
		return "", nil
	}
	return s.roleProblem(ctx, role, spec.Repo, watched)
}

// assignRunnerIndexes picks n for each new runner <os>-<arch>-<n>, per
// chosen machine (SPEC.md §3.2): the smallest indexes no runner uses in the
// repo's registration scope, as GitHub lists it now (ghNames) and as the
// poller last saw it, nor on any chosen machine (their directories share one
// folder), across the whole request. Every other open order is refused
// first, so nothing else holds an index.
func (s *Server) assignRunnerIndexes(ctx context.Context, repo string, chosen []provMachine, counts map[string]int, ghNames []string) (map[string][]int, error) {
	taken := slices.Clone(ghNames)
	stored, err := s.Store.GitHubRunners(ctx, repo)
	if err != nil {
		return nil, err
	}
	for _, g := range stored {
		taken = append(taken, g.Name)
	}
	snap, err := s.Store.AllRunners(ctx)
	if err != nil {
		return nil, err
	}
	onChosen := map[string]bool{}
	for _, m := range chosen {
		onChosen[m.ID] = true
	}
	for _, r := range snap {
		if onChosen[r.MachineID] || strings.EqualFold(r.Scope, repo) {
			taken = append(taken, r.Name)
		}
	}
	used := map[string]map[int]bool{} // prefix -> n
	out := map[string][]int{}
	for _, m := range chosen {
		prefix, ok := runnername.Prefix(m.row.Host.OS, m.row.Host.Arch)
		if !ok {
			return nil, provErr(http.StatusConflict, "ineligible", "%s can't take runners: %s/%s is not supported.", m.Name, m.row.Host.OS, m.row.Host.Arch)
		}
		if used[prefix] == nil {
			used[prefix] = map[int]bool{}
			for _, t := range taken {
				if n, ok := runnername.Index(prefix, t); ok {
					used[prefix][n] = true
				}
			}
		}
		idx, err := runnername.NextFree(used[prefix], counts[m.ID])
		if err != nil {
			return nil, provErr(http.StatusConflict, "ineligible", "No free runner name left for %s.", prefix)
		}
		out[m.ID] = idx
	}
	return out, nil
}

// runnerOSLabel and runnerArchLabel are GitHub's default runner labels,
// "" for anything else: host.os and host.arch are agent text, and these go
// into runs-on lines and workflow YAML that people copy.
func runnerOSLabel(goos string) string {
	switch strings.ToLower(goos) {
	case "darwin":
		return "macOS"
	case "linux":
		return "Linux"
	case "windows":
		return "Windows"
	}
	return ""
}

func runnerArchLabel(goarch string) string {
	switch strings.ToLower(goarch) {
	case "arm64":
		return "ARM64"
	case "amd64":
		return "X64"
	case "arm":
		return "ARM"
	}
	return ""
}

// provisionView builds a request's state, deriving online from runner
// snapshots and GitHub's runner list.
func (s *Server) provisionView(ctx context.Context, rq store.ProvisionRequestRow) (api.ProvisionRequestState, error) {
	out := api.ProvisionRequestState{ID: rq.ID, Repo: rq.Repo, CreatedAt: rq.CreatedAt, CreatedBy: rq.CreatedBy,
		Labels: nonNil(rq.Labels), Machines: []api.ProvisionMachineState{}, DismissedAt: rq.DismissedAt}
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return out, err
	}
	byID := map[string]store.MachineRow{}
	for _, m := range machines {
		byID[m.ID] = m
	}
	online := map[string]bool{} // machine id + "/" + lower runner name
	snap, err := s.Store.AllRunners(ctx)
	if err != nil {
		return out, err
	}
	for _, r := range snap {
		if r.Listener {
			online[r.MachineID+"/"+strings.ToLower(r.Name)] = true
		}
	}
	gh, err := s.Store.GitHubRunners(ctx, rq.Repo)
	if err != nil {
		return out, err
	}
	ghOnline := map[string]bool{}
	for _, g := range gh {
		if g.Status == "online" {
			ghOnline[strings.ToLower(g.Name)] = true
		}
	}
	for _, o := range rq.Orders {
		m := byID[o.MachineID]
		name := m.DisplayName
		if name == "" {
			name = o.MachineID
		}
		ms := api.ProvisionMachineState{MachineID: o.MachineID, Name: name, OS: m.Host.OS, Arch: m.Host.Arch, Count: o.Count,
			State: o.State, RunnerNames: cleanRunnerNames(o.RunnerNames), Error: cleanAgentText(o.Error), UpdatedAt: o.UpdatedAt, ExpiresAt: o.ExpiresAt}
		if o.State == api.ProvisionRegistered && len(o.RunnerNames) > 0 {
			up := true
			for _, n := range o.RunnerNames {
				k := strings.ToLower(n)
				if !online[o.MachineID+"/"+k] && !ghOnline[k] {
					up = false
				}
			}
			if up {
				ms.State = api.ProvisionOnline
			}
		}
		if store.OrderOpen(o.State) {
			out.Open = true
		}
		out.Machines = append(out.Machines, ms)
	}
	out.RunsOn = runsOn(out.Machines, rq.Labels)
	first, err := s.Store.FirstFleetJobSince(ctx, rq.Repo, rq.CreatedAt)
	if err != nil {
		return out, err
	}
	if first != nil {
		fj := &api.ProvisionFirstJob{JobID: first.ID, Name: first.Name, MachineID: first.MachineID, StartedAt: first.StartedAt, URL: first.URL}
		if m, ok := byID[first.MachineID]; ok {
			fj.Machine = m.DisplayName
		}
		if first.CompletedAt != nil {
			d := int64(first.CompletedAt.Sub(first.StartedAt).Seconds())
			fj.DurationS = &d
		}
		out.FirstJob = fj
	}
	return out, nil
}

// Agent-reported text is capped and stripped of control characters before
// it reaches the UI (SPEC.md §3.5 step 6, as in §4.2).
const (
	maxReportNames = 8
	maxReportText  = 200
)

func cleanAgentText(v string) string {
	var b strings.Builder
	for _, r := range v {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			r = ' '
		}
		b.WriteRune(r)
		if b.Len() >= maxReportText {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func cleanRunnerNames(names []string) []string {
	var out []string
	for _, n := range names {
		if len(out) == maxReportNames {
			break
		}
		if c := cleanAgentText(n); c != "" && len(c) <= 64 {
			out = append(out, c)
		}
	}
	return out
}

// handleProvisionGet: GET /api/ui/provision-requests/{id}.
func (s *Server) handleProvisionGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !orderIDRE.MatchString(id) {
		notFound(w)
		return
	}
	s.expireProvision(r.Context())
	rq, err := s.Store.GetProvisionRequest(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	st, err := s.provisionView(r.Context(), rq)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleProvisionDelete: DELETE /api/ui/provision-requests/{id}. Cancels
// the orders no response has carried yet and drops their tokens; delivered
// ones run on. A request with nothing left open is also dismissed from the
// repo page.
func (s *Server) handleProvisionDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !orderIDRE.MatchString(id) {
		notFound(w)
		return
	}
	ctx := r.Context()
	if _, err := s.Store.GetProvisionRequest(ctx, id); errors.Is(err, store.ErrNotFound) {
		notFound(w)
		return
	} else if err != nil {
		s.internalError(w, r, err)
		return
	}
	ids, err := s.Store.UndeliveredOrdersForRequest(ctx, id)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.prov.drop(ids...)
	if _, err := s.Store.EndOrders(ctx, ids, api.ProvisionCancelled, "cancelled", store.ActorDashboard, s.Now()); err != nil {
		s.internalError(w, r, err)
		return
	}
	rq, err := s.Store.GetProvisionRequest(ctx, id)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	open := slices.ContainsFunc(rq.Orders, func(o store.ProvisionOrderRow) bool { return store.OrderOpen(o.State) })
	if !open {
		if err := s.Store.DismissProvisionRequest(ctx, id, s.Now()); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// endMachineOrders ends a machine's waiting orders and drops their tokens:
// a drain refuses them, a revoke cancels them (SPEC.md §3.5 step 5).
func (s *Server) endMachineOrders(ctx context.Context, machineID, state, reason, actor string) {
	ids, err := s.Store.WaitingOrdersForMachine(ctx, machineID)
	if err != nil {
		s.Log.Warn("could not read the machine's provision orders", "machine_id", machineID)
		return
	}
	s.prov.drop(ids...)
	if _, err := s.Store.EndOrders(ctx, ids, state, reason, actor, s.Now()); err != nil {
		s.Log.Warn("could not end the machine's provision orders", "machine_id", machineID)
	}
}

// provisionHeartbeat records the agent's reports and returns the orders for
// this reply (SPEC.md §3.5 step 5). Nil c (no capability): no orders.
//
// An order is listed while it is open. Its token goes with it only while
// the order is waiting, the agent has not reported on it, and every
// delivery check holds: the machine's reported allowlist names the repo,
// it does not run as root, it is not draining or drained, and the
// transport rule allows orders.
func (s *Server) provisionHeartbeat(ctx context.Context, machineID string, c *api.ProvisionCapability) ([]api.ProvisionOrder, error) {
	if c == nil {
		return nil, nil
	}
	now := s.Now()
	accepted, err := s.Store.ApplyProvisionReports(ctx, machineID, c.Reports, now)
	if err != nil {
		return nil, err
	}
	s.prov.drop(accepted...)
	orders, err := s.Store.OpenOrdersForMachine(ctx, machineID)
	if err != nil || len(orders) == 0 {
		return nil, err
	}
	m, err := s.Store.GetMachine(ctx, machineID)
	if err != nil {
		return nil, err
	}
	facts, err := s.Store.ProvisionFacts(ctx)
	if err != nil {
		return nil, err
	}
	f := facts[machineID]
	var out []api.ProvisionOrder
	var delivered []string
	for _, o := range orders {
		po := api.ProvisionOrder{ID: o.ID, Kind: o.Kind, Repo: o.Repo, Count: o.Count, Labels: o.Labels, RunnerIndexes: o.RunnerIndexes,
			RunnerName: o.RunnerName, ExpiresAt: o.ExpiresAt.UTC()}
		if o.State != api.ProvisionWaiting || o.ReportedAt != nil {
			if !windowsHost(m) {
				out = append(out, po) // the agent has it: id only, until a final report
			}
			continue
		}
		if !now.Before(o.ExpiresAt) {
			s.prov.drop(o.ID)
			if _, err := s.Store.EndOrders(ctx, []string{o.ID}, api.ProvisionExpired, "expired before the machine picked it up", store.ActorDashboard, now); err != nil {
				return nil, err
			}
			continue
		}
		if f.Draining {
			s.prov.drop(o.ID)
			if _, err := s.Store.EndOrders(ctx, []string{o.ID}, api.ProvisionRefused, "Draining", store.ActorDashboard, now); err != nil {
				return nil, err
			}
			continue
		}
		if windowsHost(m) || c.AdmissionClosed != "" || f.AdmissionClosed != "" || !f.Advertised || allowEntry(f.Allow, o.Repo) == "" || allowEntry(c.Allow, o.Repo) == "" || m.Host.RunsAsRoot || s.Cfg.transportRefused() {
			continue // held: it waits until it can be delivered or expires
		}
		if tok, ok := s.prov.token(o.ID); ok {
			if o.Kind == api.ProvisionRemove {
				po.RemovalToken = tok
			} else {
				po.RegistrationToken = tok
			}
			delivered = append(delivered, o.ID)
		} else if o.DeliveredAt == nil {
			continue // no token and never sent: nothing the agent could use
		}
		out = append(out, po)
	}
	if err := s.Store.MarkOrdersDelivered(ctx, delivered, now); err != nil {
		return nil, err
	}
	return out, nil
}
