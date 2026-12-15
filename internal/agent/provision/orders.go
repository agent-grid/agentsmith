package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runnername"
)

// Limits the agent enforces whatever the server says (SPEC.md §3.5).
const (
	MaxPerOrder   = 8
	MaxManaged    = 16
	maxRecords    = 50
	maxErrorChars = 200
)

// ordersFile keeps each order id and its outcome, never a token, so an
// order never runs twice, even across restarts. It lives in the agent
// account's home, so a job on these runners can edit it: the records are a
// convenience for not repeating work, not a security boundary. Nothing an
// edit could unlock is beyond what that job can already do as the account
// that owns those runners; the root-owned allowlist is the boundary.
const ordersFile = "provision-orders.json"

// Record is one order as the agent saw it.
type Record struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Repo        string    `json:"repo"`
	Count       int       `json:"count,omitempty"`
	State       string    `json:"state"`
	RunnerNames []string  `json:"runner_names,omitempty"`
	RunnerIDs   []int64   `json:"runner_ids,omitempty"`
	Error       string    `json:"error,omitempty"`
	At          time.Time `json:"at"`
	// Acked: the server no longer lists the order after this agent reported
	// its final state, so it is no longer reported.
	Acked bool `json:"acked,omitempty"`
}

func (r Record) final() bool {
	switch r.State {
	case api.ProvisionRegistered, api.ProvisionRemoved, api.ProvisionFailed, api.ProvisionRefused:
		return true
	}
	return false
}

// Machine is what the executor needs from the agent; the agent wires the
// real runner functions, tests a fake.
type Machine struct {
	Home string
	// Add creates managed runners (runner.Add). indexes are the order's
	// RunnerIndexes, nil from servers that assign none.
	Add func(ctx context.Context, home string, spec api.RunnerSpec, indexes []int, token string, out io.Writer) ([]api.AddedRunner, error)
	// Remove removes one managed runner only when idle (runner.RemoveIdle),
	// returning Busy when it is running a job.
	Remove func(ctx context.Context, home, name, token string, out io.Writer) error
	Busy   error
	// RunnerID is the GitHub id a managed runner registered with.
	RunnerID func(home, name string) int64
	// Managed is how many managed runners the machine has; Draining whether
	// a drain holds it; Root whether the agent runs as root.
	Managed  func() int
	Draining func() bool
	// Allow reads the root-owned allowlist again when an order starts, so
	// a deny between acceptance and start stops it (provision.Load).
	Allow func() ([]string, error)
	// Roles reads the role labels the allowlist accepts per entry
	// (provision.LoadRoles); nil means runnername.DefaultRole everywhere.
	Roles func() (map[string][]string, error)
	Root  func() bool
	Now   func() time.Time
}

type work struct {
	order api.ProvisionOrder
}

// Executor accepts orders from heartbeat responses and runs them one at a
// time in the background, so the heartbeat loop is never blocked.
type Executor struct {
	m       Machine
	mu      sync.Mutex
	records []Record
	queue   chan work
	// waiting holds remove orders whose runner was busy, with their token,
	// until the runner is idle or the order expires.
	waiting map[string]api.ProvisionOrder
}

// NewExecutor loads the order records and starts the worker; it stops when
// ctx ends.
func NewExecutor(ctx context.Context, m Machine) (*Executor, error) {
	e := &Executor{m: m, queue: make(chan work, maxRecords), waiting: map[string]api.ProvisionOrder{}}
	data, err := os.ReadFile(filepath.Join(m.Home, ordersFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &e.records); err != nil {
			return nil, fmt.Errorf("%s: %w", ordersFile, err)
		}
	}
	// An order that was running when the agent stopped never runs again:
	// its outcome is unknown, and a runner may half exist.
	for i, r := range e.records {
		if !r.final() {
			e.records[i].State = api.ProvisionFailed
			e.records[i].Error = "interrupted: the agent stopped while this order ran; check agentsmith runner list"
		}
	}
	go e.run(ctx)
	return e, e.save()
}

