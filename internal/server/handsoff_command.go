package server

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Version one of the local owner protocol. Never pass parser diagnostics
// through to the caller, even if decoding fails before a credential field.
const (
	inventoryRefused     = 1
	inventoryUsage       = 2
	inventoryTimeout     = 3
	inventoryUnavailable = 4
	inventoryProof       = 5
	inventoryConflict    = 6
	inventoryUnknown     = 7
	inventoryBlocked     = 8
	inventoryChanged     = 9
)

const handsOffUsage = "usage: agentsmith server scaler handsoff show | set | release | break-glass | repair | settle-start [--data-dir DIR]"

type inventoryLine struct {
	FormatVersion int    `json:"format_version"`
	Phase         string `json:"phase"`
	store.HandsOffStatus
}

var badInventory = errors.New("expected one complete object with each field present exactly once")

// Each call consumes a fresh field map. The standard struct decoder also
// accepts duplicate keys, nulls and case-insensitive matches.
func inventoryObject(raw string, fields map[string]any) error {
	d := json.NewDecoder(strings.NewReader(raw))
	if t, _ := d.Token(); t != json.Delim('{') {
		return badInventory
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return badInventory
		}
		name, _ := key.(string)
		dst, ok := fields[name]
		if !ok {
			return badInventory
		}
		delete(fields, name)
		var v json.RawMessage
		if d.Decode(&v) != nil || string(v) == "null" || json.Unmarshal(v, dst) != nil {
			if name == "token" || name == "token_sha256" {
				return store.ErrProof
			}
			return badInventory
		}
	}
	delete(fields, "acquire") // optional on set, absent from every other map
	if t, _ := d.Token(); t != json.Delim('}') {
		return badInventory
	}
	if _, err := d.Token(); err != io.EOF {
		return badInventory
	}
	if fields["token"] != nil || fields["token_sha256"] != nil {
		return store.ErrProof
	}
	if len(fields) != 0 {
		return badInventory
	}
	return nil
}

func inventory(raw string) (store.HandsOff, []store.Acquisition, error) {
	var p store.HandsOff
	var claims []store.Acquisition
	var machines, acquire []json.RawMessage
	if err := inventoryObject(raw, map[string]any{"controller": &p.Controller, "version": &p.Version, "machines": &machines, "acquire": &acquire}); err != nil {
		return p, nil, err
	}
	if len(machines) > 200 || len(acquire) > 200 || acquire != nil && len(acquire) == 0 {
		return p, nil, badInventory
	}
	p.Machines = make([]store.Restriction, len(machines))
	for i, v := range machines {
		m := &p.Machines[i]
		if err := inventoryObject(string(v), map[string]any{"machine_id": &m.MachineID, "azure_id": &m.AzureID, "hands_off": &m.HandsOff, "reason": &m.Reason, "idle_s": &m.IdleS, "shutdown_protected": &m.ShutdownProtected}); err != nil {
			return p, nil, err
		}
	}
	for _, v := range acquire {
		var a store.Acquisition
		if err := inventoryObject(string(v), map[string]any{"machine_id": &a.MachineID, "azure_id": &a.AzureID, "token_sha256": &a.TokenSHA256}); err != nil {
			return p, nil, err
		}
		claims = append(claims, a)
	}
	return p, claims, nil
}

func releaseInput(raw string, emergency bool) (store.Release, error) {
	var r store.Release
	fields := map[string]any{"version": &r.Version, "machine_id": &r.MachineID, "azure_id": &r.AzureID, "exclusion_id": &r.ExclusionID}
	if emergency {
		fields["reason"] = &r.Reason
	} else {
		fields["token"] = &r.Token
	}
	err := inventoryObject(raw, fields)
	return r, err
}

func printInventory(out *json.Encoder, phase, outcome string, r store.HandsOffStatus, code int, cause error) error {
	r.Outcome = outcome
	if err := out.Encode(inventoryLine{1, phase, r}); err != nil {
		return cliutil.Errorf(inventoryUnknown, "%w", store.ErrUncertain)
	}
	if code != 0 {
		return cliutil.Errorf(code, "%w", cause)
	}
	return nil
}

func inventoryFailure(out *json.Encoder, phase string, r store.HandsOffStatus, err error) error {
	code, outcome := inventoryRefused, "refused"
	switch {
	case errors.Is(err, store.ErrUncertain):
		code, outcome = inventoryUnknown, "unknown"
	case errors.Is(err, store.ErrProof):
		code, outcome = inventoryProof, "proof_refused"
	case errors.Is(err, store.ErrSpent):
		code, outcome = inventoryProof, "exclusion_ended"
	case errors.Is(err, store.ErrEmergency):
		code, outcome = inventoryProof, "ended_by_break_glass"
	case errors.Is(err, store.ErrHandsOffVersion):
		code, outcome = inventoryConflict, "version_changed"
	case errors.Is(err, store.ErrHandsOffRead):
		outcome = "unreadable"
	case errors.Is(err, badInventory):
		code = inventoryUsage
	}
	if !r.Unreadable && !errors.Is(err, store.ErrEmergency) {
		r = store.HandsOffStatus{}
	}
	return printInventory(out, phase, outcome, r, code, err)
}

