package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// HandsOff is the complete inventory acknowledged by the owner. Version
// zero is reserved for installations that have never opted in.
type HandsOff struct {
	Version    int64         `json:"version"`
	Controller string        `json:"controller"`
	Machines   []Restriction `json:"machines"`
}

type Restriction struct {
	MachineID         string `json:"machine_id"`
	AzureID           string `json:"azure_id"`
	HandsOff          bool   `json:"hands_off"`
	Reason            string `json:"reason"`
	IdleS             int    `json:"idle_s"`
	ShutdownProtected bool   `json:"shutdown_protected"`
}

type HandsOffRecord struct {
	HandsOff
	Changed   int64             `json:"changed"`
	ActiveIDs map[string]string `json:"-"`     // validated bindings for alert identities, never persisted in the inventory
	Since     map[string]int64  `json:"since"` // first exclusion, preserved across edits
}

const (
	handsOffKey     = "scaler_handsoff"
	handsOffVersion = "scaler_handsoff_version"
)

var (
	ErrHandsOff        = errors.New("the owner has not authorized this scaler action")
	ErrHandsOffRead    = errors.New("the owner's scaler inventory cannot be read")
	ErrHandsOffVersion = errors.New("the inventory changed, read it again before continuing")
	reasonCode         = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,47}$`)
)

func (p HandsOff) valid() bool {
	if p.Controller != "owner" && p.Controller != "scaler" || p.Machines == nil || len(p.Machines) > 200 {
		return false
	}
	ids, vms := map[string]bool{}, map[string]bool{}
	for _, m := range p.Machines {
		vm := strings.ToLower(m.AzureID)
		if m.MachineID == "" || vm == "" || ids[m.MachineID] || vms[vm] || m.IdleS < 0 || m.IdleS > 86400 ||
			m.HandsOff && m.Reason == "" || m.Reason != "" && !reasonCode.MatchString(m.Reason) {
			return false
		}
		ids[m.MachineID], vms[vm] = true, true
	}
	return true
}

// A separate durable version marks enrollment. A missing inventory must
// not look like an installation that never asked for this check.
func storedRules(ctx context.Context, q queryer) (HandsOffRecord, error) {
	var raw, version sql.NullString
	err := q.QueryRowContext(ctx, `SELECT (SELECT value_json FROM settings WHERE key=?), (SELECT value_json FROM settings WHERE key=?)`, handsOffKey, handsOffVersion).Scan(&raw, &version)
	if err != nil {
		return HandsOffRecord{}, err
	}
	if !raw.Valid && !version.Valid {
		var enrolled bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM audit_log WHERE action='scaler_handsoff')`).Scan(&enrolled); err != nil {
			return HandsOffRecord{}, err
		}
		if !enrolled {
			return HandsOffRecord{}, nil
		}
	}
	return decodeRules(raw.String, version.String)
}

// Stored format v1. Change the decoder and migrate the snapshot before
// introducing a new field. Reject missing fields rather than their zero values.
func decodeRules(raw, version string) (HandsOffRecord, error) {
	var r HandsOffRecord
	if json.Unmarshal([]byte(raw), &r) != nil || r.Version <= 0 || strconv.FormatInt(r.Version, 10) != version || !r.valid() || r.Changed <= 0 {
		return HandsOffRecord{}, ErrHandsOffRead
	}
	// Only this package writes this representation. Do not silently decode
	// missing fields (in particular a missing hands_off) as zero values.
	encoded, err := json.Marshal(r)
	if err != nil || string(encoded) != raw {
		return HandsOffRecord{}, ErrHandsOffRead
	}
	for _, m := range r.Machines {
		if m.HandsOff && r.Since[m.MachineID] <= 0 {
			return HandsOffRecord{}, ErrHandsOffRead
		}
	}
	return r, nil
}

func (s *Store) HandsOff(ctx context.Context) (HandsOffRecord, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return HandsOffRecord{}, err
	}
	defer tx.Rollback()
	return handsOff(ctx, tx)
}

