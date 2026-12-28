package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	Changed int64            `json:"changed"`
	Since   map[string]int64 `json:"since"` // first exclusion, preserved across edits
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
func handsOff(ctx context.Context, q queryer) (HandsOffRecord, error) {
	var raw, version sql.NullString
	err := q.QueryRowContext(ctx, `SELECT (SELECT value_json FROM settings WHERE key=?), (SELECT value_json FROM settings WHERE key=?)`, handsOffKey, handsOffVersion).Scan(&raw, &version)
	if err != nil || !raw.Valid && !version.Valid {
		return HandsOffRecord{}, err
	}
	var r HandsOffRecord
	if json.Unmarshal([]byte(raw.String), &r) != nil || r.Version <= 0 || strconv.FormatInt(r.Version, 10) != version.String || !r.valid() || r.Changed <= 0 {
		return HandsOffRecord{}, ErrHandsOffRead
	}
	// Only this package writes this representation. Do not silently decode
	// missing fields (in particular a missing hands_off) as zero values.
	encoded, err := json.Marshal(r)
	if err != nil || string(encoded) != raw.String {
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
	return handsOff(ctx, s.DB)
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
		if why != "" || send != nil && send.HandsOffVersion != p.Version {
			break
		}
		return max(set.IdleS, rule.IdleS), nil
	}
	return 0, ErrHandsOff
}

// HandsOffStatus is a receipt from the same transaction as its version.
// Nothing in this response authorizes action by another controller.
type HandsOffStatus struct {
	HandsOffRecord
	Status []Protection `json:"status"`
}

type Protection struct {
	MachineID      string   `json:"machine_id"`
	AzureID        string   `json:"azure_id"`
	State          string   `json:"state"`
	Open           []string `json:"open,omitempty"`
	EffectiveIdleS int      `json:"effective_idle_s"`
	BlockedBy      string   `json:"blocked_by,omitempty"`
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

func (r HandsOffRecord) receipt(set api.ScalerSettings, open []pendingEffect) HandsOffStatus {
	out := HandsOffStatus{HandsOffRecord: r, Status: []Protection{}}
	for _, m := range set.Machines {
		rule, why := r.Rule(m.MachineID, m.AzureID, true)
		line := Protection{MachineID: m.MachineID, AzureID: m.AzureID, EffectiveIdleS: max(set.IdleS, rule.IdleS), State: "blocked"}
		for _, e := range open {
			if e.id == m.MachineID || e.vm != "" && strings.EqualFold(e.vm, m.AzureID) {
				line.Open = append(line.Open, e.state)
			}
		}
		switch {
		case rule.HandsOff && len(line.Open) > 0:
			line.State = "protected_pending"
		case rule.HandsOff:
			line.State = "protected_clear"
		case why == "" && r.Version != 0:
			line.State = "available"
		default:
			line.BlockedBy = why
		}
		out.Status = append(out.Status, line)
	}
	return out
}

// ReadHandsOff also serves bounded waits. A competing update invalidates
// the caller's receipt, even if the other writer kept the same rules.
func (s *Store) ReadHandsOff(ctx context.Context) (HandsOffStatus, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return HandsOffStatus{}, err
	}
	defer tx.Rollback()
	r, err := handsOff(ctx, tx)
	if err != nil {
		return HandsOffStatus{}, err
	}
	set, err := scalerSettings(ctx, tx)
	if err != nil {
		return HandsOffStatus{}, err
	}
	open, err := pendingEffects(ctx, tx)
	if err != nil {
		return HandsOffStatus{}, err
	}
	return r.receipt(set, open), nil
}

// SetHandsOff atomically orders a change against hold requests, permits,
// new actions and retries. An open action delays clearance, never protection.
func (s *Store) SetHandsOff(ctx context.Context, p HandsOff, drop bool, now time.Time) (HandsOffStatus, error) {
	return s.changeHandsOff(ctx, p, drop, now, true)
}

// PreviewHandsOff validates exactly the change that SetHandsOff will make,
// without producing an acknowledgement or changing the database.
func (s *Store) PreviewHandsOff(ctx context.Context, p HandsOff, drop bool, now time.Time) error {
	_, err := s.changeHandsOff(ctx, p, drop, now, false)
	return err
}

func (s *Store) changeHandsOff(ctx context.Context, p HandsOff, drop bool, now time.Time, apply bool) (HandsOffStatus, error) {
	var none HandsOffStatus
	if !p.valid() {
		return none, errors.New("invalid controller or machine rules")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return none, err
	}
	defer tx.Rollback()
	old, err := handsOff(ctx, tx)
	if err != nil {
		return none, err
	}
	if old.Version != p.Version {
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
		if _, ok := p.pair(was.MachineID, was.AzureID); !ok {
			if !drop || transfer {
				return none, errors.New("removing a pair requires --allow-drop and no controller change")
			}
			if slices.ContainsFunc(open, func(e pendingEffect) bool { return e.id == was.MachineID || strings.EqualFold(e.vm, was.AzureID) }) {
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
			return none, fmt.Errorf("machine %q does not match a listed VM", m.MachineID)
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
	if !apply {
		return none, nil
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return none, err
	}
	if err := putSettingTx(ctx, tx, handsOffKey, raw); err != nil {
		return none, err
	}
	if err := putSettingTx(ctx, tx, handsOffVersion, []byte(strconv.FormatInt(r.Version, 10))); err != nil {
		return none, err
	}
	if err := auditMCPAccess(ctx, tx, now, ActorCLI, handsOffKey, r); err != nil {
		return none, err
	}
	out := r.receipt(set, open)
	if err := tx.Commit(); err != nil {
		return none, err
	}
	return out, nil
}
