package server

import (
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// A stop that is missed because nobody can say whether the machine is on
// (SPEC.md §3.10, "A missed stop").

// powerSince says of each listed machine since when its power is not known, or
// that it was seen off before and nothing speaks against that.
func powerSince(in *scaler.Input, last scalerLast, now time.Time) {
	for i := range in.Machines {
		m := &in.Machines[i]
		if !m.Listed {
			continue
		}
		since, known := last.PowerUnknown[m.ID]
		known = known && !since.After(now)
		switch {
		case m.Power == scaler.Off:
			m.OffAt = now.UTC()
		case m.Power == scaler.On:
			if known && m.BusyWhy == scalerSilent { // only GitHub's word changed
				m.UnknownFrom = since
			}
		case stillOff(*m, last.OffAt[m.ID], in.Known[m.ID], now):
			m.OffAt = last.OffAt[m.ID]
		case known:
			m.UnknownFrom, m.StopMissed = since, stopMissed(last, m.ID)
			// It reported while nothing was decided, as with the mode off.
			if m.BusyWhy != scalerRefused && m.AgentAt.After(since) && !m.AgentAt.After(now) {
				m.UnknownFrom = m.AgentAt.UTC()
			}
		default:
			m.UnknownFrom = now.UTC()
		}
	}
}

// stillOff: m was seen off at off, and since then GitHub only has nothing to say.
func stillOff(m scaler.Machine, off time.Time, k scaler.Known, now time.Time) bool {
	return !off.IsZero() && !off.After(now) && (m.BusyWhy == scalerListOld || m.BusyWhy == scalerNotListed) &&
		!m.AgentAt.After(off) && !m.OnlineAt.After(off) && !k.Started.After(off)
}

func missedStop(r api.ScalerRefusal) bool {
	return r.Action == "stop" && r.Reason == scaler.PowerUnknown
}

// stopMissed: the last decision has a missed stop of the machine.
func stopMissed(last scalerLast, machine string) bool {
	return slices.ContainsFunc(last.Refusals, func(r api.ScalerRefusal) bool { return missedStop(r) && r.MachineID == machine })
}

// powerWords is what is missing when an agent is silent or refused.
var powerWords = map[string]string{
	scalerRefused:   "agent refused",
	scalerNoRunners: "no runner known",
	scalerJobRuns:   "GitHub shows a job",
	scalerNotListed: "runner not listed",
	scalerNeverIdle: "never seen idle",
	scalerListOld:   "old runner list",
}

// powerWhy is what is missing, in brackets.
func powerWhy(last scalerLast, machine string) string {
	for _, r := range last.Refusals {
		if words := powerWords[r.Detail]; missedStop(r) && r.MachineID == machine && words != "" {
			return " (" + words + ")"
		}
	}
	return ""
}
