package server

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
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
func (s *Server) handsOffAlerts(ctx context.Context, set api.ScalerSettings, p store.HandsOffRecord, err error, private bool) []api.ScalerAlert {
	if err != nil {
		return []api.ScalerAlert{{Code: "hands_off", Severity: "warning", Text: "Cannot read the owner's inventory. No new starts or stops are allowed. Run handsoff show on the server and check open work before repair."}}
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
	var last scalerLast
	if _, err := s.Store.ScalerState(ctx, &last); err != nil || last.HandsOffVersion != p.Version || set.Mode == api.ScalerOff || last.Stale || store.ReadTooOld(last.At, s.Now(), store.QueueStaleAfter) {
		last.Excluded = nil
	}
	var out []api.ScalerAlert
	if private && p.Controller == "owner" {
		out = append(out, api.ScalerAlert{Code: "hands_off", Severity: "info", Text: "The owner still controls power. Only dry runs are available."})
	}
	for _, m := range set.Machines {
		r, why := p.Rule(m.MachineID, m.AzureID, false)
		idle := max(set.IdleS, r.IdleS)
		a := api.ScalerAlert{Code: "hands_off", MachineID: m.MachineID, Machine: names[m.MachineID], Severity: "info"}
		if a.Machine == "" {
			a.Machine = "Removed machine"
		}
		if routes := last.Excluded[m.MachineID]; len(routes) > 0 && why != "" {
			cause := why
			if r.HandsOff && !private {
				cause = "the owner set this machine aside"
			}
			for _, route := range routes {
				out = append(out, api.ScalerAlert{Code: "hands_off_wait", Severity: "warning", MachineID: a.MachineID, Machine: a.Machine, Requires: route, Text: fmt.Sprintf("Job waiting for %s. No other matching machine is available because %s.", route, cause)})
			}
		}
		switch {
		case r.MachineID == "":
			a.Severity = "warning"
			a.Text = "Left alone because " + why + "."
			out = append(out, a)
			continue
		case r.HandsOff:
			since := store.Time(p.Since[m.MachineID])
			age := max(0, s.Now().Sub(since))
			a.Since = &since
			a.Text = fmt.Sprintf("Set aside %s ago. ", humanDur(age))
			if private {
				a.Text = fmt.Sprintf("Set aside %s ago (%s). ", humanDur(age), r.Reason)
			}
			if !r.ShutdownProtected {
				a.Severity = "warning"
				a.Text += "Independent shutdown protection is missing. "
			}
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
		if private {
			wait := fmt.Sprintf("%d seconds", idle)
			if idle%60 == 0 {
				wait = fmt.Sprintf("%d min", idle/60)
			}
			a.Text += "Idle wait is " + wait + "."
		}
		if private || a.Severity == "warning" {
			a.Text = strings.TrimSpace(a.Text)
			out = append(out, a)
		}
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

const handsOffUsage = "usage: agentsmith server scaler handsoff show | set | repair | settle-start [--data-dir DIR]"

func (c *cli) handsOff(args []string) error {
	if len(args) == 0 {
		return cliutil.Usagef(handsOffUsage)
	}
	command := args[0]
	fs := c.flagSet("scaler handsoff " + command)
	dir := fs.String("data-dir", "", "data directory")
	var apply, drop, attested bool
	var version int64
	var request string
	var wait time.Duration
	if command != "show" {
		fs.BoolVar(&apply, "apply", false, "commit the change")
	}
	switch command {
	case "set":
		fs.BoolVar(&drop, "allow-drop", false, "allow removal of machine and VM pairs")
		fs.DurationVar(&wait, "wait", 0, "after applying, wait this long for exclusions to clear")
	case "repair":
		fs.Int64Var(&version, "version", 0, "version from handsoff show")
	case "settle-start":
		fs.StringVar(&request, "request-id", "", "request from handsoff show")
		fs.BoolVar(&attested, "confirm-failed", false, "I verified in Azure that this request failed")
	case "show":
	default:
		return cliutil.Usagef(handsOffUsage)
	}
	if err := c.parse(fs, args[1:]); err != nil {
		return err
	}
	supplied := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "wait" {
			supplied = true
		}
	})
	if fs.NArg() != 0 || supplied && (wait <= 0 || !apply) || command == "set" && c.stdinTTY() || command == "repair" && version <= 0 || command == "settle-start" && (!attested || request == "") {
		return cliutil.Usagef(handsOffUsage)
	}
	ctx := context.Background()
	st, err := openDrainAdmin(*dir)
	if err != nil {
		return err
	}
	defer st.Close()
	output := json.NewEncoder(c.stdout)
	switch command {
	case "repair":
		out, err := st.RepairHandsOff(ctx, version, apply, c.clockNow())
		if err != nil {
			return err
		}
		return output.Encode(out)
	case "settle-start":
		set, err := st.ScalerSettings(ctx)
		if err != nil {
			return err
		}
		power, err := newMachinePower(set.Azure)
		if err != nil {
			return errors.New("cannot read Azure with the configured sign-in")
		}
		if err := settleStart(ctx, st, power, request, c.clockNow(), apply); err != nil {
			return err
		}
		return output.Encode(map[string]any{"request_id": request, "outcome": "failed", "applied": apply})
	}
	before, err := st.ReadHandsOff(ctx)
	if command == "show" && (err == nil || before.Unreadable) {
		return errors.Join(err, output.Encode(before))
	}
	if err != nil {
		return err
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
	if err := st.PreviewHandsOff(ctx, next, drop, c.clockNow()); err != nil {
		return err
	}
	// Keep the machine-readable receipt on stdout separate from the diff.
	diff := json.NewEncoder(c.stderr)
	changes := func(a, b store.HandsOff) []store.Restriction {
		out := []store.Restriction{}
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
	if !apply {
		return nil
	}
	after, err := st.SetHandsOff(ctx, next, drop, c.clockNow())
	if err != nil {
		return err
	}
	if err := output.Encode(after); err != nil {
		return err
	}
	if wait == 0 {
		return nil
	}
	return waitHandsOff(st, after, wait, output)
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
			if current.Status[i].State == "blocked" {
				return errors.New("maintenance is blocked: " + current.Status[i].BlockedBy)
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
