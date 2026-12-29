package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The settings card already displays server messages. Keep private owner
// reasons off the public overview and out of MCP.
func (s *Server) handsOffAlerts(ctx context.Context, set api.ScalerSettings, p store.HandsOffRecord, err error, private bool) []api.ScalerAlert {
	if err != nil {
		unjudged(ctx, "hands_off_wait", "")
		return []api.ScalerAlert{{Code: "hands_off", Severity: "warning", Text: "Cannot read the owner's inventory. No new starts or stops are allowed. Run handsoff show on the server and check open work before repair."}}
	}
	if p.Version == 0 {
		return nil
	}
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		unjudged(ctx, "hands_off_wait", "")
		return []api.ScalerAlert{{Code: "hands_off", Severity: "warning", Text: "Cannot show the machines covered by the owner's inventory."}}
	}
	names := make(map[string]string, len(machines))
	for _, m := range machines {
		names[m.ID] = m.DisplayName
	}
	var last scalerLast
	if _, err := s.Store.ScalerState(ctx, &last); err != nil || last.HandsOffVersion != p.Version || set.Mode == api.ScalerOff || last.Stale || store.ReadTooOld(last.At, s.Now(), store.QueueStaleAfter) {
		last.Excluded = nil
		if set.Mode != api.ScalerOff { // off: nothing starts by itself, so nothing waits for that
			unjudged(ctx, "hands_off_wait", "")
		}
	}
	var out []api.ScalerAlert
	releases, releaseErr := s.Store.EmergencyReleases(ctx, s.Now().Add(-24*time.Hour))
	if releaseErr != nil {
		out = append(out, api.ScalerAlert{Code: "hands_off", Severity: "warning", Text: "Cannot check emergency releases. Verify the owner's audit."})
	}
	var ids []string
	for _, r := range releases {
		ids = append(ids, r.MachineID)
	}
	for _, m := range set.Machines {
		ids = append(ids, m.MachineID)
	}
	removed, err := s.removedMachines(ctx, names, ids)
	if err != nil {
		s.Log.Warn("could not read the names of removed machines", "err", err)
	}
	for _, r := range releases {
		since := store.Time(r.EndedAt)
		name := cmp.Or(names[r.MachineID], removed[r.MachineID], "Removed machine")
		out = append(out, api.ScalerAlert{Code: "hands_off", EventID: r.ExclusionID, Severity: "warning", MachineID: r.MachineID, Machine: name, Since: &since, Text: "Emergency release ended an exclusion. Check the owner's audit before maintenance."})
	}
	if private && p.Controller == "owner" {
		out = append(out, api.ScalerAlert{Code: "hands_off", Severity: "info", Text: "The owner still controls power. Only dry runs are available."})
	}
	for _, m := range set.Machines {
		r, why := p.Rule(m.MachineID, m.AzureID, false)
		idle := max(set.IdleS, r.IdleS)
		a := api.ScalerAlert{Code: "hands_off", MachineID: m.MachineID, Machine: cmp.Or(names[m.MachineID], removed[m.MachineID], "Removed machine"), Severity: "info"}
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
			// An emergency release of this very exclusion uses the bare id.
			a.EventID = "active-" + p.ActiveIDs[m.MachineID]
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
