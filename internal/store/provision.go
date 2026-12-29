package store

// Provision requests and orders (SPEC.md §3.5). No token is ever stored
// here: registration and removal tokens live in server memory only.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Provision audit actions.
const (
	ActionProvisionRequest = "provision_request" // one row per order created
	ActionProvisionOutcome = "provision_outcome" // one row per order reaching a final state
)

// ErrProvisionOpen: the repo already has an open request.
var ErrProvisionOpen = errors.New("a provision request for this repo is still open")

// openOrderStates are states in which an order is still waiting or running.
var openOrderStates = []string{api.ProvisionWaiting, api.ProvisionAccepted, api.ProvisionCreating, api.ProvisionWaitingIdle}

const openStatesSQL = `('waiting', 'accepted', 'creating', 'waiting_idle')`

// OrderOpen reports whether state is one in which an order still runs.
func OrderOpen(state string) bool {
	for _, s := range openOrderStates {
		if s == state {
			return true
		}
	}
	return false
}

// ProvisionRequestRow is one "Run this repo on my fleet" request.
type ProvisionRequestRow struct {
	ID          string
	Repo        string
	CreatedAt   time.Time
	CreatedBy   string
	Labels      []string
	DismissedAt *time.Time
	Orders      []ProvisionOrderRow
}

// ProvisionOrderRow is one order for one machine.
type ProvisionOrderRow struct {
	ID        string
	RequestID string
	Repo      string
	MachineID string
	Kind      string
	Count     int
	Labels    []string
	// RunnerIndexes: add orders, the n of each <os>-<arch>-<n> runner.
	RunnerIndexes []int
	RunnerName    string
	State         string
	RunnerNames   []string
	RunnerIDs     []int64
	Error         string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	ExpiresAt     time.Time
	DeliveredAt   *time.Time
	ReportedAt    *time.Time
}

// ProvisionFact is what eligibility needs from a machine row beyond
// MachineRow.
type ProvisionFact struct {
	AdmissionClosed string
	Degraded        []string
	Advertised      bool     // the last heartbeat carried Heartbeat.provision
	Allow           []string // its allowlist
	// Roles: the role labels it accepts per allow entry; nil when the agent
	// predates role labels.
	Roles    map[string][]string
	Draining bool // drain_desired = drain (draining or drained)
	// Undrained: Draining, and undone on the machine itself, so the drain holds
	// nothing (drainHoldsSQL). For what the pages show; orders, the scaler,
	// burst and routing go by Draining.
	Undrained bool
}

// provisionAudit is the fixed detail of a provision audit row: never a
// token, never free text beyond the cleaned agent error.
type provisionAudit struct {
	TokenID string   `json:"token_id,omitempty"`
	Request string   `json:"request"`
	Order   string   `json:"order"`
	Repo    string   `json:"repo"`
	Kind    string   `json:"kind"`
	Count   int      `json:"count,omitempty"`
	Labels  []string `json:"labels,omitempty"`
	State   string   `json:"state,omitempty"`
	Allow   string   `json:"allow,omitempty"` // the allowlist entry that admitted the repo
	Ack     bool     `json:"ack_trust,omitempty"`
	IP      string   `json:"ip,omitempty"`
}

func auditProvision(ctx context.Context, tx *sql.Tx, now time.Time, actor, action, machineID string, d provisionAudit) error {
	d.TokenID = mcpTokenID(actor)
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_log (at, actor, action, machine_id, detail_json) VALUES (?, ?, ?, ?, ?)`,
		Unix(now), actor, action, machineID, string(raw))
	return err
}

func storeProvisionAllow(ctx context.Context, tx *sql.Tx, machineID string, now time.Time, c *api.ProvisionCapability, degraded []string) error {
	closed := ""
	if c != nil {
		closed = c.AdmissionClosed
	}
	d, err := json.Marshal(degraded)
	if err != nil {
		return err
	}
	var v, roles any // NULL
	if c != nil {
		allow := c.Allow
		if allow == nil {
			allow = []string{}
		}
		raw, err := json.Marshal(allow)
		if err != nil {
			return err
		}
		v = string(raw)
		if c.Roles != nil {
			raw, err := json.Marshal(c.Roles)
			if err != nil {
				return err
			}
			roles = string(raw)
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE machines SET provision_allow_json = ?, provision_roles_json = ?, admission_closed = ?, degraded_json = ? WHERE id = ? AND heartbeat_received_ns = ?`, v, roles, closed, string(d), machineID, now.UnixNano())
	return err
}