func (p HandsOff) pair(id, vm string) (Restriction, bool) {
	for _, m := range p.Machines {
		if m.MachineID == id && m.AzureID == vm {
			return m, true
		}
	}
	return Restriction{}, false
}

// Rule never transfers a permission by name or by just one of the ids.
// A controller still in owner mode can preview a decision with both
// switches off, but it cannot delegate any real action.
func (p HandsOff) Rule(id, vm string, live bool) (Restriction, string) {
	if p.Version == 0 {
		return Restriction{}, ""
	}
	m, ok := p.pair(id, vm)
	switch {
	case !ok:
		return m, "the machine and VM do not match the owner's inventory"
	case m.HandsOff:
		return m, "the owner set it aside for " + m.Reason
	case !m.ShutdownProtected:
		return m, "independent shutdown protection is missing"
	case live && p.Controller != "scaler":
		return m, "the owner still controls power"
	}
	return m, ""
}

// Called only from the write transaction of a new effect. Never guard
// observations, final outcomes, release or thaw with this check.
func checkHandsOff(ctx context.Context, tx *sql.Tx, id string, vm *string, send *ScalerCheck) (int, error) {
	p, err := handsOff(ctx, tx)
	if err != nil {
		return 0, err
	}
	if p.Version == 0 {
		return 0, nil
	}
	set, err := scalerSettings(ctx, tx)
	if err != nil {
		return 0, err
	}
	for _, m := range set.Machines {
		if m.MachineID != id {
			continue
		}
		// Only a new hold has no VM argument. A permit and a send
		// must match the entire pair, including on a retry.
		if vm != nil && *vm != m.AzureID {
			break
		}
		rule, why := p.Rule(id, m.AzureID, true)
		if why != "" {
			break
		}
		if send != nil && send.HandsOffVersion != p.Version {
			return 0, ErrHandsOffVersion
		}
		return max(set.IdleS, rule.IdleS), nil
	}
	return 0, ErrHandsOff
}

// HandsOffStatus is a receipt from the same transaction as its version.
// Nothing in this response authorizes action by another controller.
type HandsOffStatus struct {
	HistoryConfig api.ScalerAzure `json:"-"`
	HandsOffRecord
	Outcome          string            `json:"outcome,omitempty"`
	Affected         []ExclusionResult `json:"affected,omitempty"`
	CommittedVersion int64             `json:"committed_version,omitempty"`
	RecoveryVersion  int64             `json:"recovery_version,omitempty"`
	Status           []Protection      `json:"status"`
	Starts           []StartRequest    `json:"starts,omitempty"`
	Unreadable       bool              `json:"unreadable,omitempty"`
	Note             string            `json:"note,omitempty"`
}

type Protection struct {
	ExpectedPower    string   `json:"expected_power,omitempty"`
	ObservedPower    string   `json:"observed_power,omitempty"`
	HistoryMissing   string   `json:"history_missing,omitempty"`
	HistoryNotBefore int64    `json:"history_not_before,omitempty"`
	OtherWriters     string   `json:"other_writers_attested,omitempty"`
	VerifiedAt       int64    `json:"verified_at,omitempty"`
	VerifiedVM       string   `json:"-"`
	RegisteredAt     int64    `json:"-"`
	HandsOff         bool     `json:"hands_off"`
	Reason           string   `json:"reason,omitempty"`
	Since            int64    `json:"since,omitempty"`
	ExclusionID      string   `json:"exclusion_id,omitempty"`
	TokenRequired    bool     `json:"token_required"`
	Proof            string   `json:"proof,omitempty"`
	MachineID        string   `json:"machine_id"`
	AzureID          string   `json:"azure_id"`
	State            string   `json:"state"`
	Open             []string `json:"open,omitempty"`
	EffectiveIdleS   int      `json:"effective_idle_s"`
	BlockedBy        string   `json:"blocked_by,omitempty"`
}

type pendingEffect struct{ id, vm, state string }