// Capability is Heartbeat.provision: the allowlist and every report not yet
// acknowledged.
func (e *Executor) Capability(allow []string) *api.ProvisionCapability {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := &api.ProvisionCapability{Allow: slices.Clone(allow), Reports: []api.ProvisionReport{}, Roles: e.roles(allow)}
	for _, r := range e.records {
		if !r.Acked {
			out.Reports = append(out.Reports, api.ProvisionReport{ID: r.ID, State: r.State,
				RunnerNames: r.RunnerNames, RunnerIDs: r.RunnerIDs, Error: r.Error})
		}
	}
	return out
}

// Apply takes a heartbeat response's orders. sent is the capability that
// heartbeat carried: a final state it reported whose order the server no
// longer lists is acknowledged. New orders are checked, recorded (before
// anything runs) and queued; a known id is never run again.
func (e *Executor) Apply(orders []api.ProvisionOrder, allow []string, sent *api.ProvisionCapability) {
	e.mu.Lock()
	defer e.mu.Unlock()
	listed := map[string]bool{}
	for _, o := range orders {
		listed[o.ID] = true
	}
	if sent != nil {
		reportedFinal := map[string]bool{}
		for _, r := range sent.Reports {
			reportedFinal[r.ID] = Record{State: r.State}.final()
		}
		for i, r := range e.records {
			if !r.Acked && !listed[r.ID] && reportedFinal[r.ID] && r.final() {
				e.records[i].Acked = true
			}
		}
	}
	var accepted []api.ProvisionOrder
	for _, o := range orders {
		if !validID(o.ID) || e.index(o.ID) >= 0 {
			continue
		}
		rec := Record{ID: o.ID, Kind: o.Kind, Repo: strings.ToLower(o.Repo), Count: o.Count, State: api.ProvisionAccepted, At: e.m.Now().UTC()}
		if reason := e.refusal(o, allow); reason != "" {
			rec.State, rec.Error = api.ProvisionRefused, reason
		}
		e.records = append(e.records, rec)
		if rec.State == api.ProvisionAccepted {
			accepted = append(accepted, o)
		}
	}
	e.trim()
	// Recorded before anything runs: an order whose record could not be
	// saved is refused, so it can never run twice after a restart.
	if err := e.save(); err != nil {
		log.Printf("could not save provision orders: %v", err)
		for _, o := range accepted {
			e.refuseLocked(o.ID, "could not record the order on this machine")
		}
		return
	}
	for _, o := range accepted {
		select {
		case e.queue <- work{order: o}:
		default:
			e.refuseLocked(o.ID, "too many orders at once")
		}
	}
}

// refuseLocked marks a recorded order refused; e.mu is held.
func (e *Executor) refuseLocked(id, reason string) {
	if i := e.index(id); i >= 0 {
		e.records[i].State, e.records[i].Error, e.records[i].Acked = api.ProvisionRefused, reason, false
	}
}

// roles is the role labels the machine accepts per allow entry; on any
// error, the default only.
func (e *Executor) roles(allow []string) map[string][]string {
	if e.m.Roles != nil {
		if r, err := e.m.Roles(); err == nil && r != nil {
			return Resolve(allow, r)
		}
	}
	return Resolve(allow, nil)
}

// roleRefusal: an add order carries exactly one role label the machine's
// allowlist accepts for the repo, or, from servers before role labels, only
// the legacy agentsmith label.
func (e *Executor) roleRefusal(o api.ProvisionOrder, allow []string) string {
	role := runnername.Role(o.Labels)
	if role == "" {
		if slices.Contains(o.Labels, runnername.Legacy) {
			return ""
		}
		return "no role label"
	}
	if !slices.Contains(runnername.RolesFor(e.roles(allow), o.Repo), role) {
		return fmt.Sprintf("role %s not allowed on this machine for %s", role, strings.ToLower(o.Repo))
	}
	return ""
}

// startRefusal re-checks, when an order starts, what may have changed since
// it was accepted: the allowlist, root, drain and expiry.
func (e *Executor) startRefusal(o api.ProvisionOrder) string {
	if e.m.Allow == nil {
		return "repository not allowed on this machine"
	}
	allow, err := e.m.Allow()
	switch {
	case err != nil || !Allows(allow, o.Repo):
		return "repository no longer allowed on this machine"
	case e.m.Root():
		return "agent runs as root, so it only watches runners"
	case e.m.Draining():
		return "draining"
	case !o.ExpiresAt.After(e.m.Now()):
		return "expired before it started"
	}
	if o.Kind == api.ProvisionAdd {
		return e.roleRefusal(o, allow)
	}
	return ""
}

