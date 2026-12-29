package store

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var (
	ErrProof     = errors.New("missing or invalid exclusion proof")
	ErrSpent     = errors.New("exclusion already ended")
	ErrEmergency = errors.New("exclusion ended by emergency release")
	ErrUncertain = errors.New("unknown write outcome, check handsoff show")
)

// Never serialize a credential with a public inventory, receipt or audit.
type Acquisition struct {
	MachineID, AzureID string
	TokenSHA256        string `json:"-"`
	ExpectedPower      string
}

type Release struct {
	Version                         int64
	MachineID, AzureID, ExclusionID string
	Token                           string `json:"-"`
	Reason                          string
}

func (Acquisition) Format(f fmt.State, _ rune) { fmt.Fprint(f, "acquisition [redacted]") }
func (Release) Format(f fmt.State, _ rune)     { fmt.Fprint(f, "release [redacted]") }

type ExclusionResult struct {
	MachineID    string `json:"machine_id"`
	AzureID      string `json:"azure_id"`
	ExclusionID  string `json:"exclusion_id"`
	EndedVersion int64  `json:"ended_version,omitempty"`
	EndedAt      int64  `json:"ended_at,omitempty"`
	Emergency    bool   `json:"emergency,omitempty"`
}

// Only use the machine id from a verified inventory or private binding.
func proofError(err error, id string) error {
	return fmt.Errorf("%w for machine %q", err, id)
}

func decodeProof(s string) ([]byte, error) {
	if len(s) != 64 || strings.ToLower(s) != s {
		return nil, ErrProof
	}
	b, err := hex.DecodeString(s)
	if err != nil || !slices.ContainsFunc(b, func(x byte) bool { return x != b[0] }) {
		return nil, ErrProof
	}
	return b, nil
}

// The CLI cannot verify entropy, but can reject common placeholders even
// when the caller submits only a digest.
var placeholders = func() map[[32]byte]bool {
	m := map[[32]byte]bool{}
	for i := range 256 {
		var x [32]byte
		for j := range x {
			x[j] = byte(i)
		}
		m[sha256.Sum256(x[:])] = true
	}
	return m
}()

func fingerprint(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("invalid internal exclusion fingerprint")
	}
	sum := sha256.Sum256(b)
	return sum[:]
}

// This private table never goes into the audit log. The request fingerprint
// binds the full decoded inventory (including base version) and all claims.
func acquisitionKey(p HandsOff, drop, withdraw bool, proofs []Acquisition) []byte {
	type claim struct{ Machine, VM, Digest, ExpectedPower string }
	var claims []claim
	for _, a := range proofs {
		claims = append(claims, claim{a.MachineID, a.AzureID, a.TokenSHA256, a.ExpectedPower})
	}
	return fingerprint(struct {
		Inventory      HandsOff
		Drop, Withdraw bool
		Claims         []claim
	}{p, drop, withdraw, claims})
}

type binding struct {
	ExclusionResult
	since, acquired             int64
	digest, request, endRequest []byte
	ending                      string
	expectedPower               string
}

func (binding) Format(f fmt.State, _ rune) { fmt.Fprint(f, "exclusion [redacted]") }

const bindingColumns = "id,machine_id,azure_id,since,acquired,digest,request,ended,ended_at,ending,end_request,expected_power"

func readBinding(row interface{ Scan(...any) error }) (b binding, err error) {
	err = row.Scan(&b.ExclusionID, &b.MachineID, &b.AzureID, &b.since, &b.acquired, &b.digest, &b.request, &b.EndedVersion, &b.EndedAt, &b.ending, &b.endRequest, &b.expectedPower)
	if err == nil && !validExpectation(b.expectedPower) {
		err = ErrHandsOffRead
	}
	b.Emergency = b.ending == "emergency"
	return b, err
}

func activeBindings(ctx context.Context, q queryer) (map[string]binding, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+bindingColumns+" FROM scaler_exclusions WHERE ended=0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]binding{}
	for rows.Next() {
		b, err := readBinding(rows)
		if err != nil {
			return nil, err
		}
		out[b.MachineID] = b
	}
	return out, rows.Err()
}

