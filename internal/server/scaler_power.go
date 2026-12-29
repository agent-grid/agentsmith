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
		// It reported while nothing was decided, as with the mode off: what is
		// missed from then on is another stop.
		if known && now.Sub(last.At) > decisionGap && m.ReportAt.After(since) && !m.ReportAt.After(now) {
			since = m.ReportAt.UTC()
		}
		switch {
		case m.Power == scaler.Off:
			proof := offProof(*m, in.Known[m.ID])
			newer := func(at time.Time) bool { return at.After(proof) && !at.After(now) }
			switch {
			case known && !proof.After(since): // an older list than what made it unknown
				m.UnknownFrom, m.StopMissed = since, last.MissedFrom[m.ID].Equal(since)
			case startedUnseen(*m, in.Known[m.ID]):
			// A newer list had it on, and is too old by now, or a job ended on it.
			case newer(last.OnlineAt[m.ID]), newer(m.IdleFrom):
				m.UnknownFrom = now.UTC()
			default:
				m.OffAt = proof.UTC()
			}
		case m.Power == scaler.On:
			if known && m.BusyWhy == scalerSilent { // only GitHub's word changed
				m.UnknownFrom = since
			}
		case stillOff(*m, last.OffAt[m.ID], in.Known[m.ID], now):
			m.OffAt = last.OffAt[m.ID]
		case known:
			m.UnknownFrom, m.StopMissed = since, last.MissedFrom[m.ID].Equal(since)
		default:
			m.UnknownFrom = now.UTC()
		}
	}
}

// decisionGap is longer than between two decisions that follow each other.
const decisionGap = 5 * time.Minute

// offProof is from when the proof is that m is off: its oldest list, or the
// cloud's own word. The time of the decision would hide what came in between.
func offProof(m scaler.Machine, k scaler.Known) (at time.Time) {
	for i, s := range m.Slots {
		if i == 0 || s.ListAt.Before(at) {
			at = s.ListAt
		}
	}
	if k.Off.After(at) {
		at = k.Off
	}
	return at
}

// startedUnseen: the scaler started m, and its agent hasn't called since. It may
// be on without any runner.
func startedUnseen(m scaler.Machine, k scaler.Known) bool {
	return k.Started.After(k.Off) && !m.AgentAt.After(k.Started)
}

// stillOff: m was seen off at off, and since then GitHub only has nothing to say.
// Once its agent is silent, IdleFrom moves on only with the end of a job.
func stillOff(m scaler.Machine, off time.Time, k scaler.Known, now time.Time) bool {
	return !off.IsZero() && !off.After(now) && (m.BusyWhy == scalerListOld || m.BusyWhy == scalerNotListed) &&
		!m.AgentAt.After(off) && !m.OnlineAt.After(off) && !m.IdleFrom.After(off) && !startedUnseen(m, k)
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