// ProvisionFacts returns each live machine's provision facts.
func (s *Store) ProvisionFacts(ctx context.Context) (map[string]ProvisionFact, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, provision_allow_json, provision_roles_json, drain_desired, admission_closed, degraded_json,
		drain_desired = 'drain' AND NOT `+drainHoldsSQL+` FROM machines m WHERE revoked_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ProvisionFact{}
	for rows.Next() {
		var id, desired, closed, degraded string
		var allow, roles sql.NullString
		var undrained bool
		if err := rows.Scan(&id, &allow, &roles, &desired, &closed, &degraded, &undrained); err != nil {
			return nil, err
		}
		f := ProvisionFact{Draining: desired == "drain", Undrained: undrained, AdmissionClosed: closed}
		_ = json.Unmarshal([]byte(degraded), &f.Degraded)
		if allow.Valid {
			f.Advertised = true
			_ = json.Unmarshal([]byte(allow.String), &f.Allow)
		}
		if roles.Valid {
			_ = json.Unmarshal([]byte(roles.String), &f.Roles)
			if f.Roles == nil {
				f.Roles = map[string][]string{}
			}
		}
		out[id] = f
	}
	return out, rows.Err()
}

// RunnerRow is one runner of a machine's latest snapshot.
type RunnerRow struct {
	// SnapshotAt is zero when the latest heartbeat did not include these runners.
	SnapshotAt int64
	MachineID  string
	RootHash   string
	Name       string
	Scope      string
	GitHubID   *int64
	Listener   bool
	Busy       bool
	Stopped    bool // on purpose (runnerStoppedSQL)
	Managed    bool
	Labels     []string
	// NoDefaultLabels: GitHub's default labels are not among what it has (§3.2).
	NoDefaultLabels bool
	// ServiceHint is a Windows service identity's flattened `owner-repo`
	// scope (or a legacy runner's flattened scope, legacyWindowsServiceHint):
	// a hint, never a registration. Empty otherwise.
	ServiceHint string
	// Listed: the last runner list GitHub gave for the repo in Scope has this
	// runner, by its id (sameRunnerName) or its name.
	Listed bool
}

// sameRunnerName goes with every match of a reported runner (r) to a GitHub
// row by id alone: where both sides have a name it must be the same. A repo's
// runner ids and its org's are separate numbers and can coincide (#186).
func sameRunnerName(row string) string {
	return `(r.name = '' OR ` + row + `.name = '' OR LOWER(` + row + `.name) = LOWER(r.name))`
}

// runnerListed is whether GitHub's stored runner list for the repo a runner
// (r) reports has it, by id or by name.
var runnerListed = `(EXISTS (SELECT 1 FROM gh_runners l WHERE l.repo = LOWER(r.scope) AND l.id = r.github_runner_id AND ` + sameRunnerName("l") + `)
	OR (r.name <> '' AND EXISTS (SELECT 1 FROM gh_runners l WHERE l.repo = LOWER(r.scope) AND LOWER(l.name) = LOWER(r.name))))`

// AllRunners returns every runner of every live machine.
func (s *Store) AllRunners(ctx context.Context) ([]RunnerRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT r.machine_id, r.root_hash, r.name, r.scope, r.github_runner_id, r.listener, r.busy, `+runnerStoppedSQL+`, r.managed, r.labels_json, r.no_default_labels,
		CASE WHEN r.identity_source = 'service' AND r.scope = '' THEN r.service_scope_hint
			WHEN `+legacyWindowsServiceHint("r", "m")+` THEN r.scope ELSE '' END, `+runnerListed+`,
		CASE WHEN m.runner_snapshot_current=1 THEN COALESCE(m.last_seen_at,0) ELSE 0 END
		FROM runners r JOIN machines m ON m.id = r.machine_id WHERE m.revoked_at IS NULL ORDER BY r.machine_id, r.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunnerRow
	for rows.Next() {
		var r RunnerRow
		var gid sql.NullInt64
		var labels string
		if err := rows.Scan(&r.MachineID, &r.RootHash, &r.Name, &r.Scope, &gid, &r.Listener, &r.Busy, &r.Stopped, &r.Managed, &labels, &r.NoDefaultLabels, &r.ServiceHint, &r.Listed, &r.SnapshotAt); err != nil {
			return nil, err
		}
		if gid.Valid {
			r.GitHubID = &gid.Int64
		}
		_ = json.Unmarshal([]byte(labels), &r.Labels)
		out = append(out, r)
	}
	return out, rows.Err()
}

