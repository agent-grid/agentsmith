package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The settings card already displays server messages. Keep private owner
// reasons off the public overview and out of MCP.
func (s *Server) handsOffAlerts(ctx context.Context, set api.ScalerSettings) []api.ScalerAlert {
	p, err := s.Store.HandsOff(ctx)
	if err != nil {
		return []api.ScalerAlert{{Code: "hands_off", Severity: "warning", Text: "Cannot read the owner's inventory. No new starts or stops are allowed."}}
	}
	if p.Version == 0 {
		return nil
	}
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return []api.ScalerAlert{{Code: "hands_off", Severity: "warning", Text: "Cannot show the machines covered by the owner's inventory."}}
	}
	names := make(map[string]string, len(machines))
	for _, m := range machines {
		names[m.ID] = m.DisplayName
	}
	var out []api.ScalerAlert
	if p.Controller == "owner" {
		out = append(out, api.ScalerAlert{Code: "hands_off", Severity: "info", Text: "The owner still controls power. Only dry runs are available."})
	}
	for _, m := range set.Machines {
		r, why := p.Rule(m.MachineID, m.AzureID, false)
		idle := max(set.IdleS, r.IdleS)
		a := api.ScalerAlert{Code: "hands_off", MachineID: m.MachineID, Machine: names[m.MachineID], Severity: "info"}
		if a.Machine == "" {
			a.Machine = "Removed machine"
		}
		switch {
		case r.HandsOff:
			since := store.Time(p.Since[m.MachineID])
			age := max(0, s.Now().Sub(since))
			a.Since = &since
			a.Text = fmt.Sprintf("Set aside for %s (%s). ", humanDur(age), r.Reason)
			if age >= 24*time.Hour {
				a.Severity = "warning"
				a.Text += "Check whether this exclusion is still needed. "
			}
		case why != "":
			a.Severity = "warning"
			a.Text = fmt.Sprintf("Left alone because %s. ", why)
		case idle == set.IdleS:
			continue
		}
		a.Text += fmt.Sprintf("Idle wait is %d seconds.", idle)
		out = append(out, a)
	}
	return out
}

// plain json.Unmarshal would allow missing, null and repeated restrictions,
// including a second hands_off that silently overrides the first.
func inventory(raw string) (store.HandsOff, error) {
	var p store.HandsOff
	d := json.NewDecoder(strings.NewReader(raw))
	bad := errors.New("expected a complete inventory with each field present exactly once")
	object := func(fields map[string]any) error {
		if t, _ := d.Token(); t != json.Delim('{') {
			return bad
		}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return bad
			}
			name, _ := key.(string)
			dst, ok := fields[name]
			if !ok {
				return bad
			}
			delete(fields, name)
			if fn, ok := dst.(func() error); ok {
				if err := fn(); err != nil {
					return err
				}
			} else {
				var v json.RawMessage
				if d.Decode(&v) != nil || string(v) == "null" || json.Unmarshal(v, dst) != nil {
					return bad
				}
			}
		}
		if t, _ := d.Token(); t != json.Delim('}') || len(fields) != 0 {
			return bad
		}
		return nil
	}
	machines := func() error {
		if t, _ := d.Token(); t != json.Delim('[') {
			return bad
		}
		p.Machines = []store.Restriction{}
		for d.More() {
			var m store.Restriction
			if object(map[string]any{"machine_id": &m.MachineID, "azure_id": &m.AzureID, "hands_off": &m.HandsOff, "reason": &m.Reason, "idle_s": &m.IdleS, "shutdown_protected": &m.ShutdownProtected}) != nil {
				return bad
			}
			p.Machines = append(p.Machines, m)
		}
		if t, _ := d.Token(); t != json.Delim(']') {
			return bad
		}
		return nil
	}
	if object(map[string]any{"controller": &p.Controller, "version": &p.Version, "machines": machines}) != nil {
		return p, bad
	}
	if _, err := d.Token(); err != io.EOF {
		return p, bad
	}
	return p, nil
}

