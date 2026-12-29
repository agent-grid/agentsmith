package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Changing Settings.scaler (SPEC.md §3.10), from the dashboard's API or the
// command line on the server.

// scalerChange is cur with the fields of raw, a JSON object, or an inputError
// or conflictError.
func scalerChange(cur api.ScalerSettings, raw []byte) (api.ScalerSettings, error) {
	var sent map[string]json.RawMessage
	if json.Unmarshal(raw, &sent) != nil || len(sent) == 0 {
		return cur, inputErrorf("scaler must be a JSON object with at least one field")
	}
	next := cur
	// Lists are replaced, never merged into the stored ones.
	for key, list := range map[string]func(){
		"machines":    func() { next.Machines = nil },
		"hold_labels": func() { next.HoldLabels = nil },
		"min_on":      func() { next.MinOn = nil },
	} {
		// JSON decoding also matches case variants. Never decode an
		// incoming list into the backing array used to check widening.
		for field := range sent {
			if strings.EqualFold(field, key) {
				list()
				break
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a misspelt limit must not pass for a set one
	if err := dec.Decode(&next); err != nil {
		return cur, inputErrorf("scaler has an unknown field or a value of the wrong type")
	}
	// A mode alone is the way back: off, or to the dry run.
	if _, ok := sent["mode"]; ok {
		if _, ok := sent["stop_enabled"]; !ok {
			next.StopEnabled = false
		}
		if _, ok := sent["start_enabled"]; !ok {
			next.StartEnabled = false
		}
	}
	next, err := cleanScalerSettings(next)
	if err != nil {
		return cur, err
	}
	if next.Mode == api.ScalerOff && scalerLive(next) {
		return cur, inputErrorf("scaler can't start or stop machines with mode off: send mode dry_run")
	}
	return next, nil
}

// scalerLive: machines are really started or stopped.
func scalerLive(s api.ScalerSettings) bool { return s.StopEnabled || s.StartEnabled }

// scalerWidens: next acts where cur does not, on something else, or on more.
// That needs the password and every gate. Anything else does not, so that it
// works while Azure and GitHub are down: turning off, taking a machine off the
// list, lowering a number, one more hold label.
func scalerWidens(cur, next api.ScalerSettings) bool {
	if next.StopEnabled && !cur.StopEnabled || next.StartEnabled && !cur.StartEnabled {
		return true
	}
	if next.StartEnabled && next.GuardLeadS < cur.GuardLeadS {
		return true
	}
	return scalerLive(next) && (next.Azure != cur.Azure || next.Tag != cur.Tag || next.MaxOn > cur.MaxOn || next.MaxHeld > cur.MaxHeld ||
		slices.ContainsFunc(next.Machines, func(m api.ScalerMachine) bool { return otherVM(cur, m) || moreWakeLabels(cur, m) }) ||
		slices.ContainsFunc(cur.HoldLabels, func(l string) bool {
			return !slices.ContainsFunc(next.HoldLabels, func(n string) bool { return strings.EqualFold(n, l) })
		}))
}

// otherVM: m is not on cur's list, or with another azure_id.
func otherVM(cur api.ScalerSettings, m api.ScalerMachine) bool {
	return !slices.ContainsFunc(cur.Machines, func(c api.ScalerMachine) bool { return c.MachineID == m.MachineID && c.AzureID == m.AzureID })
}

// Sending the old machine list from a client unaware of the field also
// removes the restriction. Adding a restriction only narrows permission.
func moreWakeLabels(cur api.ScalerSettings, m api.ScalerMachine) bool {
	for _, old := range cur.Machines {
		if old.MachineID == m.MachineID && old.LinuxWakeLabels != nil {
			return m.LinuxWakeLabels == nil || slices.ContainsFunc(m.LinuxWakeLabels, func(l string) bool { return !slices.Contains(old.LinuxWakeLabels, l) })
		}
	}
	return false
}

func cleanScalerSettings(in api.ScalerSettings) (api.ScalerSettings, error) {
	if !slices.Contains([]string{api.ScalerOff, api.ScalerDryRun}, in.Mode) {
		return in, inputErrorf("scaler mode must be off or dry_run")
	}
	for _, f := range []struct {
		name      string
		v, lo, hi float64
	}{
		{"wait_s", float64(in.WaitS), 30, 21600},
		{"idle_s", float64(in.IdleS), 120, 86400},
		{"max_on", float64(in.MaxOn), 0, 200},
		{"step", float64(in.Step), 1, 20},
		{"assumed_start_s", float64(in.AssumedStart), 0, 3600},
		{"guard_lead_s", float64(in.GuardLeadS), 0, 72000},
		{"max_held", float64(in.MaxHeld), 1, 20},
		{"machines (their number)", float64(len(in.Machines)), 0, 200},
		{"hold_labels (their number)", float64(len(in.HoldLabels)), 0, 20},
		{"min_on (its number of entries)", float64(len(in.MinOn)), 0, 50},
	} {
		if !(f.v >= f.lo && f.v <= f.hi) {
			return in, inputErrorf("scaler %s must be %g–%g", f.name, f.lo, f.hi)
		}
	}
	if in.GuardLeadS != 0 && in.GuardLeadS < 2700 {
		return in, inputErrorf("scaler guard_lead_s must be 0 (not checked) or 2700–72000")
	}
	word := func(what, v string) (string, error) {
		v = strings.TrimSpace(v)
		if len(v) > 100 || strings.ContainsFunc(v, func(r rune) bool { return r <= ' ' || r == ',' || r == 0x7f }) {
			return v, inputErrorf("scaler %s must be at most 100 characters without spaces or commas", what)
		}
		return v, nil
	}
	labels := func(what string, in []string) ([]string, error) {
		out := []string{}
		for _, l := range in {
			l, err := word(what, l)
			if err != nil {
				return nil, err
			}
			if l == "" {
				return nil, inputErrorf("scaler %s has an empty label", what)
			}
			if !slices.ContainsFunc(out, func(x string) bool { return strings.EqualFold(x, l) }) {
				out = append(out, l)
			}
		}
		return out, nil
	}
	var err error
	if in.Tag, err = word("tag", in.Tag); err != nil {
		return in, err
	}
	for _, f := range []struct {
		name string
		v    *string
		path bool
	}{
		{"azure tenant_id", &in.Azure.TenantID, false}, {"azure client_id", &in.Azure.ClientID, false},
		{"azure cert_file", &in.Azure.CertFile, true}, {"azure key_file", &in.Azure.KeyFile, true},
	} {
		if *f.v = strings.TrimSpace(*f.v); *f.v == "" {
			continue
		}
		if f.path && (!filepath.IsAbs(*f.v) || len(*f.v) > 1000) {
			return in, inputErrorf("scaler %s must be the full path of a file on the server", f.name)
		}
		if !f.path && !azureUUID.MatchString(*f.v) {
			return in, inputErrorf("scaler %s must be an id such as 00000000-0000-0000-0000-000000000000", f.name)
		}
	}
	if in.HoldLabels, err = labels("hold_labels", in.HoldLabels); err != nil {
		return in, err
	}
	machines, seen := make([]api.ScalerMachine, 0, len(in.Machines)), map[string]bool{}
	for i, m := range in.Machines {
		if m.MachineID, err = word("machine_id", m.MachineID); err != nil {
			return in, err
		}
		if m.MachineID == "" || seen[m.MachineID] {
			return in, inputErrorf("scaler machine %d: machine_id is missing or listed twice", i+1)
		}
		seen[m.MachineID] = true
		if m.AzureID = strings.TrimSpace(m.AzureID); m.AzureID != "" {
			if key := strings.ToLower(m.AzureID); !isVMID(m.AzureID) || seen[key] {
				return in, inputErrorf("scaler machine %d: azure_id must be the full resource id of one VM, listed once", i+1)
			} else {
				seen[key] = true
			}
		}
		if m.Region, err = word("region", m.Region); err != nil {
			return in, err
		}
		if m.OS = strings.ToLower(strings.TrimSpace(m.OS)); !slices.Contains([]string{"", "linux", "windows", "macos"}, m.OS) {
			return in, inputErrorf("scaler machine %d: os must be linux, windows or macos", i+1)
		}
		if m.LinuxWakeLabels != nil {
			if m.OS != "linux" || len(m.LinuxWakeLabels) < 1 || len(m.LinuxWakeLabels) > 50 {
				return in, inputErrorf("scaler machine %d: linux_wake_labels needs os linux and 1–50 labels", i+1)
			}
			if m.LinuxWakeLabels, err = labels("linux_wake_labels", m.LinuxWakeLabels); err != nil {
				return in, err
			}
			for j, label := range m.LinuxWakeLabels {
				label = strings.ToLower(label)
				if !linuxWorkLabel(label) {
					return in, inputErrorf("scaler machine %d: use only ordinary work labels in linux_wake_labels", i+1)
				}
				m.LinuxWakeLabels[j] = label
			}
			slices.Sort(m.LinuxWakeLabels)
		}
		machines = append(machines, m)
	}
	in.Machines = machines
	minOn := make([]api.ScalerMinOn, 0, len(in.MinOn))
	for i, m := range in.MinOn {
		if m.Labels, err = labels("min_on", m.Labels); err != nil {
			return in, err
		}
		if len(m.Labels) == 0 || len(m.Labels) > 20 || m.On < 1 || m.On > 200 {
			return in, inputErrorf("scaler min_on %d needs 1–20 labels and on 1–200", i+1)
		}
		minOn = append(minOn, m)
	}
	in.MinOn = minOn
	return in, nil
}

var (
	azureUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	azureVMID = regexp.MustCompile(`^(?i:/subscriptions/)[0-9a-fA-F-]{36}(?i:/resourceGroups/)[A-Za-z0-9._()-]{1,90}(?i:/providers/Microsoft\.Compute/virtualMachines/)[A-Za-z0-9._-]{1,80}$`)
)

// isVMID: id is the resource id of a VM. Without case a letter outside ASCII can
// equal one of a fixed word: "ſ" is an s. Azure knows no such id.
func isVMID(id string) bool {
	return azureVMID.MatchString(id) && !strings.ContainsFunc(id, func(r rune) bool { return r > unicode.MaxASCII })
}

var (
	errScalerConfirm = errors.New("this change needs the admin password")
	errScalerChanged = &conflictError{"scaler_changed", "The settings changed meanwhile. Look at them and try again."}
)

// changeScaler applies raw to what is stored. Machines must exist. approved is
// the outcome that the password and the gates were checked for, nil for none.
func changeScaler(ctx context.Context, st *store.Store, passwordHash, actor string, now time.Time, raw []byte, approved *api.ScalerSettings) (out api.ScalerSettings, err error) {
	rows, err := st.ListMachines(ctx)
	if err != nil {
		return out, err
	}
	err = st.UpdateScalerSettings(ctx, passwordHash, actor, now, func(cur api.ScalerSettings, open []api.ScalerAction) (api.ScalerSettings, error) {
		next, err := scalerChange(cur, raw)
		if err != nil {
			return cur, err
		}
		for i, m := range next.Machines {
			// One that was removed from the fleet since blocks no other change.
			if !slices.ContainsFunc(rows, func(r store.MachineRow) bool { return r.ID == m.MachineID }) &&
				!slices.ContainsFunc(cur.Machines, func(c api.ScalerMachine) bool { return c.MachineID == m.MachineID }) {
				return cur, inputErrorf("scaler machine %d: no machine has this id", i+1)
			}
		}
		// A start or stop that was sent is looked up until it is over, by the id
		// it was sent with, also when its machine left the list. What it needs
		// can change only once it takes too long or Azure can't be read: then the
		// change may be the repair. Only what this change alters counts, against
		// what is stored: so one that turns off or tightens is never refused here.
		for _, a := range open {
			if a.Kind != api.ScalerAuto || a.Error != "" || slowAction(a, now) {
				continue
			}
			// The last look could not read the VM. That says nothing of the
			// action, so it opens only what can repair the read: the sign-in and
			// the VM's id.
			unread := a.StartReadError != nil && *a.StartReadError != ""
			if !unread && next.Azure != cur.Azure || slices.ContainsFunc(next.Machines, func(m api.ScalerMachine) bool {
				// Once removed, there is no earlier label list to prove
				// that re-entry is at least as restrictive.
				return m.MachineID == a.MachineID && (!unread && m.AzureID != a.AzureID && otherVM(cur, m) || moreWakeLabels(cur, m) ||
					!slices.ContainsFunc(cur.Machines, func(old api.ScalerMachine) bool { return old.MachineID == m.MachineID }))
			}) {
				return cur, &conflictError{"scaler_action_open", "A machine is being started or stopped. Turn starts and stops off, and change this when it is over."}
			}
		}
		out = next
		if scalerWidens(cur, next) {
			if approved == nil {
				return cur, errScalerConfirm
			}
			if !reflect.DeepEqual(*approved, next) {
				return cur, errScalerChanged
			}
		}
		return next, nil
	})
	return out, err
}

// patchScaler saves what needs no confirmation at once, without a look at Azure
// or GitHub: turning off works while they are down.
func (s *Server) patchScaler(w http.ResponseWriter, r *http.Request, raw []byte, password string) {
	ctx := r.Context()
	next, err := changeScaler(ctx, s.Store, "", store.ActorDashboard, s.Now(), raw, nil)
	if errors.Is(err, errScalerConfirm) {
		hash := s.confirmedPasswordHash(w, r, nil, func() string { return password }, "scaler settings")
		if hash == "" {
			return
		}
		if err = s.scalerGates(ctx, next); err == nil {
			_, err = changeScaler(ctx, s.Store, hash, store.ActorDashboard, s.Now(), raw, &next)
		}
	}
	var conflict *conflictError
	switch {
	case errors.Is(err, store.ErrHandsOff), errors.Is(err, store.ErrHandsOffRead):
		writeError(w, http.StatusConflict, "scaler_changed", "Check the owner's inventory and power handover on the server before turning this on.")
		return
	case errors.As(err, &conflict):
		writeError(w, http.StatusConflict, conflict.code, conflict.msg)
		return
	case errors.Is(err, store.ErrPasswordChanged):
		writeError(w, http.StatusUnauthorized, "unauthorized", "The admin password changed; sign in again.")
		return
	case err != nil:
		s.writeInputOrInternal(w, r, err)
		return
	}
	st, err := s.settings(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

const scalerUsage = "usage: agentsmith server scaler set [--data-dir DIR] < settings.json"

// scaler: `server scaler set`, which changes the fields of the JSON object on
// stdin. A running server takes them up at its next sync.
func (c *cli) scaler(args []string) error {
	if len(args) > 0 && args[0] == "handsoff" {
		return c.handsOff(args[1:])
	}
	if len(args) == 0 || args[0] != "set" {
		return cliutil.Usagef(scalerUsage)
	}
	fs := c.flagSet("scaler set")
	dataDir := fs.String("data-dir", "", "data directory")
	if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
		return c.parse(fs, args[1:])
	}
	pos, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) != 0 || c.stdinTTY() {
		return cliutil.Usagef(scalerUsage)
	}
	raw, err := c.readSecretStdin(maxJSONBody)
	if err != nil {
		return err
	}
	_, st, err := openAdmin(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	set, err := changeScaler(context.Background(), st, "", store.ActorCLI, time.Now(), []byte(raw), nil)
	if errors.Is(err, errScalerConfirm) {
		return errors.New("only the dashboard can turn starts or stops on, or, while they are on, add a machine, raise max_on, remove a hold label, widen start labels or change Azure or the tag. Turn them off first")
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Saved. Mode %s, machines: %d, at most on: %d.\n", set.Mode, len(set.Machines), set.MaxOn)
	return nil
}