func pendingEffects(ctx context.Context, tx *sql.Tx) ([]pendingEffect, error) {
	rows, err := tx.QueryContext(ctx, `SELECT machine_id,azure_id,action FROM scaler_actions WHERE kind='auto' AND ended_at=0
 UNION SELECT machine_id,azure_id,state FROM scaler_stops WHERE state IN ('permit','possibly_sent')
 UNION SELECT machine_id,'',phase FROM scaler_holds WHERE phase<>'closed'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var open []pendingEffect
	for rows.Next() {
		var e pendingEffect
		if err := rows.Scan(&e.id, &e.vm, &e.state); err != nil {
			return nil, err
		}
		open = append(open, e)
	}
	return open, rows.Err()
}

func (r HandsOffRecord) receipt(ctx context.Context, tx *sql.Tx, set api.ScalerSettings, open []pendingEffect) (HandsOffStatus, error) {
	out := HandsOffStatus{HandsOffRecord: r, Status: []Protection{}}
	bindings, err := activeBindings(ctx, tx)
	if err != nil {
		return out, err
	}
	verified, err := verifiedHistory(ctx, tx)
	if err != nil {
		return out, err
	}
	out.HistoryConfig = set.Azure
	out.Note = "Only this scaler's power actions are covered. No protection from agent commands, restarts, direct Azure actions or separate controllers. Verify other writers separately. Other writers' status is a person's statement, not checked by this command."
	// Include retained pairs even after a settings edit. Never lose sight
	// of a held runner, an old VM name or a request awaiting reconciliation.
	pairs := slices.Clone(set.Machines)
	add := func(id, vm string) {
		if !slices.ContainsFunc(pairs, func(m api.ScalerMachine) bool { return m.MachineID == id && m.AzureID == vm }) {
			pairs = append(pairs, api.ScalerMachine{MachineID: id, AzureID: vm})
		}
	}
	for _, rule := range r.Machines {
		add(rule.MachineID, rule.AzureID)
	}
	for _, e := range open {
		if e.vm != "" {
			add(e.id, e.vm)
		} else if !slices.ContainsFunc(pairs, func(m api.ScalerMachine) bool { return m.MachineID == e.id }) {
			add(e.id, "")
		}
	}
	for i, m := range pairs {
		rule, why := r.Rule(m.MachineID, m.AzureID, true)
		line := Protection{MachineID: m.MachineID, AzureID: m.AzureID, EffectiveIdleS: max(set.IdleS, rule.IdleS), State: "blocked"}
		if rule.HandsOff {
			line.HandsOff, line.Reason, line.Since = true, rule.Reason, r.Since[m.MachineID]
			line.Proof = "missing_recovery_required"
			if b, ok := bindings[m.MachineID]; ok && b.AzureID == m.AzureID && b.since == line.Since {
				line.ExclusionID = b.ExclusionID
				line.ExpectedPower = b.expectedPower
				if len(b.digest) == 32 {
					line.Proof = "present"
					line.TokenRequired = true
				}
			}
		}
		for _, e := range open {
			if r.matches(e, m.MachineID, m.AzureID) {
				line.Open = append(line.Open, e.state)
			}
		}
		switch {
		case r.Version == 0:
			line.BlockedBy = "not enrolled"
		case rule.MachineID == "":
			line.BlockedBy = why
			line.EffectiveIdleS = 0
		case rule.HandsOff && !line.TokenRequired:
			line.BlockedBy = "no release proof, verify before emergency release"
		case !rule.ShutdownProtected:
			line.BlockedBy = "independent shutdown protection is missing"
		case rule.HandsOff && len(line.Open) > 0:
			line.State = "protected_pending"
		case i >= len(set.Machines):
			line.BlockedBy = "pair is no longer configured"
		case rule.HandsOff && verified[m.MachineID].vm != m.AzureID:
			line.BlockedBy = "history_unverified"
			line.HistoryMissing = "Verify current registration, independent activity including outstanding requests, and deallocated VM identity with verify-history. No automatic clearance."
			last, err := lastDispatch(ctx, tx, m.MachineID, m.AzureID)
			if err != nil {
				return out, err
			}
			if last > 0 {
				line.HistoryNotBefore = last + quietSeconds + activityMargin
			}
		case rule.HandsOff:
			h := verified[m.MachineID]
			line.VerifiedAt, line.OtherWriters, line.VerifiedVM, line.RegisteredAt = h.verified, h.writers, h.unique, h.registered
			line.State = "protected_clear" // Provisional until the CLI checks identity and power.
		case why == "" && r.Version != 0:
			line.State = "available"
		default:
			line.BlockedBy = why
		}
		out.Status = append(out.Status, line)
	}
	out.Starts, err = openStarts(ctx, tx)
	return out, err
}

// Holds name machines. The enrolled pair that authorized a hold cannot
// be removed until release completes, even if the pool has been edited.
func (r HandsOffRecord) matches(e pendingEffect, id, vm string) bool {
	if e.id == id {
		return true
	}
	if e.vm != "" {
		return strings.EqualFold(e.vm, vm)
	}
	return slices.ContainsFunc(r.Machines, func(m Restriction) bool { return m.MachineID == e.id && strings.EqualFold(m.AzureID, vm) })
}

// ReadHandsOff also serves bounded waits. A competing update invalidates
// the caller's receipt, even if the other writer kept the same rules.
func (s *Store) ReadHandsOff(ctx context.Context) (HandsOffStatus, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return HandsOffStatus{}, err
	}
	defer tx.Rollback()
	r, readErr := handsOff(ctx, tx)
	if readErr != nil && !errors.Is(readErr, ErrHandsOffRead) {
		return HandsOffStatus{}, readErr
	}
	if readErr != nil {
		r.Version, _, err = repairSource(ctx, tx)
		if err != nil {
			return HandsOffStatus{}, err
		}
	}
	set, err := scalerSettings(ctx, tx)
	if err != nil {
		return HandsOffStatus{}, err
	}
	open, err := pendingEffects(ctx, tx)
	if err != nil {
		return HandsOffStatus{}, err
	}
	out, err := r.receipt(ctx, tx, set, open)
	if err != nil {
		return HandsOffStatus{}, err
	}
	if readErr != nil {
		out.Unreadable = true
		for i := range out.Status {
			out.Status[i].State = "blocked"
			out.Status[i].BlockedBy = "owner inventory is unreadable"
		}
		out.Note = "Switch both actions off, settle all work and preview handsoff repair before applying."
		out.RecoveryVersion = r.Version
		if errors.Is(readErr, ErrRollback) {
			out.Note = "Inventory checkpoint mismatch. Keep both switches off. Verify independent records before acknowledging rollback."
			out.RecoveryVersion, _ = recoveryVersion(ctx, tx, r.Version)
		}
	}
	return out, readErr
}

// SetHandsOff atomically orders a change against hold requests, permits,
// new actions and retries. An open action delays clearance, never protection.
func (s *Store) SetHandsOff(ctx context.Context, p HandsOff, drop bool, now time.Time, proofs ...Acquisition) (HandsOffStatus, error) {
	return s.ChangeHandsOff(ctx, p, HandsOffOptions{AllowDrop: drop, Apply: true}, now, proofs...)
}

// PreviewHandsOff validates exactly the change that SetHandsOff will make,
// without producing an acknowledgement or changing the database.
func (s *Store) PreviewHandsOff(ctx context.Context, p HandsOff, drop bool, now time.Time) error {
	_, err := s.PlanHandsOff(ctx, p, drop, now)
	return err
}

func (s *Store) PlanHandsOff(ctx context.Context, p HandsOff, drop bool, now time.Time, proofs ...Acquisition) (HandsOffStatus, error) {
	return s.ChangeHandsOff(ctx, p, HandsOffOptions{AllowDrop: drop}, now, proofs...)
}

// HandsOffOptions are explicit owner switches, never fields in the untrusted inventory.
type HandsOffOptions struct{ Apply, AllowDrop, WithdrawShutdown bool }

func (s *Store) ChangeHandsOff(ctx context.Context, p HandsOff, opts HandsOffOptions, now time.Time, proofs ...Acquisition) (HandsOffStatus, error) {
	var none HandsOffStatus
	if !p.valid() {
		return none, errors.New("invalid controller or machine rules")
	}
	var origin exclusionOrigin
	if opts.Apply && len(proofs) > 0 {
		origin = noticeOrigin(now)
	}
	write, err := s.beginCheckpoint(ctx)
	if err != nil {
		return none, err
	}
	defer write.close()
	tx := write.tx
	old, err := handsOff(ctx, tx)
	if err != nil {
		return none, err
	}
	key := acquisitionKey(p, opts.AllowDrop, opts.WithdrawShutdown, proofs)
	hits, err := replayAcquisition(ctx, tx, p, proofs, key)
	if err != nil {
		return HandsOffStatus{Affected: hits}, err
	}
	if len(hits) == 0 && old.Version != p.Version {
		return none, ErrHandsOffVersion
	}
	set, err := scalerSettings(ctx, tx)
	if err != nil {
		return none, err
	}
	open, err := pendingEffects(ctx, tx)
	if err != nil {
		return none, err
	}
	if len(hits) > 0 {
		out, err := old.receipt(ctx, tx, set, open)
		out.Outcome, out.Affected, out.CommittedVersion = "replayed", hits, p.Version+1
		return out, err
	}
	transfer := old.Controller != p.Controller
	if transfer {
		if set.StartEnabled || set.StopEnabled || len(open) > 0 {
			return none, errors.New("switch both actions off and settle all open work before changing controller")
		}
		if old.Version == 0 && p.Controller != "owner" {
			return none, errors.New("enroll with controller owner first")
		}
		if len(p.Machines) == 0 || len(p.Machines) != len(set.Machines) {
			return none, errors.New("a controller change requires the complete roster")
		}
	}
	for _, was := range old.Machines {
		next, ok := p.pair(was.MachineID, was.AzureID)
		if was.HandsOff {
			stricter := was
			stricter.ShutdownProtected = false
			if !ok || (next != was && next != stricter) {
				return none, proofError(ErrProof, was.MachineID)
			}
		}
		if was.ShutdownProtected && (!ok || !next.ShutdownProtected) && !opts.WithdrawShutdown {
			return none, errors.New("removing a shutdown attestation requires --withdraw-shutdown")
		}
		if !ok {
			if !opts.AllowDrop || transfer {
				return none, errors.New("removing a pair requires --allow-drop and no controller change")
			}
			if slices.ContainsFunc(open, func(e pendingEffect) bool { return old.matches(e, was.MachineID, was.AzureID) }) {
				return none, errors.New("cannot drop a pair with open work")
			}
		}
	}
	r := HandsOffRecord{HandsOff: p, Changed: Unix(now), Since: map[string]int64{}}
	r.Version++
	for _, m := range p.Machines {
		was, kept := old.pair(m.MachineID, m.AzureID)
		listed := slices.ContainsFunc(set.Machines, func(s api.ScalerMachine) bool { return s.MachineID == m.MachineID && s.AzureID == m.AzureID })
		if !listed && (!kept || transfer) {
			return none, errors.New("machine does not match a listed VM")
		}
		if transfer && old.Version != 0 && (!kept || was != m || !m.ShutdownProtected) {
			return none, errors.New("controller change requires matching rules and independent shutdown protection")
		}
		if m.HandsOff {
			r.Since[m.MachineID] = r.Changed
			if was.HandsOff {
				r.Since[m.MachineID] = old.Since[m.MachineID]
			}
		}
	}
	added, err := bindNew(ctx, tx, old, r, proofs, key, opts.Apply, origin)
	if err != nil || !opts.Apply {
		return none, err
	}
	out, err := write.saveRules(ctx, r, set, open, now)
	out.Affected = added
	return out, err
}

func (w *checkpointWrite) persistRules(ctx context.Context, actor string, r HandsOffRecord, now time.Time) error {
	tx := w.tx
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err = decodeRules(string(raw), strconv.FormatInt(r.Version, 10)); err != nil {
		return err
	}
	if err := putSettingTx(ctx, tx, handsOffKey, raw); err != nil {
		return err
	}
	if err := putSettingTx(ctx, tx, handsOffVersion, []byte(strconv.FormatInt(r.Version, 10))); err != nil {
		return err
	}
	w.version = r.Version
	return auditMCPAccess(ctx, tx, now, actor, handsOffKey, r)
}

func (w *checkpointWrite) saveRules(ctx context.Context, r HandsOffRecord, set api.ScalerSettings, open []pendingEffect, now time.Time) (HandsOffStatus, error) {
	var none HandsOffStatus
	tx := w.tx
	if err := w.persistRules(ctx, ActorCLI, r, now); err != nil {
		return none, err
	}
	if _, err := forgetUnlisted(ctx, tx, handsOffKey); err != nil {
		return none, err
	}
	out, err := r.receipt(ctx, tx, set, open)
	if err != nil {
		return none, err
	}
	if err := w.commit(ctx); err != nil {
		return none, err
	}
	out.Outcome, out.CommittedVersion = "committed", r.Version
	return out, nil
}

// Only a complete matching audit snapshot can preserve a permission.
// With a damaged or absent snapshot recover under full exclusion.
func repairSource(ctx context.Context, tx *sql.Tx) (int64, HandsOffRecord, error) {
	var marker, snapshot string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT value_json FROM settings WHERE key=?),''),
 COALESCE((SELECT detail_json FROM audit_log WHERE action='scaler_handsoff' ORDER BY id DESC LIMIT 1),'')`, handsOffVersion).Scan(&marker, &snapshot); err != nil {
		return 0, HandsOffRecord{}, err
	}
	version, _ := strconv.ParseInt(marker, 10, 64)
	r, err := decodeRules(snapshot, marker)
	if err != nil {
		var last struct {
			Version int64 `json:"version"`
		}
		if json.Unmarshal([]byte(snapshot), &last) == nil {
			version = max(version, last.Version)
		}
	}
	return version, r, nil
}

