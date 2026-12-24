package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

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
		if _, ok := sent[key]; ok {
			list()
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a misspelt limit must not pass for a set one
	if err := dec.Decode(&next); err != nil {
		return cur, inputErrorf("scaler has an unknown field or a value of the wrong type")
	}
	next, err := cleanScalerSettings(next)
	if err != nil {
		return cur, err
	}
	// The one place that keeps the real thing from being turned on.
	if next.Mode == "on" || next.StopEnabled || next.StartEnabled {
		return cur, &conflictError{"scaler_unavailable", "This version can only show what it would start and stop (dry run)."}
	}
	return next, nil
}

func cleanScalerSettings(in api.ScalerSettings) (api.ScalerSettings, error) {
	if !slices.Contains([]string{api.ScalerOff, api.ScalerDryRun, "on"}, in.Mode) {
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
		{"machines (their number)", float64(len(in.Machines)), 0, 200},
		{"hold_labels (their number)", float64(len(in.HoldLabels)), 0, 20},
		{"min_on (its number of entries)", float64(len(in.MinOn)), 0, 50},
	} {
		if !(f.v >= f.lo && f.v <= f.hi) {
			return in, inputErrorf("scaler %s must be %g–%g", f.name, f.lo, f.hi)
		}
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
		if m.Region, err = word("region", m.Region); err != nil {
			return in, err
		}
		if m.OS = strings.ToLower(strings.TrimSpace(m.OS)); !slices.Contains([]string{"", "linux", "windows", "macos"}, m.OS) {
			return in, inputErrorf("scaler machine %d: os must be linux, windows or macos", i+1)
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

// changeScaler applies raw to what is stored. Machines must exist.
func changeScaler(ctx context.Context, st *store.Store, actor string, now time.Time, raw []byte) (out api.ScalerSettings, err error) {
	rows, err := st.ListMachines(ctx)
	if err != nil {
		return out, err
	}
	err = st.UpdateScalerSettings(ctx, actor, now, func(cur api.ScalerSettings) (api.ScalerSettings, error) {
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
		out = next
		return next, nil
	})
	return out, err
}

func (s *Server) patchScaler(w http.ResponseWriter, r *http.Request, raw []byte) {
	_, err := changeScaler(r.Context(), s.Store, store.ActorDashboard, s.Now(), raw)
	var conflict *conflictError
	if errors.As(err, &conflict) {
		writeError(w, http.StatusConflict, conflict.code, conflict.msg)
		return
	}
	if err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	st, err := s.settings(r.Context())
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
	set, err := changeScaler(context.Background(), st, store.ActorCLI, time.Now(), []byte(raw))
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Saved. Mode %s, machines: %d, at most on: %d.\n", set.Mode, len(set.Machines), set.MaxOn)
	return nil
}