var (
	// ansiRE matches CSI sequences (colours, cursor moves) and OSC ones
	// (titles, links) in config.sh output.
	ansiRE = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")
	idRE   = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

func validID(id string) bool { return idRE.MatchString(id) }

// FixedLabel reports whether a label may be on an order: rule labels
// "as-<slug>", "agentsmith", which servers before capability runners sent
// with every order, and one validated role label such as "size-m"
// (runnername.Label; the whole set is checked by runnername.ValidateLabels).
func FixedLabel(l string) bool { return runnername.Label(l) }

// refusal is the fixed reason an order is refused, "" when accepted.
func (e *Executor) refusal(o api.ProvisionOrder, allow []string) string {
	switch {
	case !ValidRepo(o.Repo) || !Allows(allow, o.Repo):
		return "repository not allowed on this machine"
	case e.m.Root():
		return "agent runs as root, so it only watches runners"
	case e.m.Draining():
		return "draining"
	case !o.ExpiresAt.After(e.m.Now()):
		return "expired before it reached this machine"
	}
	switch o.Kind {
	case api.ProvisionAdd:
		if o.Count < 1 || o.Count > MaxPerOrder {
			return fmt.Sprintf("runner count must be 1 to %d", MaxPerOrder)
		}
		if len(o.Labels) > 8 {
			return "too many labels"
		}
		for _, l := range o.Labels {
			if !FixedLabel(l) {
				return "label not on the fixed list"
			}
		}
		if runnername.ValidateLabels(o.Labels) != nil {
			return "label not on the fixed list"
		}
		if o.RunnerIndexes != nil && !runnername.ValidIndexes(o.RunnerIndexes, o.Count) {
			return "invalid runner indexes"
		}
		if reason := e.roleRefusal(o, allow); reason != "" {
			return reason
		}
		if e.m.Managed()+o.Count+e.queuedAdds() > MaxManaged {
			return fmt.Sprintf("at the %d-runner limit", MaxManaged)
		}
		if o.RegistrationToken == "" {
			return "no registration token"
		}
	case api.ProvisionRemove:
		if !e.createdByOrder(o.Repo, o.RunnerName) {
			return "not a runner this agent created by an order"
		}
		if o.RemovalToken == "" {
			return "no removal token"
		}
	default:
		return "unknown order kind"
	}
	return ""
}

func (e *Executor) queuedAdds() int {
	n := 0
	for _, r := range e.records {
		if r.Kind == api.ProvisionAdd && (r.State == api.ProvisionAccepted || r.State == api.ProvisionCreating) {
			n += r.Count
		}
	}
	return n
}

func (e *Executor) createdByOrder(repo, name string) bool {
	for _, r := range e.records {
		if r.Kind == api.ProvisionAdd && r.State == api.ProvisionRegistered && strings.EqualFold(r.Repo, repo) && slices.Contains(r.RunnerNames, name) {
			return true
		}
	}
	return false
}

func (e *Executor) index(id string) int {
	for i, r := range e.records {
		if r.ID == id {
			return i
		}
	}
	return -1
}

// trim keeps the last maxRecords, dropping acknowledged final ones first.
func (e *Executor) trim() {
	for len(e.records) > maxRecords {
		i := slices.IndexFunc(e.records, func(r Record) bool { return r.Acked })
		if i < 0 {
			i = 0
		}
		e.records = slices.Delete(e.records, i, i+1)
	}
}

func (e *Executor) set(id string, change func(*Record)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if i := e.index(id); i >= 0 {
		change(&e.records[i])
		if err := e.save(); err != nil {
			log.Printf("could not save provision orders: %v", err)
		}
	}
}

// save writes the records 0600 through a rename (caller holds mu, or no
// one else can run yet).
func (e *Executor) save() error {
	data, err := json.Marshal(e.records)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(e.m.Home, ".provision-orders-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, filepath.Join(e.m.Home, ordersFile))
}

// Recent is the last n records, newest first, for agentsmith status.
func (e *Executor) Recent(n int) []Record {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := slices.Clone(e.records)
	slices.Reverse(out)
	return out[:min(n, len(out))]
}

// ReadRecords reads the order records without running anything (status).
func ReadRecords(home string) ([]Record, error) {
	if elevated, err := config.ElevatedWindows(); err != nil {
		return nil, err
	} else if elevated {
		return nil, errors.New("elevated access to order records requires the agent service")
	}
	data, err := os.ReadFile(filepath.Join(home, ordersFile))
	if err != nil {
		return nil, err
	}
	var out []Record
	return out, json.Unmarshal(data, &out)
}

// Retry requeues remove orders that waited for an idle runner; call it each
// tick.
func (e *Executor) Retry() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.m.Now()
	for id, o := range e.waiting {
		if !o.ExpiresAt.After(now) {
			delete(e.waiting, id)
			if i := e.index(id); i >= 0 {
				e.records[i].State, e.records[i].Error = api.ProvisionFailed, "expired while the runner was busy; nothing was removed"
				e.records[i].Acked = false
			}
			continue
		}
		select {
		case e.queue <- work{order: o}:
			delete(e.waiting, id)
		default:
		}
	}
	if err := e.save(); err != nil {
		log.Printf("could not save provision orders: %v", err)
	}
}

func (e *Executor) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case w := <-e.queue:
			e.do(ctx, w.order)
		}
	}
}

