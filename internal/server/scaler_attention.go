package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

// What needs a person in the start and stop of machines (SPEC.md §3.10). One
// list for the settings card (ScalerStatus), the Overview and MCP. The card also
// shows notes of severity info, such as making_room, which scalerAlerts leaves
// out for the other two: nobody has to do anything.

const (
	scalerAlertKept = 24 * time.Hour   // a failure or a lost job
	scalerOdd       = 10 * time.Minute // a machine can't be read for so long
	scalerUnsent    = 3 * time.Minute  // a stop that is due and not sent
	scalerBlind     = 10 * time.Minute // what waits is not known for so long
	scalerHeld      = 5 * time.Minute  // starts wait for a request for so long
	scalerCertEnds  = 14 * 24 * time.Hour
	scalerAlertRows = 500
	lastOnBudget    = "last_on_budget"
)

// cantRead are the refusals that keep a machine from ever being started or
// stopped while they last, and what they say.
var cantRead = map[string]string{
	scaler.BusyUnknown:   "GitHub or its agent can't say whether it works",
	scaler.PowerUnknown:  "nobody can say whether it is on",
	scaler.OffersUnknown: "GitHub's labels can't be read",
	refusedAzure:         "Azure can't read it",
	refusedGitHub:        "GitHub can't be read right before",
	refusedLogin:         "GitHub is read with a personal login",
	refusedTag:           "it lacks the tag in Azure",
}

// azureSilent: code says nothing about what was asked for.
func azureSilent(code string) bool {
	return code == azureUnavailable || code == azureRateLimited
}

func (s *Server) scalerAlerts(ctx context.Context, now time.Time) ([]api.ScalerAlert, error) {
	// Routine progress belongs only on the scaler settings card. Overview
	// and MCP share the list of things that need a person.
	messages, err := s.scalerMessages(ctx, now)
	if err != nil {
		return nil, err
	}
	messages = slices.DeleteFunc(messages, func(a api.ScalerAlert) bool { return a.Severity == mcp.SeverityInfo })
	untaken, err := s.notTakenAlerts(ctx, now)
	if err != nil {
		return nil, err
	}
	messages = append(messages, untaken...)
	messages = append(messages, s.exclusionAlerts(ctx, now, false)...)
	owner, readErr := s.Store.HandsOff(ctx)
	if readErr == nil && owner.Version == 0 {
		return messages, nil
	}
	set, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return nil, err
	}
	return append(messages, s.handsOffAlerts(ctx, set, owner, readErr, false)...), nil
}

// startPowerText warns of a start whose VM is stopped or unknown since took.
// polled: only the start was checked since that reading; failed: and Azure did
// not answer that.
func startPowerText(power, took string, polled, failed bool) string {
	text := "VM power unknown for %s. Restore read access and check Azure before settling. It still counts toward cost and quota."
	switch stopped := power == string(vmStopped); {
	case stopped && polled && failed:
		text = "VM stopped at last read, first seen so %s ago. Restore read access. If still so, deallocate and settle to stop costs."
	case stopped && polled:
		text = "VM stopped at its last read, first seen so %s ago. Not read since. If still so, deallocate and settle to stop costs."
	case stopped:
		text = "VM stopped but allocated at last check. First seen %s ago. Check for work, then deallocate and settle to stop costs."
	case polled && !failed:
		text = "VM power unknown for %s, and not read again since. Check it in Azure before settling. It may still cost."
	}
	return fmt.Sprintf(text, took)
}

// removedMachines is what an alert calls those of ids that are not among names.
func (s *Server) removedMachines(ctx context.Context, names map[string]string, ids []string) (map[string]string, error) {
	left, err := s.Store.RemovedMachines(ctx, slices.DeleteFunc(ids, func(id string) bool { return names[id] != "" }))
	out := map[string]string{}
	for id, m := range left {
		if m.Name != "" {
			out[id] = m.Name + " (removed)"
		}
	}
	return out, err
}