// GitHubRunnerRow is one runner from GitHub's runner list for a repo.
type GitHubRunnerRow struct {
	ID     int64
	Name   string
	Status string
	Busy   bool
	Labels []string
	OS     string // GitHub's word: "Linux", "macOS", "Windows"
	SeenAt time.Time
}

// GitHubRunners returns GitHub's last runner list for repo.
func (s *Store) GitHubRunners(ctx context.Context, repo string) ([]GitHubRunnerRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, status, busy, labels_json, os, seen_at FROM gh_runners WHERE repo = ? COLLATE NOCASE ORDER BY name`, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GitHubRunnerRow
	for rows.Next() {
		var r GitHubRunnerRow
		var labels string
		var seen int64
		if err := rows.Scan(&r.ID, &r.Name, &r.Status, &r.Busy, &labels, &r.OS, &seen); err != nil {
			return nil, err
		}
		r.SeenAt = Time(seen)
		_ = json.Unmarshal([]byte(labels), &r.Labels)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ProvisionCreate is what CreateProvisionRequest writes, with the audit
// facts per order (keyed by order id).
type ProvisionCreate struct {
	Request ProvisionRequestRow
	Allow   map[string]string // order id → the allowlist entry that admitted it
	Ack     map[string]bool   // order id → trust acknowledged
	Actor   string
	IP      string
}

// CreateProvisionRequest stores a request and its orders and writes one
// audit row per order, in one transaction. It returns ErrProvisionOpen when
// the repo already has an open request, or a machine an open order.
func (s *Store) CreateProvisionRequest(ctx context.Context, c ProvisionCreate) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	req := c.Request
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM provision_orders WHERE repo = ? AND state IN `+openStatesSQL, req.Repo).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrProvisionOpen
	}
	labels, _ := json.Marshal(nonNilStrings(req.Labels))
	if _, err := tx.ExecContext(ctx, `INSERT INTO provision_requests (id, repo, created_at, created_by, labels_json) VALUES (?, ?, ?, ?, ?)`,
		req.ID, req.Repo, Unix(req.CreatedAt), req.CreatedBy, string(labels)); err != nil {
		return err
	}
	for _, o := range req.Orders {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM provision_orders WHERE machine_id = ? AND state IN `+openStatesSQL, o.MachineID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrProvisionOpen
		}
		ol, _ := json.Marshal(nonNilStrings(o.Labels))
		idx := o.RunnerIndexes
		if idx == nil {
			idx = []int{}
		}
		oi, _ := json.Marshal(idx)
		if _, err := tx.ExecContext(ctx, `INSERT INTO provision_orders (id, request_id, repo, machine_id, kind, count, labels_json, runner_indexes_json, runner_name, state,
			created_at, updated_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			o.ID, req.ID, req.Repo, o.MachineID, o.Kind, o.Count, string(ol), string(oi), o.RunnerName, api.ProvisionWaiting,
			Unix(req.CreatedAt), Unix(req.CreatedAt), Unix(o.ExpiresAt)); err != nil {
			return err
		}
		ip := ""
		if c.Actor == ActorDashboard {
			ip = c.IP
		}
		if err := auditProvision(ctx, tx, req.CreatedAt, c.Actor, ActionProvisionRequest, o.MachineID, provisionAudit{
			Request: req.ID, Order: o.ID, Repo: req.Repo, Kind: o.Kind, Count: o.Count, Labels: o.Labels,
			Allow: c.Allow[o.ID], Ack: c.Ack[o.ID], IP: ip,
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

const orderCols = `id, request_id, repo, machine_id, kind, count, labels_json, runner_indexes_json, runner_name, state, runner_names_json, runner_ids_json, error,
	created_at, updated_at, expires_at, delivered_at, reported_at`

func scanOrder(sc interface{ Scan(...any) error }) (ProvisionOrderRow, error) {
	var o ProvisionOrderRow
	var labels, indexes, names, ids string
	var created, updated, expires int64
	var delivered, reported sql.NullInt64
	if err := sc.Scan(&o.ID, &o.RequestID, &o.Repo, &o.MachineID, &o.Kind, &o.Count, &labels, &indexes, &o.RunnerName, &o.State, &names, &ids, &o.Error,
		&created, &updated, &expires, &delivered, &reported); err != nil {
		return o, err
	}
	_ = json.Unmarshal([]byte(labels), &o.Labels)
	_ = json.Unmarshal([]byte(indexes), &o.RunnerIndexes)
	if len(o.RunnerIndexes) == 0 {
		o.RunnerIndexes = nil
	}
	_ = json.Unmarshal([]byte(names), &o.RunnerNames)
	_ = json.Unmarshal([]byte(ids), &o.RunnerIDs)
	o.CreatedAt, o.UpdatedAt, o.ExpiresAt = Time(created), Time(updated), Time(expires)
	o.DeliveredAt, o.ReportedAt = NullTime(delivered), NullTime(reported)
	return o, nil
}

func (s *Store) queryOrders(ctx context.Context, where string, args ...any) ([]ProvisionOrderRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+orderCols+` FROM provision_orders WHERE `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProvisionOrderRow
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// OpenOrders returns every open order, all machines.
func (s *Store) OpenOrders(ctx context.Context) ([]ProvisionOrderRow, error) {
	return s.queryOrders(ctx, `state IN `+openStatesSQL)
}

// OpenOrdersForMachine returns a machine's open orders.
func (s *Store) OpenOrdersForMachine(ctx context.Context, machineID string) ([]ProvisionOrderRow, error) {
	return s.queryOrders(ctx, `machine_id = ? AND state IN `+openStatesSQL, machineID)
}

// MarkOrdersDelivered sets delivered_at on the first response carrying them.
func (s *Store) MarkOrdersDelivered(ctx context.Context, ids []string, now time.Time) error {
	for _, id := range ids {
		if _, err := s.DB.ExecContext(ctx, `UPDATE provision_orders SET delivered_at = ? WHERE id = ? AND delivered_at IS NULL`, Unix(now), id); err != nil {
			return err
		}
	}
	return nil
}

// agentStates are the states an agent may report.
var agentStates = map[string]bool{
	api.ProvisionAccepted: true, api.ProvisionCreating: true, api.ProvisionRegistered: true, api.ProvisionWaitingIdle: true,
	api.ProvisionRemoved: true, api.ProvisionFailed: true, api.ProvisionRefused: true,
}

// ApplyProvisionReports records the agent's reports. A report counts only
// for an order of that machine; a known order that already reached a final
// state is not moved again. It returns the ids it accepted (whose tokens
// the caller drops: the first report of any state ends delivery).
func (s *Store) ApplyProvisionReports(ctx context.Context, machineID string, reports []api.ProvisionReport, now time.Time) ([]string, error) {
	if len(reports) == 0 {
		return nil, nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var accepted []string
	for _, rp := range reports {
		if !agentStates[rp.State] {
			continue
		}
		o, err := scanOrder(tx.QueryRowContext(ctx, `SELECT `+orderCols+` FROM provision_orders WHERE id = ? AND machine_id = ?`, rp.ID, machineID))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		accepted = append(accepted, o.ID)
		// A final state the agent reported is never moved again. One the
		// server set without a report (expired, cancelled, or refused for a
		// drain) yields to a late report: the agent picked it up after all,
		// so what it did is tracked from here.
		if !OrderOpen(o.State) && o.ReportedAt != nil {
			continue
		}
		names, _ := json.Marshal(nonNilStrings(rp.RunnerNames))
		ids := rp.RunnerIDs
		if ids == nil {
			ids = []int64{}
		}
		idsRaw, _ := json.Marshal(ids)
		if _, err := tx.ExecContext(ctx, `UPDATE provision_orders SET state = ?, runner_names_json = ?, runner_ids_json = ?, error = ?,
			updated_at = ?, reported_at = COALESCE(reported_at, ?), delivered_at = COALESCE(delivered_at, ?) WHERE id = ?`,
			rp.State, string(names), string(idsRaw), rp.Error, Unix(now), Unix(now), Unix(now), o.ID); err != nil {
			return nil, err
		}
		if !OrderOpen(rp.State) && rp.State != o.State {
			if err := auditProvision(ctx, tx, now, ActorAgent, ActionProvisionOutcome, machineID, provisionAudit{
				Request: o.RequestID, Order: o.ID, Repo: o.Repo, Kind: o.Kind, Count: o.Count, State: rp.State,
			}); err != nil {
				return nil, err
			}
		}
	}
	return accepted, tx.Commit()
}

// EndOrders moves orders that are still waiting to a final server state
// (expired, cancelled, refused) with a fixed reason. Orders the agent has
// already reported on are left alone. It returns the ids it changed.
func (s *Store) EndOrders(ctx context.Context, ids []string, state, reason, actor string, now time.Time) ([]string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var changed []string
	for _, id := range ids {
		o, err := scanOrder(tx.QueryRowContext(ctx, `SELECT `+orderCols+` FROM provision_orders WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if o.State != api.ProvisionWaiting || o.ReportedAt != nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE provision_orders SET state = ?, error = ?, updated_at = ? WHERE id = ?`, state, reason, Unix(now), id); err != nil {
			return nil, err
		}
		if err := auditProvision(ctx, tx, now, actor, ActionProvisionOutcome, o.MachineID, provisionAudit{
			Request: o.RequestID, Order: o.ID, Repo: o.Repo, Kind: o.Kind, Count: o.Count, State: state,
		}); err != nil {
			return nil, err
		}
		changed = append(changed, id)
	}
	return changed, tx.Commit()
}

// WaitingOrderIDs returns waiting orders matching where (a SQL predicate
// over provision_orders) and args.
func (s *Store) waitingOrderIDs(ctx context.Context, where string, args ...any) ([]string, error) {
	rows, err := s.queryOrders(ctx, `state = 'waiting' AND reported_at IS NULL AND (`+where+`)`, args...)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, o := range rows {
		ids = append(ids, o.ID)
	}
	return ids, nil
}

// ExpireProvisionOrders ends waiting orders past their expiry. On start
// (startup true) it also ends every undelivered one: their tokens were in
// the previous process's memory (SPEC.md §3.5).
func (s *Store) ExpireProvisionOrders(ctx context.Context, now time.Time, startup bool) ([]string, error) {
	where, args := `expires_at <= ?`, []any{Unix(now)}
	if startup {
		where += ` OR delivered_at IS NULL`
	}
	ids, err := s.waitingOrderIDs(ctx, where, args...)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	reason := "expired before the machine picked it up"
	if startup {
		reason = "the server restarted before the machine picked it up"
	}
	return s.EndOrders(ctx, ids, api.ProvisionExpired, reason, ActorDashboard, now)
}

// WaitingOrdersForMachine returns the ids of a machine's waiting orders.
func (s *Store) WaitingOrdersForMachine(ctx context.Context, machineID string) ([]string, error) {
	return s.waitingOrderIDs(ctx, `machine_id = ?`, machineID)
}

// UndeliveredOrdersForRequest returns the ids of a request's orders that
// no response has carried yet: the ones a cancel ends.
func (s *Store) UndeliveredOrdersForRequest(ctx context.Context, requestID string) ([]string, error) {
	return s.waitingOrderIDs(ctx, `request_id = ? AND delivered_at IS NULL`, requestID)
}

func (s *Store) scanRequest(ctx context.Context, row *sql.Row) (ProvisionRequestRow, error) {
	var r ProvisionRequestRow
	var created int64
	var labels string
	var dismissed sql.NullInt64
	if err := row.Scan(&r.ID, &r.Repo, &created, &r.CreatedBy, &labels, &dismissed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return r, ErrNotFound
		}
		return r, err
	}
	r.CreatedAt, r.DismissedAt = Time(created), NullTime(dismissed)
	_ = json.Unmarshal([]byte(labels), &r.Labels)
	var err error
	r.Orders, err = s.queryOrders(ctx, `request_id = ?`, r.ID)
	return r, err
}

const requestCols = `id, repo, created_at, created_by, labels_json, dismissed_at`

// GetProvisionRequest returns one request with its orders, or ErrNotFound.
func (s *Store) GetProvisionRequest(ctx context.Context, id string) (ProvisionRequestRow, error) {
	return s.scanRequest(ctx, s.DB.QueryRowContext(ctx, `SELECT `+requestCols+` FROM provision_requests WHERE id = ?`, id))
}

// RecentProvisionRequests returns a repo's requests created after since and
// not dismissed, newest first.
func (s *Store) RecentProvisionRequests(ctx context.Context, repo string, since time.Time) ([]ProvisionRequestRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM provision_requests WHERE repo = ? AND created_at >= ? AND dismissed_at IS NULL
		ORDER BY created_at DESC, id`, strings.ToLower(repo), Unix(since))
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []ProvisionRequestRow
	for _, id := range ids {
		r, err := s.GetProvisionRequest(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// DismissProvisionRequest hides a request from the repo page.
func (s *Store) DismissProvisionRequest(ctx context.Context, id string, now time.Time) error {
	res, err := s.DB.ExecContext(ctx, `UPDATE provision_requests SET dismissed_at = COALESCE(dismissed_at, ?) WHERE id = ?`, Unix(now), id)
	return oneRow(res, err)
}

// FleetJob is a job that ran on a fleet machine.
type FleetJob struct {
	ID          int64
	Name        string
	MachineID   string
	StartedAt   time.Time
	CompletedAt *time.Time
	URL         string
}

// FirstFleetJobSince returns the first job of repo that started at or after
// since on a fleet machine (ran_on = fleet), or nil.
func (s *Store) FirstFleetJobSince(ctx context.Context, repo string, since time.Time) (*FleetJob, error) {
	var j FleetJob
	var started int64
	var completed sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT id, name, COALESCE(machine_id, ''), started_at, completed_at, html_url FROM jobs
		WHERE repo = ? COLLATE NOCASE AND ran_on = 'fleet' AND started_at >= ? ORDER BY started_at, id LIMIT 1`, repo, Unix(since)).
		Scan(&j.ID, &j.Name, &j.MachineID, &started, &completed, &j.URL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j.StartedAt, j.CompletedAt = Time(started), NullTime(completed)
	return &j, nil
}

// LastFleetJobAt returns when the repo's newest fleet job started, or nil.
func (s *Store) LastFleetJobAt(ctx context.Context, repo string) (*time.Time, error) {
	var at sql.NullInt64
	if err := s.DB.QueryRowContext(ctx, `SELECT MAX(started_at) FROM jobs WHERE repo = ? COLLATE NOCASE AND ran_on = 'fleet'`, repo).Scan(&at); err != nil {
		return nil, err
	}
	return NullTime(at), nil
}

// ProvisionAudit returns the provision rows of audit_log, oldest first.
func (s *Store) ProvisionAudit(ctx context.Context) ([]AuditRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT at, actor, action, machine_id, detail_json FROM audit_log
		WHERE action IN (?, ?) ORDER BY id`, ActionProvisionRequest, ActionProvisionOutcome)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		var at int64
		if err := rows.Scan(&at, &r.Actor, &r.Action, &r.MachineID, &r.Detail); err != nil {
			return nil, err
		}
		r.At = Time(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ProvisionedRepos returns the repos where an order registered runners on a
// machine that is not revoked: the repos whose exposure the poller watches
// (SPEC.md §3.5 "Limits → Repos").
func (s *Store) ProvisionedRepos(ctx context.Context) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT o.repo FROM provision_orders o JOIN machines m ON m.id = o.machine_id
		WHERE o.kind = 'add' AND o.state = 'registered' AND m.revoked_at IS NULL ORDER BY o.repo`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ProvisionedMachines returns the machines (not revoked) where an order
// registered runners for repo, by display name.
func (s *Store) ProvisionedMachines(ctx context.Context, repo string) ([]MachineRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+prefixed("m.", machineCols)+` FROM machines m WHERE m.revoked_at IS NULL AND m.id IN
		(SELECT machine_id FROM provision_orders WHERE kind = 'add' AND state = 'registered' AND repo = ?)
		ORDER BY m.display_name COLLATE NOCASE, m.id`, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MachineRow
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// prefixed puts p before each comma-separated column name.
func prefixed(p, cols string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		parts[i] = p + strings.TrimSpace(c)
	}
	return strings.Join(parts, ", ")
}

// SettingSetupDone is stored once the Get started checklist is complete or
// dismissed (SPEC.md §3.5).
const SettingSetupDone = "setup_done"

// SetupFacts are the Get started checklist's raw facts.
type SetupFacts struct {
	Machine          bool
	Runners          bool
	Job              bool
	ProvisionAllowed bool
}

// SetupFacts reads the checklist's facts. watched is the watch list.
func (s *Store) SetupFacts(ctx context.Context, watched []string) (SetupFacts, error) {
	var f SetupFacts
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM machines WHERE last_seen_at IS NOT NULL`).Scan(&n); err != nil {
		return f, err
	}
	f.Machine = n > 0
	// Whether any fleet job ever ran: EXISTS stops at the first, where a
	// COUNT read every job ever stored on each Overview (issue #189).
	if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE ran_on = 'fleet')`).Scan(&f.Job); err != nil {
		return f, err
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM machines WHERE revoked_at IS NULL
		AND lower(os) <> 'windows' AND admission_closed = '' AND provision_allow_json IS NOT NULL AND provision_allow_json <> '[]'`).Scan(&n); err != nil {
		return f, err
	}
	f.ProvisionAllowed = n > 0
	for _, repo := range watched {
		if err := s.DB.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM gh_runners WHERE repo = ? COLLATE NOCASE AND status = 'online') +
			(SELECT COUNT(*) FROM runners r JOIN machines m ON m.id = r.machine_id
			  WHERE m.revoked_at IS NULL AND r.listener = 1 AND r.scope = ? COLLATE NOCASE)`, repo, repo).Scan(&n); err != nil {
			return f, err
		}
		if n > 0 {
			f.Runners = true
			break
		}
	}
	return f, nil
}

// BusiestJob returns repo's job with the most counted runs (not skipped, not
// a re-run copy, SPEC.md §6) since since, with the labels and run URL of its
// latest counted run, or nil.
func (s *Store) BusiestJob(ctx context.Context, repo string, since time.Time) (*api.BusiestJob, error) {
	var b api.BusiestJob
	err := s.DB.QueryRowContext(ctx, `SELECT workflow_name, name FROM jobs WHERE repo = ? COLLATE NOCASE AND created_at >= ? AND `+countedJob("")+`
		GROUP BY workflow_name, name ORDER BY COUNT(*) DESC, MAX(created_at) DESC LIMIT 1`, repo, Unix(since)).Scan(&b.Workflow, &b.Job)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var labels string
	var runID int64
	if err := s.DB.QueryRowContext(ctx, `SELECT labels_json, run_id FROM jobs WHERE repo = ? COLLATE NOCASE AND workflow_name = ? AND name = ? AND `+countedJob("")+`
		ORDER BY created_at DESC, id DESC LIMIT 1`, repo, b.Workflow, b.Job).Scan(&labels, &runID); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(labels), &b.Labels)
	if b.Labels == nil {
		b.Labels = []string{}
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT html_url FROM runs WHERE id = ?`, runID).Scan(&b.URL); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return &b, nil
}

// WorkflowSeen reports whether a run of the workflow named name was seen
// for repo.
func (s *Store) WorkflowSeen(ctx context.Context, repo, name string) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE repo = ? COLLATE NOCASE AND workflow_name = ?`, repo, name).Scan(&n)
	return n > 0, err
}
