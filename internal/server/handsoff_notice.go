package server

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

const newExclusion = "hands_off_new"

// Settings alone gets the reported account, reason and outcome. Never
// derive the public text by stripping fields out of the private one.
func noticeText(n store.ExclusionNotice, at time.Time) string {
	account := "Reported account “" + n.Name + "”"
	if n.Name == "" {
		account = "Reported origin is an unknown account"
		if n.UID >= 0 {
			account = fmt.Sprintf("Reported uid %d", n.UID)
		}
	}
	if n.UID >= 0 && n.UID == int64(os.Geteuid()) {
		account += " (server account, no other caller reported)"
	}
	verb := "added"
	if n.Repair {
		verb = "added by repair"
	}
	state := "Active"
	if n.Ended {
		state = "Ended"
	}
	return fmt.Sprintf("Hands-off exclusion %s on %s. %s. Reason “%s”. %s.",
		verb, at.UTC().Format("2 Jan 2006 15:04:05 UTC"), account, n.Reason, state)
}

// Independent of the inventory, the roster and the switches. A notice can
// outlive the machine. Keep its identity even if the name is unavailable.
func (s *Server) exclusionAlerts(ctx context.Context, now time.Time, private bool) []api.ScalerAlert {
	rows, err := s.Store.ExclusionNotices(ctx, now.Add(-7*24*time.Hour))
	if err != nil {
		return []api.ScalerAlert{{Code: newExclusion, Severity: "warning", Text: "Cannot read recent hands-off exclusions. Check the owner's audit."}}
	}
	if len(rows) == 0 {
		return nil
	}
	names := make(map[string]string)
	var ids []string
	for _, n := range rows {
		ids = append(ids, n.MachineID)
	}
	machines, err := s.Store.ListMachines(ctx)
	for _, m := range machines {
		names[m.ID] = m.DisplayName
	}
	var removed map[string]string
	if err == nil {
		removed, err = s.removedMachines(ctx, names, ids)
	}
	out := make([]api.ScalerAlert, 0, len(rows))
	for _, n := range rows {
		at := store.Time(n.Recorded)
		name := cmp.Or(names[n.MachineID], removed[n.MachineID])
		if name == "" && err != nil {
			name = n.MachineID // it isn't known that it has none
		}
		name = cmp.Or(name, "Removed machine")
		text := "A hands-off exclusion was added. Check Settings for details."
		if private {
			text = noticeText(n, at)
		}
		out = append(out, api.ScalerAlert{Code: newExclusion, Severity: "warning", EventID: n.ID, MachineID: n.MachineID, Machine: name, Since: &at, Text: text})
	}
	return out
}
