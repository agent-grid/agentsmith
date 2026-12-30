package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/scaler"
)

// A machine that should be off and stays on, because no try could prove that its
// runners have no job (SPEC.md §3.10, stop_unproven). A single one can fail at any
// moment. Once all did for scalerUnproven, somebody is told.

const (
	scalerUnproven = 2 * time.Hour // from when the first of them began to when the last ended
	unprovenGap    = time.Hour     // without a decision for longer, nobody knows whether it should be off all the time
)

// unprovenStop is how the tries to stop a machine came to nothing, one after another.
type unprovenStop struct {
	Since  time.Time `json:"since"` // when the first one began
	Tried  time.Time `json:"tried"` // when the last one ended
	Why    string    `json:"why"`   // of that one, with its detail (holdWhy)
	Detail string    `json:"detail,omitempty"`
}

// lasts: somebody should know.
func (u unprovenStop) lasts() bool { return u.Tried.Sub(u.Since) >= scalerUnproven }

// unprovenStops is by machine, and stored with the decision: a restart changes nothing.
type unprovenStops map[string]unprovenStop

// UnmarshalJSON leaves out what it can't read, such as an entry of a newer version. That
// machine had no failed try then. No start or stop may wait for this.
func (u *unprovenStops) UnmarshalJSON(raw []byte) error {
	var all map[string]json.RawMessage
	_ = json.Unmarshal(raw, &all)
	*u = unprovenStops{}
	for id, one := range all {
		var x unprovenStop
		if json.Unmarshal(one, &x) == nil && !x.Since.IsZero() && unprovenWords(x.Why, x.Detail) != "" {
			(*u)[id] = x
		}
	}
	return nil
}

// stillUnproven goes on from the last decision: a machine is in it from its first failed
// try on, for as long as the scaler wants it off. What just can't be read ends nothing.
// Neither does a job that waits and fits the machine: another one may take it. One that
// needs this machine is found by the next check, or runs here.
func (s *Server) stillUnproven(ctx context.Context, last scalerLast, now time.Time, in scaler.Input, d scaler.Decision, refused map[refusedKey]refusedTry) unprovenStops {
	before, over := last.Unproven, map[string]bool{}
	if now.Sub(last.At) > unprovenGap {
		before = nil
	}
	for _, o := range in.Open {
		if !o.DryRun && (o.Stop || !o.Failed) { // a stop was sent, so that one was proven, or it was started
			over[o.Machine] = true
		}
	}
	// It has to stay on, and not only while another one is on its way off or first in turn.
	// Both reasons only ever speak against a stop.
	leaves := func(m scaler.Machine) bool {
		return m.Leaving || m.HoldOpen || slices.ContainsFunc(d.Actions, func(a scaler.Action) bool { return a.Stop && a.Machine == m.ID })
	}
	for _, r := range d.Refusals {
		if (r.Reason == scaler.MinOn || r.Reason == scaler.LastOn) && in.StopsHeld == "" && !in.Incomplete &&
			!slices.ContainsFunc(in.Machines, func(m scaler.Machine) bool { return m.ID != r.Machine && leaves(m) }) {
			over[r.Machine] = true
		}
	}
	tries, out := s.lastTries(ctx, maxTime(last.At, now.Add(-holdPause)), refused), unprovenStops{}
	for _, m := range in.Machines {
		due, why := scaler.CantStop(m, in.Settings, now)
		unread := slices.Contains([]string{scaler.PowerUnknown, scaler.BusyUnknown, scaler.OffersUnknown}, why) ||
			why == scaler.HandsOff && in.Incomplete // who may stop it could not be read
		if !m.Listed || over[m.ID] || !due && !unread {
			continue
		}
		u := before[m.ID]
		if t, ok := tries[m.ID]; ok {
			switch {
			case slices.Contains([]string{holdStopped, holdJobWaits, holdJobEnded, holdRunnerBusy}, t.Why):
				u = unprovenStop{} // it was proven, or needed
			case unprovenWords(t.Why, t.Detail) == "":
			case u.Why == "":
				u = t
			default:
				u.Tried, u.Why, u.Detail = t.Tried, t.Why, t.Detail
			}
		}
		// Later than now: the clock was set back. Before it was idle: it worked since.
		u.Since, u.Tried = minTime(u.Since, now).UTC(), minTime(u.Tried, now).UTC()
		if u.Why != "" && !u.Since.Before(m.IdleFrom) {
			out[m.ID] = u
		}
	}
	return out
}

// lastTries is how the last try to stop each machine came to nothing, if it ended at from
// or later: no hold was asked for, or the hold ended without a stop. refused are the stops
// that the last check before them refused.
func (s *Server) lastTries(ctx context.Context, from time.Time, refused map[refusedKey]refusedTry) map[string]unprovenStop {
	from = from.Truncate(time.Second) // as the holds are stored
	ended, err := s.Store.EndedHolds(ctx, from)
	if err != nil && ctx.Err() == nil {
		s.Log.Warn("could not read which holds ended", "err", err) // the next ones count
	}
	out, now := map[string]unprovenStop{}, s.Now()
	for id, h := range ended {
		why := readHoldReason(h.Reason)
		t := unprovenStop{Since: h.Since, Tried: h.PhaseAt, Why: why.Why, Detail: why.Detail}
		if why.Why == holdTooLong {
			t.Why, t.Detail = why.Detail, why.Of
			if stop := refused[refusedKey{id, true}]; t.Why == "" && !stop.at.Before(h.Since) { // the wait was over
				t.Why, t.Detail = stop.why.Reason, stop.why.Detail
			}
		}
		if !t.Tried.After(now) {
			out[id] = t
		}
	}
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, r := range c.refused {
		if !r.at.Before(from) && !r.at.After(now) && r.at.After(out[id].Tried) {
			out[id] = unprovenStop{Since: r.at, Tried: r.at, Why: r.why.Why, Detail: r.why.Detail}
		}
	}
	return out
}