const handsOffUsage = "usage: agentsmith server scaler handsoff show | set [--apply] [--allow-drop] [--wait DURATION] [--data-dir DIR]"

func (c *cli) handsOff(args []string) error {
	if len(args) == 0 || args[0] != "set" && args[0] != "show" {
		return cliutil.Usagef(handsOffUsage)
	}
	fs := c.flagSet("scaler handsoff " + args[0])
	dir := fs.String("data-dir", "", "data directory")
	apply := fs.Bool("apply", false, "publish the inventory after showing changes")
	drop := fs.Bool("allow-drop", false, "allow removal of machine and VM pairs")
	wait := fs.Duration("wait", 0, "after applying, wait this long for exclusions to clear")
	if err := c.parse(fs, args[1:]); err != nil {
		return err
	}
	show := args[0] == "show"
	if fs.NArg() != 0 || *wait < 0 || *wait > 0 && !*apply || show && (*apply || *drop) || !show && c.stdinTTY() {
		return cliutil.Usagef(handsOffUsage)
	}
	ctx := context.Background()
	st, err := openDrainAdmin(*dir)
	if err != nil {
		return err
	}
	defer st.Close()
	before, err := st.ReadHandsOff(ctx)
	if err != nil {
		return err
	}
	output := json.NewEncoder(c.stdout)
	if show {
		return output.Encode(before)
	}
	raw, err := c.readSecretStdin(1 << 20)
	if err != nil {
		return err
	}
	next, err := inventory(raw)
	if err != nil {
		return err
	}
	if before.Version != next.Version {
		return store.ErrHandsOffVersion
	}
	if err := st.PreviewHandsOff(ctx, next, *drop, c.clockNow()); err != nil {
		return err
	}
	// Keep the machine-readable receipt on stdout separate from the diff.
	diff := json.NewEncoder(c.stderr)
	changes := func(a, b store.HandsOff) []store.Restriction {
		var out []store.Restriction
		for _, m := range a.Machines {
			if !slices.Contains(b.Machines, m) {
				out = append(out, m)
			}
		}
		return out
	}
	if err := diff.Encode(map[string]any{"version": before.Version, "from": before.Controller, "to": next.Controller, "remove": changes(before.HandsOff, next), "add": changes(next, before.HandsOff)}); err != nil {
		return err
	}
	if !*apply {
		return nil
	}
	after, err := st.SetHandsOff(ctx, next, *drop, c.clockNow())
	if err != nil {
		return err
	}
	if err := output.Encode(after); err != nil {
		return err
	}
	if *wait == 0 {
		return nil
	}
	return waitHandsOff(st, after, *wait, output)
}

func waitHandsOff(st *store.Store, initial store.HandsOffStatus, limit time.Duration, out *json.Encoder) error {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	current := initial
	for {
		pending := false
		for _, m := range initial.Machines {
			if !m.HandsOff {
				continue
			}
			i := slices.IndexFunc(current.Status, func(s store.Protection) bool { return s.MachineID == m.MachineID && s.AzureID == m.AzureID })
			if i < 0 {
				return errors.New("protected pair is no longer listed")
			}
			pending = pending || current.Status[i].State != "protected_clear"
		}
		if !pending {
			return nil
		}
		select {
		case <-ctx.Done():
			return cliutil.Errorf(3, "wait timed out after commit, check handsoff show before touching the machine")
		case <-tick.C:
			var err error
			previous := current
			current, err = st.ReadHandsOff(ctx)
			if ctx.Err() != nil {
				return cliutil.Errorf(3, "wait timed out after commit, check handsoff show before touching the machine")
			}
			if err != nil {
				return err
			}
			if current.Version != initial.Version {
				return store.ErrHandsOffVersion
			}
			if !slices.EqualFunc(previous.Status, current.Status, func(a, b store.Protection) bool {
				return a.MachineID == b.MachineID && a.AzureID == b.AzureID && a.State == b.State && slices.Equal(a.Open, b.Open)
			}) {
				if err := out.Encode(current); err != nil {
					return err
				}
			}
		}
	}
}