func addBinding(ctx context.Context, tx *sql.Tx, m Restriction, since, version int64, digest, key []byte, origin exclusionOrigin) (ExclusionResult, error) {
	id, err := powerRequestID()
	if err != nil {
		return ExclusionResult{}, err
	}
	reason := m.Reason
	if origin.recorded == 0 {
		reason = ""
	} // upgrade, no acquisition notice
	_, err = tx.ExecContext(ctx, `INSERT INTO scaler_exclusions(id,machine_id,azure_id,since,acquired,digest,request,
		by_uid,by_name,reason,recorded) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, m.MachineID, m.AzureID, since, version, digest, key,
		origin.uid, origin.name, reason, origin.recorded)
	return ExclusionResult{MachineID: m.MachineID, AzureID: m.AzureID, ExclusionID: id}, err
}

// Legacy exclusions are real restrictions. No one was ever given a token
// for them. A damaged v44 record must remain accessible to show and repair.
func migrateExclusions(ctx context.Context, tx *sql.Tx) error {
	r, err := storedRules(ctx, tx)
	if errors.Is(err, ErrHandsOffRead) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, m := range r.Machines {
		if m.HandsOff {
			if _, err := addBinding(ctx, tx, m, r.Since[m.MachineID], r.Version, nil, nil, exclusionOrigin{uid: -1}); err != nil {
				return err
			}
		}
	}
	return nil
}

func validExpectation(v string) bool {
	return v == "" || v == "running" || v == "stopped" || v == "deallocated"
}

// Find a retry before looking at the inventory version. A match is strictly
// read-only, even if the original request also edited a different row.
func replayAcquisition(ctx context.Context, tx *sql.Tx, p HandsOff, proofs []Acquisition, key []byte) ([]ExclusionResult, error) {
	machines, digests := map[string]bool{}, map[string]bool{}
	var hits []ExclusionResult
	var ended []string
	for _, a := range proofs {
		digest, err := decodeProof(a.TokenSHA256)
		if err != nil || !validExpectation(a.ExpectedPower) || placeholders[[32]byte(digest)] || machines[a.MachineID] || digests[a.TokenSHA256] {
			return nil, ErrProof
		}
		machines[a.MachineID], digests[a.TokenSHA256] = true, true
		b, err := readBinding(tx.QueryRowContext(ctx, "SELECT "+bindingColumns+" FROM scaler_exclusions WHERE digest=?", digest))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if b.MachineID != a.MachineID || b.AzureID != a.AzureID || b.acquired != p.Version+1 || !slices.Equal(b.request, key) {
			if b.EndedVersion != 0 {
				return nil, proofError(ErrSpent, b.MachineID)
			}
			return nil, proofError(ErrProof, b.MachineID)
		}
		if b.EndedVersion != 0 {
			ended = append(ended, b.MachineID)
		}
		hits = append(hits, b.ExclusionResult)
	}
	if len(hits) > 0 && len(hits) != len(proofs) {
		return nil, ErrProof
	}
	if len(ended) != 0 {
		// An exact batch retry tells the owner which original ids ended.
		// This is history only. No partial replay or clearance receipt.
		return hits, fmt.Errorf("%w for machines %q", ErrSpent, ended)
	}
	return hits, nil
}

func bindNew(ctx context.Context, tx *sql.Tx, old, r HandsOffRecord, proofs []Acquisition, key []byte, apply bool, origin exclusionOrigin) ([]ExclusionResult, error) {
	var out []ExclusionResult
	for _, m := range r.Machines {
		if !m.HandsOff {
			continue
		}
		if prev, _ := old.pair(m.MachineID, m.AzureID); prev.HandsOff {
			continue
		}
		i := slices.IndexFunc(proofs, func(a Acquisition) bool { return a.MachineID == m.MachineID && a.AzureID == m.AzureID })
		if i < 0 {
			return nil, proofError(ErrProof, m.MachineID)
		}
		digest, err := decodeProof(proofs[i].TokenSHA256)
		if err != nil {
			return nil, proofError(ErrProof, m.MachineID)
		}
		var result ExclusionResult
		if apply {
			result, err = addBinding(ctx, tx, m, r.Since[m.MachineID], r.Version, digest, key, origin)
			if err != nil {
				return nil, err
			}
			if expected := proofs[i].ExpectedPower; expected != "" {
				if err := oneRow(tx.ExecContext(ctx, "UPDATE scaler_exclusions SET expected_power=? WHERE id=?", expected, result.ExclusionID)); err != nil {
					return nil, err
				}
			}
		}
		out = append(out, result)
	}
	if len(out) != len(proofs) {
		return nil, ErrProof
	}
	return out, nil
}

func (s *Store) ReleaseExclusion(ctx context.Context, req Release, apply bool, now time.Time) (HandsOffStatus, error) {
	return s.releaseExclusion(ctx, req, false, apply, now)
}

func (s *Store) BreakGlass(ctx context.Context, req Release, apply bool, now time.Time) (HandsOffStatus, error) {
	return s.releaseExclusion(ctx, req, true, apply, now)
}

// A release accepts no replacement inventory. The only possible change is
// to this exact exclusion. It is unrelated to the lifecycle of power work.
func (s *Store) releaseExclusion(ctx context.Context, req Release, emergency, apply bool, now time.Time) (HandsOffStatus, error) {
	var none HandsOffStatus
	write, err := s.beginCheckpoint(ctx)
	if err != nil {
		return none, err
	}
	defer write.close()
	tx := write.tx
	r, err := handsOff(ctx, tx)
	if err != nil {
		return none, err
	}
	b, err := readBinding(tx.QueryRowContext(ctx, "SELECT "+bindingColumns+" FROM scaler_exclusions WHERE id=?", req.ExclusionID))
	if errors.Is(err, sql.ErrNoRows) {
		return none, ErrProof
	}
	if err != nil {
		return none, err
	}
	if b.MachineID != req.MachineID || b.AzureID != req.AzureID {
		return none, proofError(ErrProof, b.MachineID)
	}
	ending := "ordinary"
	if emergency {
		if req.Token != "" || !reasonCode.MatchString(req.Reason) {
			return none, errors.New("emergency release requires a reason code")
		}
		ending = "emergency"
	} else {
		secret, err := decodeProof(req.Token)
		d := sha256.Sum256(secret)
		if err != nil || req.Reason != "" || subtle.ConstantTimeCompare(b.digest, d[:]) != 1 {
			return none, proofError(ErrProof, b.MachineID)
		}
	}
	// Token excluded from JSON. It was verified above even for a repeat.
	key := fingerprint(req)
	set, err := scalerSettings(ctx, tx)
	if err != nil {
		return none, err
	}
	open, err := pendingEffects(ctx, tx)
	if err != nil {
		return none, err
	}
	if b.EndedVersion != 0 {
		if b.ending != ending || !slices.Equal(key, b.endRequest) {
			if !emergency && b.Emergency {
				out, e := r.receipt(ctx, tx, set, open)
				if e != nil {
					return none, e
				}
				out.Affected = []ExclusionResult{b.ExclusionResult}
				return out, proofError(ErrEmergency, b.MachineID)
			}
			return none, proofError(ErrSpent, b.MachineID)
		}
		out, e := r.receipt(ctx, tx, set, open)
		out.Outcome, out.CommittedVersion, out.Affected = "already_released", b.EndedVersion, []ExclusionResult{b.ExclusionResult}
		return out, e
	}
	if r.Version != req.Version {
		return none, ErrHandsOffVersion
	}
	i := slices.IndexFunc(r.Machines, func(m Restriction) bool { return m.MachineID == b.MachineID && m.AzureID == b.AzureID && m.HandsOff })
	if i < 0 || r.Since[b.MachineID] != b.since {
		return none, ErrHandsOffRead
	}
	if !apply {
		return none, nil
	}
	r.Version++
	r.Changed = Unix(now)
	r.Machines[i].HandsOff = false
	r.Machines[i].Reason = ""
	delete(r.Since, b.MachineID)
	if err := oneRow(tx.ExecContext(ctx, "UPDATE scaler_exclusions SET ended=?,ended_at=?,ending=?,end_request=? WHERE id=? AND ended=0", r.Version, r.Changed, ending, key, b.ExclusionID)); err != nil {
		return none, err
	}
	b.EndedVersion, b.EndedAt, b.Emergency = r.Version, r.Changed, emergency
	action := "scaler_handsoff_release"
	if emergency {
		action = "scaler_handsoff_break_glass"
	}
	if err := auditMCPAccess(ctx, tx, now, ActorCLI, action, struct {
		ExclusionResult
		Reason string `json:"reason,omitempty"`
	}{b.ExclusionResult, req.Reason}); err != nil {
		return none, err
	}
	out, err := write.saveRules(ctx, r, set, open, now)
	out.Affected = []ExclusionResult{b.ExclusionResult}
	return out, err
}

func (s *Store) EmergencyReleases(ctx context.Context, since time.Time) ([]ExclusionResult, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT id,machine_id,azure_id,ended_at FROM scaler_exclusions WHERE ending='emergency' AND ended_at>? ORDER BY ended_at DESC,ended DESC", Unix(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExclusionResult
	for rows.Next() {
		var r ExclusionResult
		if err := rows.Scan(&r.ExclusionID, &r.MachineID, &r.AzureID, &r.EndedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