// unprovenWords says why a try could not prove that the runners have no job, and what
// helps. "" for a reason that is not about that, such as another machine's turn. The page
// has the same words for the card (HOLD in web/static/js/scaler.js).
func unprovenWords(why, detail string) string {
	runner, where := "a runner", ""
	if detail != "" {
		runner, where = "runner "+detail, " in "+detail
	}
	say := func(text, then string) string { return strings.ToUpper(text[:1]) + text[1:] + ". " + then }
	change := func(text string) string { return say(text, "It stays on until somebody changes that.") }
	again := func(text string) string { return say(text, "AgentSmith keeps trying.") }
	switch why {
	case holdTooBig, holdTooSlow:
		return sizeWords(why, detail)
	case refusedTooMuch:
		return "Its last check needs many requests to GitHub in one go, and too few were left for it. AgentSmith keeps trying; a quieter hour or fewer repositories in its runner group would help."
	case holdApproval:
		return "A job" + where + " that it could run waits for approval. Approve or reject it."

	case holdRepoRunner:
		return change(runner + " belongs to a repository; only runners of an organization can be held")
	case holdOwnLabels:
		return change(runner + " has GitHub's own labels, which can't be taken off; register it again without them")
	case scaler.NoJobLabels:
		return change(runner + " has no job labels, so nobody can tell which jobs need it")
	case scaler.HeldAlready:
		return change(runner + " already has the label stop-hold, so its job labels are not known")
	case holdGroupOpen:
		return change(strings.TrimSpace("its runner group "+detail) + " is not limited to selected repositories, so a job can come from any")
	case holdGroupUnknown:
		return change("it is not known in which runner group " + runner + " is")
	case holdNotWatched:
		return change("its runners may get jobs from " + cmp.Or(detail, "a repository") + ", which AgentSmith does not watch")
	case holdQueueSlow:
		return change("waiting jobs are read less often than every 90 seconds")
	case holdRunnerLost:
		if detail == "" {
			return change("its agent reports no runner")
		}
		return change(runner + " was not found at GitHub")

	case holdReadFailed:
		if of, _, _ := strings.Cut(detail, ":"); of != "" { // a runner group has its number
			return again("GitHub could not be read whole for " + of)
		}
		return again("GitHub could not be read whole")
	case refusedGitHub:
		return again("GitHub could not be read in time right before the stop")
	case scaler.LabelsUnknown:
		return again("GitHub does not say which labels " + runner + " has")
	case holdReadGap:
		return again("GitHub was not read for over 90 seconds")
	case holdClockBack:
		return again("the server's clock was set back")
	case holdRestarted:
		return again("the server was restarted")
	case holdReposChanged:
		return again("other repositories may use its runners now")
	case holdRunnerNew:
		return again(runner + " is gone, new or registered again")
	case holdJobUnclear:
		return again("GitHub does not say what became of a job" + where)
	case holdRunNoJobs:
		return again("a run" + where + " just began and shows no jobs yet")
	case holdRunDeleted:
		return again("a run" + where + " was deleted, so nobody can say which jobs it had")
	case holdAgentUnclear:
		return again("its agent does not show every runner idle")
	}
	return ""
}

// sizeWords is unprovenWords of a last look that can never get all it needs, or of a read
// that took too long: a last look, or that of each minute, which has more time. detail is
// the lookSize; another version may have written something else.
func sizeWords(why, detail string) string {
	z, ok := readLookSize(detail)
	count := func(n int, one, more string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %s", n, more)
	}
	cause := count(z.repos, "repository", "repositories") + " may use its runners"
	runs := z.need-z.runs <= z.most && 2*z.runs >= z.need // they are what makes it so much
	if runs {
		of := "its repository"
		if z.repos != 1 {
			of = fmt.Sprintf("its %d repositories", z.repos)
		}
		cause = count(z.runs, "run is", "runs are") + " open in " + of
	}
	switch {
	case why == holdTooSlow && !ok:
		return "GitHub answered too slowly. AgentSmith keeps trying."
	case why == holdTooSlow:
		then := "Fewer repositories in its runner group would help."
		if runs || z.repos < 2 {
			then = "AgentSmith keeps trying."
		}
		return fmt.Sprintf("GitHub answered too slowly: each check needs at least %s, the last one within %d seconds (%s). %s", count(z.need, "answer", "answers"), int(holdLookTime.Seconds()), cause, then)
	case !ok:
		return "Its last check needs more requests to GitHub in one go than can ever be spared. Let fewer repositories use its runner group."
	case z.most == 0:
		return "Its last check needs GitHub, and the limit on requests an hour leaves none for it. Raise that in Settings."
	}
	then := "Let fewer repositories use its runner group."
	if runs {
		then = "It can be stopped once fewer are open."
	}
	return fmt.Sprintf("Its last check needs at least %s to GitHub in one go, and at most %d can ever be spared: %s. %s", count(z.need, "request", "requests"), z.most, cause, then)
}