func (s *Server) scalerMessages(ctx context.Context, now time.Time) ([]api.ScalerAlert, error) {
	set, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.Store.ScalerActions(ctx, scalerAlertRows)
	if err != nil {
		return nil, err
	}
	// One that was under way for long may be older than those.
	open, err := s.Store.OpenScalerActions(ctx, now.Add(-scalerAlertKept))
	if err != nil {
		return nil, err
	}
	for _, a := range slices.Backward(open) {
		if !slices.ContainsFunc(rows, func(r api.ScalerAction) bool { return r.ID == a.ID }) {
			rows = append(rows, a)
		}
	}
	holds, err := s.Store.ScalerHolds(ctx)
	if err != nil {
		return nil, err
	}
	live := scalerLive(set)
	if !live && set.GuardLeadS == 0 && len(set.Machines) == 0 && len(holds) == 0 && !slices.ContainsFunc(rows, func(a api.ScalerAction) bool { return a.Kind == api.ScalerAuto }) {
		return nil, nil
	}
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, m := range machines {
		names[m.ID] = m.DisplayName
	}
	var ids []string
	for _, a := range rows {
		ids = append(ids, a.MachineID)
	}
	for _, m := range set.Machines {
		ids = append(ids, m.MachineID)
	}
	for _, h := range holds {
		ids = append(ids, h.MachineID)
	}
	removed, err := s.removedMachines(ctx, names, ids)
	if err != nil {
		return nil, err
	}
	var out []api.ScalerAlert
	var action int64 // that the alerts are about now
	add := func(code, severity, machine string, since *time.Time, format string, args ...any) {
		out = append(out, api.ScalerAlert{ActionID: action, Code: code, Severity: severity, MachineID: machine, Machine: cmp.Or(names[machine], removed[machine]), Since: since, Text: fmt.Sprintf(format, args...)})
	}
	name := func(id string) string {
		return cmp.Or(names[id], removed[id], "a removed machine")
	}
	signIn := false
	roomReserve := map[string]bool{}
	newest := map[string]bool{} // machines whose newest real row was seen
	for _, a := range rows {
		if a.Kind != api.ScalerAuto || a.Stage == "" {
			continue
		}
		action = a.ID
		ended := a.EndedAt != nil && now.Sub(*a.EndedAt) < scalerAlertKept
		if ended && a.LostJob != "" {
			add("job_lost", mcp.SeverityCritical, a.MachineID, a.EndedAt, "A job was lost at a stop: GitHub gave %s job %s as it was being stopped. Run it again.", name(a.MachineID), a.LostJob)
		}
		if newest[a.MachineID] || a.Action == "start" && a.StartState == store.StartUnsent {
			continue // one that never went out changed nothing at the machine
		}
		newest[a.MachineID] = true
		// A VM read can fail or recover while a start refusal stays on record.
		// For an operation-only poll or an older row, use the action's code.
		code := a.Error
		if a.StartReadError != nil {
			code = *a.StartReadError
		}
		signIn = signIn || a.EndedAt == nil && code == azureCredential
		// Azure has not said how it ended, whatever the alert calls it meanwhile.
		if a.EndedAt == nil && (a.Action == "stop" || a.Stage != store.ScalerConfirmed || startPowerBlocked(a)) {
			unjudged(ctx, "start_unresolved", a.MachineID)
			unjudged(ctx, "stop_slow", a.MachineID)
		}
		if roomStop(&a) && (a.EndedAt == nil || ended && a.Ended == scaler.EndOff && recent(now, *a.EndedAt)) {
			limit := "the machine limit"
			if a.Detail == scaler.MaxUSD {
				limit = "the cost of reserving one more hour"
				if a.EndedAt == nil {
					roomReserve[a.Requires] = true
					unjudged(ctx, "limit_reached", "") // the job still waits
				}
			}
			progress := "It still counts until Azure confirms it is off."
			if ended {
				progress = "Azure confirmed it is off. The next start still needs room under both limits."
			}
			add("making_room", mcp.SeverityInfo, a.MachineID, a.SentAt,
				"Job %s could not start because of %s. A stop was requested for %s because it could run none of the waiting jobs. %s", a.Demand[0], limit, name(a.MachineID), progress)
		}
		if a.Action == "start" && a.EndedAt == nil && a.StartPowerSince > 0 {
			since := store.Time(a.StartPowerSince)
			took := humanDur(max(0, now.Sub(since)))
			switch a.StartPower {
			case string(vmStopped), string(vmUnknown):
				// A check of the Azure operation alone says nothing of the VM: the
				// reading is then older than the last check.
				add("start_unresolved", mcp.SeverityWarning, a.MachineID, &since, "%s", startPowerText(a.StartPower, took, a.StartReadError == nil, a.Error != "" && a.StartState != store.StartFailed))
				continue
			case string(vmStarting), string(vmStopping):
				// Even with scaling off, closeStarts keeps following these
				// VMs. A change of direction must not reset the deadline.
				if startPowerBlocked(a) && now.Sub(*a.ConfirmedAt) >= store.StartWarning {
					add("start_unresolved", mcp.SeverityWarning, a.MachineID, &since, "VM %s for %s after a confirmed start. Check the VM and activity log in Azure. It counts toward cost and quota.", a.StartPower, took)
					continue
				}
			}
		}
		switch {
		case ended && a.Ended == scaler.EndFailed:
			why := ""
			if a.Error == scaler.EndMissing {
				add("no_effect", mcp.SeverityWarning, a.MachineID, a.EndedAt, "%s started, but two checks at least a minute apart found no runner for the waiting job. Each job is limited to one replacement.", name(a.MachineID))
				continue
			}
			if a.Error == refusedFellBack {
				add("no_effect", mcp.SeverityWarning, a.MachineID, a.EndedAt, "%s was started, and Azure turned it off again. It may have no room for it. It is left alone for an hour.", name(a.MachineID))
				continue
			}
			if a.Error == refusedTurnedOff {
				add("no_effect", mcp.SeverityWarning, a.MachineID, a.EndedAt, "%s was started, and was turned off again before a runner of it came online. It is left alone for an hour.", name(a.MachineID))
				continue
			}
			if a.Stage == store.ScalerConfirmed { // a start: only that can be confirmed and fail
				add("no_effect", mcp.SeverityWarning, a.MachineID, a.EndedAt, "%s started, but the expected runner did not come online. It is left alone for an hour.", name(a.MachineID))
				continue
			}
			if a.Error == store.StopOperationFailed {
				add("no_effect", mcp.SeverityWarning, a.MachineID, a.EndedAt, "Azure accepted the stop of %s and did not finish it. The machine may be partly off: check the VM in Azure. It is left alone for an hour.", name(a.MachineID))
				continue
			}
			if a.Action == "stop" && a.Error == azureForbidden {
				add("no_effect", mcp.SeverityWarning, a.MachineID, a.EndedAt, "Azure does not allow the dashboard to stop %s. Check that its role has the right Microsoft.Compute/virtualMachines/deallocate/action on this VM. The machine stays on. It is left alone for an hour.", name(a.MachineID))
				continue
			}
			if a.Action == "stop" && a.Error == azureLocked {
				add("no_effect", mcp.SeverityWarning, a.MachineID, a.EndedAt, "Azure refused to stop %s: a read-only lock (ScopeLocked) is on the VM, its resource group or the subscription. The machine stays on. It is left alone for an hour.", name(a.MachineID))
				continue
			}
			if a.Error != "" {
				why = " (" + a.Error + ")"
			}
			add("no_effect", mcp.SeverityWarning, a.MachineID, a.EndedAt, "The %s of %s had no effect%s. It is left alone for an hour.", a.Action, name(a.MachineID), why)
		case ended && a.Ended == scaler.EndOn && a.Error == scaler.ErrShort:
			add(scaler.ErrShort, mcp.SeverityWarning, a.MachineID, a.EndedAt, "%s started, but ten minutes later it had no free runner for every job it was started for. Another machine may start for the rest.", name(a.MachineID))
		case ended && a.Ended == scaler.EndGone:
			add("vm_gone", mcp.SeverityWarning, a.MachineID, a.EndedAt, "Azure has no VM under the id of %s: the %s was given up, and it counts as off. Take it off the list, or correct its Azure id.", name(a.MachineID), a.Action)
		case a.Stage == store.ScalerConfirmed && set.Mode == api.ScalerOff: // other confirmed starts close without a decision
		case a.EndedAt == nil && slowAction(a, now): // it stays open, and is looked at until Azure says how it ended
			took, code, why := humanDur(now.Sub(*a.SentAt)), "start_slow", ""
			if a.Action == "stop" {
				code = "stop_slow"
			}
			if a.Error != "" {
				why = " (" + a.Error + ")"
			}
			switch {
			case a.RequestID != "" && a.Action == "start" && a.Stage != store.ScalerConfirmed && now.Sub(*a.SentAt) >= store.StartWarning:
				add("start_unresolved", mcp.SeverityWarning, a.MachineID, a.SentAt, "Start unresolved for %s (%s). Check it in Azure with the ID from handsoff show. It still counts as on.", took, a.StartState)
			case a.Stage == store.ScalerConfirmed:
				add(code, mcp.SeverityWarning, a.MachineID, a.SentAt, "%s started %s ago, and not every runner it was started for is known to be back. Azure has it on, and it costs money.", name(a.MachineID), took)
			case a.Stage == store.ScalerStarting:
				add(code, mcp.SeverityWarning, a.MachineID, a.SentAt, "%s has been starting for %s%s.", name(a.MachineID), took, why)
			case a.Stage == store.ScalerStopping:
				add(code, mcp.SeverityWarning, a.MachineID, a.SentAt, "%s has been stopping for %s. Azure still counts it%s.", name(a.MachineID), took, why)
			case a.Action == "stop":
				add(code, mcp.SeverityWarning, a.MachineID, a.SentAt, "Azure was asked to stop %s %s ago and has not said what became of it%s. It counts as on. A stop is never sent twice: check the VM in Azure and deallocate it there if it still runs. Shutting it down is not enough.", name(a.MachineID), took, why)
			default:
				add(code, mcp.SeverityWarning, a.MachineID, a.SentAt, "Azure was asked to %s %s %s ago and has not said what became of it%s. It counts as on.", a.Action, name(a.MachineID), took, why)
			}
		}
	}
	action = 0
	for _, h := range holds {
		if late := now.Sub(h.PhaseAt); h.Phase == store.HoldRelease && late >= holdBackLate {
			add("labels_not_back", mcp.SeverityWarning, h.MachineID, &h.PhaseAt, "The hold on %s ended %s ago, but GitHub still doesn't show its runners' job labels. It takes no jobs without them. Check the program that changes the labels, or set them at GitHub.", name(h.MachineID), humanDur(late))
		}
	}
	for _, h := range holds {
		if h.Phase == store.HoldWanted && s.holdNotSet(h.ID) {
			add("hold_not_set", mcp.SeverityWarning, h.MachineID, &h.PhaseAt, "%s is to be stopped, but %s after the hold was asked for GitHub still doesn't show stop-hold as the only label of all its runners. Until then it isn't stopped. Check that the program that changes the labels runs, lists this machine and may hold as many at once as max_held.", name(h.MachineID), humanDur(max(0, now.Sub(h.PhaseAt))))
		}
	}
	guard, err := s.guardAlerts(ctx, set, now, name)
	if err != nil {
		return nil, err
	}
	signIn = signIn || guard.signIn
	if (live || set.GuardLeadS > 0) && !s.scaler.azureAnswered() {
		unjudged(ctx, "azure_sign_in", "")
	}
	// Before starts are on too: without a sign-in the shutdown times are not watched.
	azure := func() {
		stops := []string{}
		if live {
			stops = append(stops, "No machine is started or stopped.")
		}
		if set.GuardLeadS > 0 {
			stops = append(stops, "The shutdown times can't be checked.")
		}
		effect := strings.Join(stops, " ")
		power, err := s.scaler.azurePower(set.Azure, s.Now())
		switch {
		case err != nil:
			add("azure_sign_in", mcp.SeverityCritical, "", nil, "Can't sign in to Azure: %s. %s", strings.TrimPrefix(err.Error(), "azurepower: "), effect)
			return
		case signIn:
			why := ""
			if err := s.scaler.renewFault(); err != nil {
				why = " The files there now can't be used: " + strings.TrimPrefix(err.Error(), "azurepower: ") + "."
			} else if starts := power.CertStarts(); starts.After(now) {
				why = " It is not valid before " + starts.UTC().Format("2006-01-02 15:04") + " UTC."
			}
			add("azure_sign_in", mcp.SeverityCritical, "", nil, "Can't sign in to Azure: it refuses the certificate.%s %s", why, effect)
		}
		ends := power.CertExpires()
		if ends.Sub(now) >= scalerCertEnds {
			return
		}
		sev, when := mcp.SeverityWarning, "ends in "+humanDur(ends.Sub(now))
		if !ends.After(now) {
			if signIn {
				return // the same cause, told once
			}
			sev, when = mcp.SeverityCritical, "has ended"
		}
		if err := s.scaler.renewFault(); err != nil {
			add("certificate", sev, "", nil, "The certificate for Azure %s. The files there now can't be used: %s.", when, strings.TrimPrefix(err.Error(), "azurepower: "))
		} else if live {
			add("certificate", sev, "", nil, "The certificate for Azure %s. Without a new one no machine is started or stopped.", when)
		} else {
			add("certificate", sev, "", nil, "The certificate for Azure %s. Without a new one the shutdown times can't be checked.", when)
		}
	}
	if !live {
		if set.GuardLeadS > 0 {
			azure()
		}
		return append(append(out, guard.alerts...), guard.note...), nil
	}

	var last scalerLast
	if _, err := s.Store.ScalerState(ctx, &last); err != nil {
		return nil, err
	}
	gh, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return nil, err
	}
	q := cmp.Or(gh.Queue, &api.QueueRead{Stale: true}) // nil: GitHub is not connected
	// A stale decision repeats the refusals of the last one that was not. That
	// one is not stored: the last read of the queue, which it was made on, says
	// its day.
	limitAt := last.At
	if last.StaleSince != nil {
		limitAt = *last.StaleSince
		if q.ReadAt != nil && q.ReadAt.Before(limitAt) {
			limitAt = *q.ReadAt
		}
	}
	limitToday := vmcost.DayStart(limitAt, s.Zone).Equal(vmcost.DayStart(now, s.Zone))
	money, waits, unread, unasked := false, map[string]bool{}, map[string]bool{}, map[string]bool{}
	var kept []api.ScalerRefusal
	for _, r := range last.Refusals {
		switch real := r.Action == "stop" && set.StopEnabled || r.Action == "start" && set.StartEnabled; {
		case real && r.Reason == scaler.Stale:
			waits[r.MachineID] = true
		case real && r.Reason == refusedLists:
			unread[r.MachineID] = true
		case real && r.Reason == refusedNotAsked:
			unasked[r.MachineID] = true
		case r.Action == "stop" && r.Reason == scaler.LastOn && r.Detail == scaler.MaxUSD && r.Requires != "":
			kept = append(kept, r)
		}
		signIn = signIn || (r.Reason == refusedAzure || r.Reason == guardUnreadable) && r.Detail == azureCredential
		if r.Reason == scaler.MaxUSD && !money && !roomReserve[r.Requires] && set.StartEnabled && limitToday {
			money = true
			add("limit_reached", mcp.SeverityWarning, "", nil, "Jobs wait and no machine is started: the daily limit is reached. Raise it, or wait for %s.", s.limitResets(now))
		}
	}
	// A stale decision carries old refusals forward. Neither those nor
	// yesterday's limit say what keeps an idle machine on now.
	if len(kept) > 0 && set.StopEnabled && set.StartEnabled && !last.Stale && recent(now, last.At) &&
		vmcost.DayStart(last.At, s.Zone).Equal(vmcost.DayStart(now, s.Zone)) && (waitPicture{read: q}).stopsHeld(now) == "" {
		alerts, err := s.lastOnAlerts(ctx, set, last, names, kept)
		if err != nil {
			return nil, err
		}
		out = append(out, alerts...)
	}
	// The read says "owner/repo: what: why" when one repo is the reason.
	unreadable := ""
	// Not while the read is paused: the failure before the pause is not why.
	if repo, _, _ := strings.Cut(q.LastError, ": "); q.Failed && q.PauseReason == "" && strings.Contains(repo, "/") {
		unreadable = " GitHub could not be read for " + repo + "."
	}
	// A read that fails or is paused goes stale between full syncs: this one stays then.
	notRead := last.UnreadSince != nil && now.Sub(*last.UnreadSince) >= scalerBlind && (!q.Stale || q.Failed || q.PauseReason != "")
	if blind := last.StaleSince != nil && now.Sub(*last.StaleSince) >= scalerBlind; q.Stale && (blind && !notRead || len(waits) > 0) {
		age := "were never read"
		if q.ReadAt != nil {
			age = "were read " + humanDur(now.Sub(*q.ReadAt)) + " ago"
		}
		if q.NeverSynced {
			age = "are not known before the first full GitHub sync with this credential"
		}
		held := ""
		if n := len(waits); n > 0 {
			held = fmt.Sprintf(" It holds back %s.", machineCount(n))
		}
		held += unreadable
		add("jobs_stale", mcp.SeverityWarning, "", last.StaleSince, "The waiting jobs %s, so no machine is started or stopped.%s", age, held)
	}
	if notRead {
		n, why := 0, ""
		for _, r := range last.Refusals {
			if r.Action == "stop" && r.Reason == scaler.QueueNotRead {
				n, why = n+1, r.Detail
			}
		}
		if q.Stale {
			unreadable += " Nor is one started now: the last read is over 90 seconds old."
		}
		add(scaler.QueueNotRead, mcp.SeverityWarning, "", last.UnreadSince, "Not every waiting job is known, so no machine is stopped: %s. It holds back %s.%s", why, machineCount(n), unreadable)
	}
	if n := len(unasked); n > 0 && last.HeldSince != nil && now.Sub(*last.HeldSince) >= scalerHeld {
		add("starts_held", mcp.SeverityWarning, "", last.HeldSince, "Jobs wait over the limit, and AgentSmith's limit on GitHub requests has held back the start of %s for %s: none was left to ask whether the jobs still wait. It goes on by itself once there is room.", machineCount(n), humanDur(now.Sub(*last.HeldSince)))
	}
	if ids := slices.Sorted(maps.Keys(unread)); len(ids) == 1 {
		add(refusedLists, mcp.SeverityWarning, ids[0], nil, "GitHub's runner list for %s is too old and could not be read again, so it is left as it is.", name(ids[0]))
	} else if len(ids) > 1 {
		add(refusedLists, mcp.SeverityWarning, "", nil, "GitHub's runner lists for %d machines are too old and could not be read again, so they are left as they are.", len(ids))
	}
	azure()
	out = append(out, guard.alerts...)

	odd := map[string]bool{}
	for _, m := range last.Machines {
		since, ok := last.PowerUnknown[m.MachineID]
		if !ok || !set.StopEnabled || m.State != scaler.StatePowerOdd || last.At.Sub(since) < scaler.UnknownKept || !stopMissed(last, m.MachineID) {
			continue
		}
		odd[m.MachineID] = true
		// Short: MCP cuts it at mcp.MaxText.
		add(scaler.PowerUnknown, mcp.SeverityWarning, m.MachineID, &since, "%s may still be running and costing money. Not stopped: power unknown for %s%s.",
			name(m.MachineID), humanDur(last.At.Sub(since)), powerWhy(last, m.MachineID))
	}
	for _, r := range last.Refusals {
		// Of unknown power the alert above speaks, or will once it lasts.
		if _, unknown := last.PowerUnknown[r.MachineID]; r.Reason == scaler.PowerUnknown && (r.Action == "stop" || unknown && set.StopEnabled) {
			continue
		}
		if since, slow := last.SlowStops[r.MachineID]; slow && set.StopEnabled && r.Action == "stop" && r.Detail == "slow" {
			if !odd[r.MachineID] {
				odd[r.MachineID] = true
				add("stop_check_slow", mcp.SeverityWarning, r.MachineID, &since, "Kept on for %s because jobs could not be checked in time.", humanDur(max(0, now.Sub(since))))
			}
			continue
		}
		why, ok := cantRead[r.Reason]
		text := "%s can't be read, so it is never %s: %s."
		if !ok && r.Reason != guardWaiting { // that one ends by itself, or becomes guard_stale
			why, ok = guardWords[r.Reason]
			if r.Detail != "" {
				why += " (" + r.Detail + ")"
			}
			text = "%s can't be %s: %s."
		}
		if _, told := guardWords[r.Reason]; told && (guard.named[r.MachineID] || r.Reason == guardUnreadable && r.Detail == azureCredential) {
			continue
		}
		// Azure answers nothing: guard_unread says so. An answer about the VM,
		// such as a missing right, is another matter than its schedule.
		if r.Reason == refusedAzure && azureSilent(r.Detail) && azureSilent(guard.unread[r.MachineID]) {
			continue
		}
		if !ok || r.MachineID == "" || odd[r.MachineID] || signIn && r.Reason == refusedAzure {
			continue
		}
		// Its row says since when, unless it is older than the rows read.
		var since *time.Time
		if i := slices.IndexFunc(rows, func(a api.ScalerAction) bool {
			return a.MachineID == r.MachineID && a.Action == r.Action && a.Refused == r.Reason
		}); i >= 0 {
			since = &rows[i].At
			// Its agent was silent before, and only GitHub's word changed.
			if from, ok := last.PowerUnknown[r.MachineID]; ok && r.Action == "stop" && r.Reason == scaler.BusyUnknown && from.Before(*since) {
				since = &from
			}
			if now.Sub(*since) < scalerOdd {
				continue
			}
		}
		odd[r.MachineID] = true
		add("cant_read", mcp.SeverityWarning, r.MachineID, since, text, name(r.MachineID), map[string]string{"start": "started", "stop": "stopped"}[r.Action], why)
	}
	for _, m := range last.Machines {
		if since, ok := last.Unsent[m.MachineID]; ok && !odd[m.MachineID] && last.At.Sub(since) >= scalerUnsent {
			add("stop_late", mcp.SeverityWarning, m.MachineID, &since, "%s is due to be stopped, nothing speaks against it, and it was not sent for %s.", name(m.MachineID), humanDur(last.At.Sub(since)))
		}
		// Whatever else is said of the machine: that comes and goes with each try.
		if u, ok := last.Unproven[m.MachineID]; ok && u.lasts() && set.StopEnabled {
			add("stop_unproven", mcp.SeverityWarning, m.MachineID, &u.Since, "%s should be off, but for %s AgentSmith couldn't prove that its runners have no job. It stays on and costs money. %s If you turn it off yourself, stop its runners first: one could get a job at any moment.",
				name(m.MachineID), humanDur(max(0, now.Sub(u.Since))), unprovenWords(u.Why, u.Detail))
		}
	}
	return append(out, guard.note...), nil
}