func (c *cli) handsOff(args []string) error {
	if len(args) == 0 {
		return cliutil.Usagef(handsOffUsage)
	}
	command := args[0]
	fs := c.flagSet("scaler handsoff " + command)
	dir := fs.String("data-dir", "", "data directory")
	var apply, drop, attested, rollback bool
	var version int64
	var request string
	var wait time.Duration
	if command != "show" {
		fs.BoolVar(&apply, "apply", false, "commit the change")
	}
	switch command {
	case "set":
		fs.BoolVar(&drop, "allow-drop", false, "allow removal of unprotected pairs")
		fs.DurationVar(&wait, "wait", 0, "wait for the requested exclusions after applying")
	case "repair":
		fs.Int64Var(&version, "version", 0, "recovery version from handsoff show")
		fs.BoolVar(&rollback, "acknowledge-rollback", false, "reconcile a checkpoint mismatch under full exclusion")
	case "settle-start":
		fs.StringVar(&request, "request-id", "", "request from handsoff show")
		fs.BoolVar(&attested, "confirm-failed", false, "I verified in Azure that this request failed")
	case "show", "release", "break-glass":
	default:
		return cliutil.Usagef(handsOffUsage)
	}
	if err := c.parse(fs, args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return cliutil.Usagef(handsOffUsage)
	}
	supplied := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "wait" {
			supplied = true
		}
	})
	stdin := command == "set" || command == "release" || command == "break-glass"
	output := json.NewEncoder(c.stdout)
	var empty store.HandsOffStatus
	if fs.NArg() != 0 || supplied && (wait <= 0 || !apply) || stdin && c.stdinTTY() || command == "repair" && version <= 0 || command == "settle-start" && (!attested || request == "") {
		return printInventory(output, "final", "refused", empty, inventoryUsage, errors.New(handsOffUsage))
	}
	ctx := context.Background()
	st, err := openDrainAdmin(*dir)
	if err != nil {
		return printInventory(output, "final", "read_failed", empty, inventoryUnavailable, errors.New("cannot open local server data as its owner"))
	}
	defer st.Close()
	switch command {
	case "show":
		r, err := st.ReadHandsOff(ctx)
		if err != nil {
			return inventoryFailure(output, "show", r, err)
		}
		return printInventory(output, "show", "ok", r, 0, nil)
	case "settle-start":
		set, err := st.ScalerSettings(ctx)
		if err != nil {
			return inventoryFailure(output, "final", empty, err)
		}
		power, err := newMachinePower(set.Azure)
		if err != nil {
			return inventoryFailure(output, "final", empty, errors.New("cannot read Azure with the configured sign-in"))
		}
		if err := settleStart(ctx, st, power, request, c.clockNow(), apply); err != nil {
			if apply {
				return printInventory(output, "final", "unknown", empty, inventoryUnknown, store.ErrUncertain)
			}
			return inventoryFailure(output, "final", empty, err)
		}
		if err := output.Encode(map[string]any{"format_version": 1, "phase": "final", "request_id": request, "outcome": "failed", "applied": apply}); err != nil {
			return cliutil.Errorf(inventoryUnknown, "%w", store.ErrUncertain)
		}
		return nil
	}

	// The preview is validated again under the write lock. An exact replay
	// bypasses only the diff, never the identity check on the final read.
	var change func(bool) (store.HandsOffStatus, error)
	var next store.HandsOff
	var before store.HandsOffStatus
	if command == "repair" {
		repair := st.RepairHandsOff
		if rollback {
			repair = st.ReconcileHandsOff
		}
		change = func(commit bool) (store.HandsOffStatus, error) { return repair(ctx, version, commit, c.clockNow()) }
	} else {
		before, err = st.ReadHandsOff(ctx)
		if err != nil {
			return inventoryFailure(output, "final", before, err)
		}
		raw, err := c.readSecretStdin(1 << 20)
		if err != nil {
			return inventoryFailure(output, "final", empty, badInventory)
		}
		if command == "set" {
			var proofs []store.Acquisition
			next, proofs, err = inventory(raw)
			if err != nil {
				return inventoryFailure(output, "final", empty, err)
			}
			if wait > 0 && len(proofs) == 0 {
				return inventoryFailure(output, "final", empty, badInventory)
			}
			change = func(commit bool) (store.HandsOffStatus, error) {
				update := st.PlanHandsOff
				if commit {
					update = st.SetHandsOff
				}
				return update(ctx, next, drop, c.clockNow(), proofs...)
			}
		} else {
			req, err := releaseInput(raw, command == "break-glass")
			if err != nil {
				return inventoryFailure(output, "final", empty, err)
			}
			release := st.ReleaseExclusion
			if command == "break-glass" {
				release = st.BreakGlass
			}
			change = func(commit bool) (store.HandsOffStatus, error) { return release(ctx, req, commit, c.clockNow()) }
			next = before.HandsOff
			next.Machines = slices.Clone(next.Machines)
			for i, m := range next.Machines {
				if m.MachineID == req.MachineID && m.AzureID == req.AzureID {
					next.Machines[i].HandsOff = false
					next.Machines[i].Reason = ""
				}
			}
		}
	}
	preview, err := change(false)
	if err != nil {
		return inventoryFailure(output, "final", preview, err)
	}
	if command == "repair" {
		next = preview.HandsOff
		before.Version = version
	}
	if preview.Outcome == "" {
		if command != "repair" && before.Version != next.Version {
			return inventoryFailure(output, "final", empty, store.ErrHandsOffVersion)
		}
		if err := inventoryDiff(c.stderr, before.HandsOff, next); err != nil {
			return inventoryFailure(output, "final", empty, errors.New("cannot print preview"))
		}
	}
	if !apply {
		if command != "repair" {
			preview = empty
		}
		return printInventory(output, "preview", "preview", preview, 0, nil)
	}
	after, err := change(true)
	if err != nil {
		return inventoryFailure(output, "final", after, err)
	}
	if err := printInventory(output, "commit", after.Outcome, after, 0, nil); err != nil {
		return err
	}
	if wait == 0 {
		return nil
	}
	return waitHandsOff(st, after, wait, output)
}