// RepairHandsOff cannot restore scaler authority or silently discard an
// exclusion. An unproven pair needs a separate subsequent owner edit.
func (s *Store) RepairHandsOff(ctx context.Context, version int64, apply bool, now time.Time) (HandsOffStatus, error) {
	return s.repairInventory(ctx, version, apply, false, now)
}

func (s *Store) ReconcileHandsOff(ctx context.Context, version int64, apply bool, now time.Time) (HandsOffStatus, error) {
	return s.repairInventory(ctx, version, apply, true, now)
}

func (s *Store) repairInventory(ctx context.Context, version int64, apply, rollback bool, now time.Time) (HandsOffStatus, error) {
	var none HandsOffStatus
	var origin exclusionOrigin
	if apply {
		origin = noticeOrigin(now)
	}
	write, err := s.beginCheckpoint(ctx)
	if err != nil {
		return none, err
	}
	defer write.close()
	tx := write.tx
	if _, err = handsOff(ctx, tx); !errors.Is(err, ErrHandsOffRead) {
		return none, errors.New("repair requires an unreadable enrolled inventory")
	}
	if errors.Is(err, ErrRollback) != rollback {
		return none, errors.New("checkpoint mismatch requires explicit rollback recovery, ordinary damage requires repair")
	}
	current, r, err := repairSource(ctx, tx)
	if err != nil {
		return none, err
	}
	if rollback {
		current, err = recoveryVersion(ctx, tx, current)
		if err != nil {
			return none, err
		}
		if original, readErr := storedRules(ctx, tx); readErr == nil {
			r = original
		}
	} else if db, _, e := checkpoints(ctx, tx); e != nil || db.version != 0 && db.version != current {
		return none, ErrRollback
	}
	if current <= 0 || version != current {
		return none, ErrHandsOffVersion
	}
	set, err := scalerSettings(ctx, tx)
	if err != nil {
		return none, err
	}
	open, err := pendingEffects(ctx, tx)
	if err != nil {
		return none, err
	}
	if set.StartEnabled || set.StopEnabled || len(open) != 0 {
		return none, errors.New("switch both actions off and settle all work before repair")
	}
	r.Controller, r.Version, r.Changed = "owner", version+1, Unix(now)
	if r.Since == nil {
		r.Since = map[string]int64{}
	}
	if r.Machines == nil {
		r.Machines = []Restriction{}
	}
	active, err := activeBindings(ctx, tx)
	if err != nil {
		return none, err
	}
	// Even if the audit is lost, no active identity may disappear in
	// ordinary repair. Preserve its proof and revoke unproven permissions.
	for id, b := range active {
		if old, ok := r.pair(id, b.AzureID); !ok {
			r.Machines = append(r.Machines, Restriction{MachineID: id, AzureID: b.AzureID, HandsOff: true, Reason: "verify_inventory"})
			r.Since[id] = b.since
		} else if !old.HandsOff || r.Since[id] != b.since {
			for i, m := range r.Machines {
				if m.MachineID == id {
					r.Machines[i] = Restriction{MachineID: id, AzureID: b.AzureID, HandsOff: true, Reason: "verify_inventory"}
				}
			}
			r.Since[id] = b.since
		}
	}
	for _, m := range set.Machines {
		if _, ok := r.pair(m.MachineID, m.AzureID); ok {
			continue
		}
		// If either identity changed, neither side of that mismatch
		// inherits permission. Unlisted old identities remain blocked.
		r.Machines = slices.DeleteFunc(r.Machines, func(old Restriction) bool {
			return old.MachineID == m.MachineID || strings.EqualFold(old.AzureID, m.AzureID)
		})
		r.Machines = append(r.Machines, Restriction{MachineID: m.MachineID, AzureID: m.AzureID, HandsOff: true, Reason: "verify_inventory"})
		r.Since[m.MachineID] = r.Changed
	}
	if rollback {
		r.Since = map[string]int64{}
		for i, m := range r.Machines {
			r.Machines[i] = Restriction{MachineID: m.MachineID, AzureID: m.AzureID, HandsOff: true, Reason: "verify_inventory"}
			r.Since[m.MachineID] = r.Changed
		}
	} else {
		for id, b := range active {
			if m, ok := r.pair(id, b.AzureID); !ok || !m.HandsOff {
				return none, errors.New("resolve conflicting active identity before repair")
			}
		}
	}
	if !r.valid() || r.Version <= 0 {
		return none, ErrHandsOffRead
	}
	if !apply {
		return HandsOffStatus{HandsOffRecord: r, Note: "Preview only. No protection receipt."}, nil
	}
	action := "scaler_handsoff_repair"
	// A damaged inventory cannot prove uninterrupted membership.
	if _, err := tx.ExecContext(ctx, "DELETE FROM scaler_history"); err != nil {
		return none, err
	}
	if rollback {
		action = "scaler_handsoff_rollback"
		if _, err := tx.ExecContext(ctx, "UPDATE scaler_exclusions SET ended=?,ended_at=?,ending='recovery' WHERE ended=0", r.Version, r.Changed); err != nil {
			return none, err
		}
	}
	for _, m := range r.Machines {
		if _, known := active[m.MachineID]; m.HandsOff && (rollback || !known) {
			if _, err := addBinding(ctx, tx, m, r.Since[m.MachineID], r.Version, nil, nil, origin); err != nil {
				return none, err
			}
		}
	}
	if err := auditMCPAccess(ctx, tx, now, ActorCLI, action, map[string]int64{"version": r.Version}); err != nil {
		return none, err
	}
	return write.saveRules(ctx, r, set, open, now)
}