func (e *Executor) do(ctx context.Context, o api.ProvisionOrder) {
	if reason := e.startRefusal(o); reason != "" {
		e.mu.Lock()
		delete(e.waiting, o.ID)
		e.mu.Unlock()
		e.set(o.ID, func(r *Record) { r.State, r.Error, r.Acked = api.ProvisionRefused, reason, false })
		return
	}
	switch o.Kind {
	case api.ProvisionAdd:
		e.set(o.ID, func(r *Record) { r.State, r.Acked = api.ProvisionCreating, false })
		spec := api.RunnerSpec{Repo: strings.ToLower(o.Repo), Labels: slices.Clone(o.Labels), Count: o.Count}
		added, err := e.m.Add(ctx, e.m.Home, spec, o.RunnerIndexes, o.RegistrationToken, io.Discard)
		names := make([]string, 0, len(added))
		ids := make([]int64, 0, len(added))
		for _, a := range added {
			names = append(names, a.Name)
			if id := e.m.RunnerID(e.m.Home, a.Name); id > 0 {
				ids = append(ids, id)
			}
		}
		e.set(o.ID, func(r *Record) {
			r.RunnerNames, r.RunnerIDs, r.Acked = names, ids, false
			if err != nil {
				r.State, r.Error = api.ProvisionFailed, cleanError("could not create runners", err, o.RegistrationToken)
			} else {
				r.State = api.ProvisionRegistered
			}
		})
	case api.ProvisionRemove:
		err := e.m.Remove(ctx, e.m.Home, o.RunnerName, o.RemovalToken, io.Discard)
		if e.m.Busy != nil && errors.Is(err, e.m.Busy) {
			e.mu.Lock()
			e.waiting[o.ID] = o
			e.mu.Unlock()
			e.set(o.ID, func(r *Record) { r.State, r.Acked = api.ProvisionWaitingIdle, false })
			return
		}
		e.set(o.ID, func(r *Record) {
			r.RunnerNames, r.Acked = []string{o.RunnerName}, false
			if err != nil {
				r.State, r.Error = api.ProvisionFailed, cleanError("could not remove the runner", err, o.RemovalToken)
			} else {
				r.State = api.ProvisionRemoved
			}
		})
	}
}

// cleanError is a fixed template plus a cleaned, capped excerpt that never
// contains the token.
func cleanError(template string, err error, token string) string {
	msg := err.Error()
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "***")
	}
	// Terminal escapes (colours, titles) go whole, not just their ESC byte.
	msg = ansiRE.ReplaceAllString(msg, "")
	var b strings.Builder
	space := false
	for _, r := range msg {
		switch {
		case r == '\n' || r == '\t' || r == ' ':
			space = true
			continue
		case r < 0x20 || r == 0x7f || r > 0x7e:
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	excerpt := b.String()
	if len(excerpt) > maxErrorChars {
		excerpt = excerpt[:maxErrorChars] + "…"
	}
	return template + ": " + excerpt
}