func inventoryDiff(w io.Writer, before, next store.HandsOff) error {
	changes := func(a, b store.HandsOff) []store.Restriction {
		out := []store.Restriction{}
		for _, m := range a.Machines {
			if !slices.Contains(b.Machines, m) {
				out = append(out, m)
			}
		}
		return out
	}
	return json.NewEncoder(w).Encode(map[string]any{"version": before.Version, "from": before.Controller, "to": next.Controller, "remove": changes(before, next), "add": changes(next, before)})
}

func waitState(initial, current store.HandsOffStatus) (int, string, error) {
	if current.Version != initial.Version || len(initial.Affected) == 0 {
		return inventoryChanged, "version_changed", store.ErrHandsOffVersion
	}
	pending, blocked := false, false
	for _, a := range initial.Affected {
		i := slices.IndexFunc(current.Status, func(p store.Protection) bool {
			return p.HandsOff && p.MachineID == a.MachineID && p.AzureID == a.AzureID && a.ExclusionID != "" && p.ExclusionID == a.ExclusionID
		})
		if i < 0 {
			return inventoryChanged, "version_changed", store.ErrHandsOffVersion
		}
		switch current.Status[i].State {
		case "protected_clear":
		case "protected_pending":
			pending = true
		default:
			blocked = true
		}
	}
	if blocked {
		return inventoryBlocked, "blocked", errors.New("maintenance blocked, read handsoff show")
	}
	if pending {
		return 0, "pending", nil
	}
	return 0, "cleared", nil
}

func waitHandsOff(st *store.Store, initial store.HandsOffStatus, limit time.Duration, out *json.Encoder) error {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	current := initial
	for {
		if _, state, _ := waitState(initial, current); state != "pending" {
			break
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
			r, err := st.ReadHandsOff(ctx)
			if err != nil && ctx.Err() == nil {
				return printInventory(out, "final", "read_failed", store.HandsOffStatus{}, inventoryBlocked, errors.New("wait read failed, check handsoff show"))
			}
			if err == nil && ctx.Err() == nil {
				if _, state, _ := waitState(initial, r); state != "pending" {
					break
				}
				if !slices.EqualFunc(current.Status, r.Status, func(a, b store.Protection) bool {
					return a.MachineID == b.MachineID && a.AzureID == b.AzureID && a.State == b.State && slices.Equal(a.Open, b.Open)
				}) {
					r.Affected, r.CommittedVersion = initial.Affected, initial.CommittedVersion
					if err := printInventory(out, "wait", "pending", r, 0, nil); err != nil {
						return err
					}
				}
				current = r
				continue
			}
		}
		break
	}
	// Never authorize work from the commit receipt or a cached poll. The
	// timeout context may have already expired, so bound the last read anew.
	final, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	r, err := st.ReadHandsOff(final)
	if err != nil {
		return printInventory(out, "final", "read_failed", store.HandsOffStatus{}, inventoryBlocked, errors.New("final read failed, check handsoff show"))
	}
	code, state, cause := waitState(initial, r)
	if state == "pending" {
		code, state, cause = inventoryTimeout, "timed_out", errors.New("wait timed out after commit, check handsoff show before touching the machine")
	}
	r.Affected, r.CommittedVersion = initial.Affected, initial.CommittedVersion
	return printInventory(out, "final", state, r, code, cause)
}
