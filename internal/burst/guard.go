package burst

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Whether one more VM may start (SPEC.md §3.8 "When VMs start"), and what an
// ended one says about its pool. Pure; evaluate.go carries it out.

const (
	// hardMaxVMs holds whatever the settings say.
	hardMaxVMs = 50
	// maxStarts is how many VMs one evaluation starts.
	maxStarts = 2
	// capWindow is what the daily caps count.
	capWindow = 24 * time.Hour

	// firstWait is a pool's wait after a failure or an unclear end, laterWait
	// after a second failure in a row.
	firstWait = 10 * time.Minute
	laterWait = 20 * time.Minute
	// maxFailures in a row pause burst.
	maxFailures = 3
)

// Why a wanted VM was not started (Held.Reason).
const (
	HeldOff       = "off"     // the mode is not on
	HeldPaused    = "paused"  // until Resume
	HeldBackoff   = "backoff" // its pool waits
	HeldHoursCap  = api.BurstReasonHoursCap
	HeldSpendCap  = api.BurstReasonSpendCap
	HeldMaxVMs    = api.BurstReasonMaxVMs
	HeldRamp      = "ramp"           // this evaluation started enough
	HeldReserve   = "github_reserve" // GitHub's count is down to the reserve, or not known
	HeldGroupOpen = "group_open"     // others can use its runner group
	HeldNoPrice   = "no_price"       // the spend cap would not see it
	HeldUnknown   = "unknown"        // a setting, the rows or the runner group could not be read or written
)

// Pool is whose failures count together: one organization, runner group and
// set of labels. Letter case and the order of the labels make no difference.
type Pool struct {
	Org    string   `json:"org"`
	Group  string   `json:"group"`
	Labels []string `json:"labels"`
}

// Key is the same for the same pool.
func (p Pool) Key() string {
	labels := make([]string, len(p.Labels))
	for i, l := range p.Labels {
		labels[i] = strings.ToLower(l)
	}
	slices.Sort(labels)
	b, _ := json.Marshal([]any{strings.ToLower(p.Org), strings.ToLower(p.Group), slices.Compact(labels)}) // strings only: never fails
	return string(b)
}

// Pool is the row's pool.
func (r Row) Pool() Pool { return Pool{r.Org, r.Group, r.Labels} }

// Outcome is what an ended VM says about its pool.
type Outcome string

const (
	OutcomeRan    Outcome = "ran"    // it ran a job: the count of failures is 0 again
	OutcomeNone   Outcome = "none"   // nothing
	OutcomeDelay  Outcome = "delay"  // nobody knows: the pool waits, the count stays
	OutcomeFailed Outcome = "failed" // it counts
)

// outcomeOf judges an ended VM. named: a synced job names its runner.
// overdue: a job of its pool is still overdue.
func outcomeOf(r Row, named, overdue bool) Outcome {
	if r.RanJob || named {
		return OutcomeRan
	}
	switch r.EndReason {
	case EndDeleteAll, EndCancelled, EndRestart:
		return OutcomeNone
	case EndRegisterFailed, EndRegisterTimeout, EndCreateTimeout, endCloud + CloudUnavailable:
		return OutcomeDelay
	case EndExpired:
		if r.AnsweredAt.IsZero() { // its end time came before any answer
			return OutcomeDelay
		}
	}
	// A runner that came online was idle, so FreeSince is set. Every other end
	// is the cloud's or GitHub's no, or a VM whose runner never came.
	if r.FreeSince.IsZero() || overdue {
		return OutcomeFailed
	}
	return OutcomeNone
}

// backoff is what a pool's judged VMs since the last Resume say: how many
// failures in a row, and until when it waits.
func backoff(judged []Row) (failures int, until time.Time) {
	judged = slices.Clone(judged)
	slices.SortStableFunc(judged, func(a, b Row) int {
		if c := a.JudgedAt.Compare(b.JudgedAt); c != 0 {
			return c
		}
		return ranFirst(a, b)
	})
	var counted time.Time // when the last failure that counted was judged
	wait := func(r Row, d time.Duration) {
		if t := r.JudgedAt.Add(d); t.After(until) {
			until = t
		}
	}
	for _, r := range judged {
		switch r.Outcome {
		case OutcomeRan:
			failures, counted = 0, time.Time{}
		case OutcomeDelay:
			wait(r, firstWait)
		case OutcomeFailed:
			// One that existed when the last failure was judged is part of it.
			if counted.IsZero() || r.CreatedAt.After(counted) {
				failures, counted = failures+1, r.JudgedAt
			}
			if failures > 1 {
				wait(r, laterWait)
			} else {
				wait(r, firstWait)
			}
		}
	}
	return failures, until
}

// ranFirst orders VMs judged in the same second, so that one that ran a job
// can't hide a failure beside it.
func ranFirst(a, b Row) int {
	switch {
	case a.Outcome == b.Outcome:
		return 0
	case a.Outcome == OutcomeRan:
		return -1
	case b.Outcome == OutcomeRan:
		return 1
	}
	return 0
}

// used is the VM-hours of the last 24 hours and what they cost, each VM at its
// own price: from creating until deleted, or until now.
func used(rows []Row, now time.Time) (hours, usd float64) {
	from := now.Add(-capWindow)
	for _, r := range rows {
		if r.CreatingAt.IsZero() {
			continue
		}
		start, end := r.CreatingAt, now
		if start.Before(from) {
			start = from
		}
		if !r.Live() {
			end = r.DeletedAt
		}
		if end.After(start) {
			h := end.Sub(start).Hours()
			hours += h
			usd += h * r.USDPerHour
		}
	}
	return hours, usd
}

// standing is all that decides about one more VM.
type standing struct {
	now     time.Time
	control control
	// rows is every VM that is not deleted or was in the last 24 hours.
	rows []Row
	// unjudged: the pool has an ended VM that is not judged yet.
	unjudged bool
	judged   []Row // the pool's, since the last Resume
	started  int   // in this evaluation
}

// guard is why no VM may start, or "". The first rule that applies is the
// reason. A limit that is not a number is reached.
func guard(s standing) string {
	_, until := backoff(s.judged)
	hours, usd := used(s.rows, s.now)
	live := 0
	for _, r := range s.rows {
		if r.Live() {
			live++
		}
	}
	switch {
	case s.control.paused:
		return HeldPaused
	case !s.control.On:
		return HeldOff
	case s.unjudged || s.now.Before(until):
		return HeldBackoff
	case !(hours < s.control.MaxVMHoursPerDay):
		return HeldHoursCap
	case !(usd < s.control.MaxUSDPerDay):
		return HeldSpendCap
	case live >= min(s.control.MaxVMs, hardMaxVMs):
		return HeldMaxVMs
	case s.started >= maxStarts:
		return HeldRamp
	}
	return ""
}