// Bind the refusal to the rules that produced it. Only fingerprint the
// decision inputs here, never the Azure settings or credential paths.
func lastOnRules(s api.ScalerSettings) string {
	wake := map[string][]string{}
	for _, m := range s.Machines {
		if m.LinuxWakeLabels != nil {
			labels := slices.Clone(m.LinuxWakeLabels)
			slices.Sort(labels)
			wake[m.MachineID] = labels
		}
	}
	b, _ := json.Marshal([]any{s.Mode, s.StopEnabled, s.StartEnabled, s.WaitS, s.IdleS,
		s.MaxOn, s.Step, s.HoldLabels, s.MinOn, s.AssumedStart, wake})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// lastOnAlerts uses the decision's reason. If the rules, list or prices changed,
// leave it to the next decision to say whether a restart fits.
func (s *Server) lastOnAlerts(ctx context.Context, set api.ScalerSettings, last scalerLast, names map[string]string, kept []api.ScalerRefusal) ([]api.ScalerAlert, error) {
	owner, readErr := s.Store.HandsOff(ctx)
	if readErr != nil || owner.Version != last.HandsOffVersion || last.LastOnRules != lastOnRules(set) {
		return nil, nil
	}
	limit, err := s.Store.VMLimit(ctx)
	if err != nil || limit.USDPerDay != last.USDLimit {
		return nil, err
	}
	prices, err := s.Store.VMPrices(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]*float64{}
	for _, m := range last.Machines {
		price, ok := prices.ComputeUSDPerHour(names[m.MachineID])
		if ok != (m.USDPerHour != nil) || ok && price != *m.USDPerHour {
			return nil, nil
		}
		byID[m.MachineID] = m.USDPerHour
	}
	// A disconnected machine stays in settings but leaves the next decision.
	active := 0
	for _, m := range set.Machines {
		if _, connected := names[m.MachineID]; !connected {
			continue
		}
		active++
		if _, listed := byID[m.MachineID]; !listed {
			return nil, nil
		}
	}
	if active != len(byID) {
		return nil, nil
	}
	day := vmcost.DayStart(last.At, s.Zone)
	var out []api.ScalerAlert
	for _, r := range kept {
		id := r.MachineID
		if usd := byID[id]; usd != nil && names[id] != "" {
			need := r.Requires
			if repo, labels, ok := strings.Cut(need, ": "); ok && labels == "" {
				need = repo + " (labels unknown)"
			}
			out = append(out, api.ScalerAlert{
				Code: lastOnBudget, Severity: mcp.SeverityWarning, MachineID: id, Machine: names[id],
				Requires: r.Requires, USDPerHour: usd, DayStart: &day,
				Text: fmt.Sprintf("Last machine for %s at %v USD per hour. Use another machine or raise the daily limit for a restart (reset at %s).", need, *usd, s.limitResets(last.At)),
			})
		}
	}
	return out, nil
}

// unsentStops is since when each stop that is decided now, and that no check
// refused, is decided again and again without being sent.
func (s *Server) unsentStops(last scalerLast, now time.Time, act []api.ScalerAction) map[string]time.Time {
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	out := map[string]time.Time{}
	for _, a := range act {
		if _, refused := s.scaler.refused[refusedKey{a.MachineID, true}]; a.Action != "stop" || refused {
			continue
		}
		since, seen := last.Unsent[a.MachineID]
		if !seen || since.After(now) {
			since = now.UTC()
		}
		out[a.MachineID] = since
	}
	return out
}

// attentionScaler adds the alerts to MCP's list.
func (s *Server) attentionScaler(ctx context.Context, now time.Time, fresh func(string, *time.Time), add func(mcp.AttentionItem)) error {
	alerts, err := s.scalerAlerts(ctx, now)
	if err != nil {
		if errors.Is(err, ctx.Err()) {
			return err
		}
		s.Log.Warn("could not read what the scaler needs", "err", err)
		unjudged(ctx, mcp.KindScaler, "")
		return nil // not checked, and so it says
	}
	fresh(mcp.KindScaler, &now)
	for _, a := range alerts {
		// MCP has no dismissal. Keep the read-failure warning (no date).
		if a.Code == newExclusion && a.Since != nil && !a.Since.After(now.Add(-24*time.Hour)) {
			continue
		}
		it := mcp.AttentionItem{ID: strings.TrimSuffix(mcp.KindScaler+":"+a.Code+":"+a.MachineID, ":"), Kind: mcp.KindScaler, Severity: a.Severity, Since: mcp.TimePtr(a.Since),
			Summary: mcp.Clean(a.Text), Evidence: mcp.Evidence{ScalerCode: a.Code}, Next: mcp.Next{Tool: "fleet_summary", Args: map[string]string{}},
			Machines: alertMachines(a), DueAt: alertDue(a), Occurrence: alertOccurrence(a)}
		if a.MachineID != "" {
			it.Subject.Machine = &mcp.MachineRef{ID: a.MachineID, Name: mcp.Clean(a.Machine)}
		}
		if a.EventID != "" {
			it.ID += ":" + a.EventID
		}
		if a.Code == jobNotTaken {
			it.Subject.Repo = mcp.Clean(a.Repo)
			it.Next = mcp.Next{Tool: "get_job", Args: map[string]string{"job_id": a.EventID}}
			it.Silent = a.Severity != mcp.SeverityCritical || now.Sub(*a.Since) > notTakenLoud
		}
		if a.Code == "hands_off_wait" {
			repo, labels, _ := strings.Cut(a.Requires, ": ")
			it.Subject.Repo, it.Subject.Labels = mcp.Clean(repo), cleanLabels(strings.Split(labels, ", "))
			it.ID += ":" + fmt.Sprintf("%x", sha256.Sum256([]byte(a.Requires)))
			it.Summary = "A job is waiting. Check the matching machine's exclusion in scaler settings."
		}
		if a.Code == lastOnBudget {
			// Names from GitHub belong in the subject, never the summary (§5.5).
			repo, labels, _ := strings.Cut(a.Requires, ": ")
			it.Subject.Repo, it.Subject.Labels = mcp.Clean(repo), cleanLabels(strings.Split(labels, ", "))
			it.Summary = fmt.Sprintf("The last machine stays on at %v USD per hour. A restart would exceed the daily limit. Reset at %s.", *a.USDPerHour, s.limitResets(now))
		}
		if a.Code == "stop_unproven" { // its text names a runner or a repository, and is too long
			it.Summary = "A machine that should be off stays on and costs money: its runners can't be proven free of jobs. The scaler card shows why."
		}
		if len(a.Machines) > 0 {
			it.Summary, it.Evidence.RunnersAffected = guardSummary(a, now), len(a.Machines)
		}
		add(it)
	}
	return nil
}

func machineCount(n int) string {
	if n == 1 {
		return "1 machine"
	}
	return fmt.Sprintf("%d machines", n)
}
