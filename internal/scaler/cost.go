package scaler

import (
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Spend is the compute of the listed machines since the day began, as it
// was recorded.
type Spend struct {
	Since        time.Time        // where the day began
	USD          float64          // the running hour included
	NoPrice      []string         // on today without a price: not in USD
	NotRecorded  []string         // hours are missing: USD may be too low
	StartSeconds map[string]int64 // possible allocation beyond USD for closed starts
	GoneUSD      float64          // the same of listed machines that are disconnected
	Failed       bool             // it could not be read
}

// spend is the upper bound of what the day cost so far, dry run included, or why there is none.
// A machine with hours missing counts as on since the day began. It only ever keeps
// machines from being started, never stops one.
func (d *decider) spend() {
	in := d.in
	if in.Settings.MaxUSDPerDay <= 0 {
		d.noStart.Reason = NoLimitSet
		return
	}
	d.spent = in.Spend.USD + in.Spend.GoneUSD + in.DryRunUSD
	unknown := slices.Clone(in.Spend.NoPrice)
	hours := in.Now.Sub(in.Spend.Since).Hours()
	for _, id := range in.Spend.NotRecorded {
		if m, _ := d.machine(id); m.USDPerHour != nil && !in.Spend.Since.IsZero() {
			d.spent += *m.USDPerHour * hours
		} else {
			unknown = append(unknown, id)
		}
	}
	for _, m := range in.Machines {
		if !m.Listed {
			continue
		}
		// Missing hours already cover the entire day, including any
		// earlier closed starts of a machine with a new open request.
		seconds := in.Spend.StartSeconds[m.ID]
		if m.USDPerHour == nil && (m.Power != Off || seconds > 0) {
			unknown = append(unknown, m.ID)
		} else if seconds > 0 && !slices.Contains(in.Spend.NotRecorded, m.ID) {
			d.spent += float64(seconds) / 3600 * *m.USDPerHour
		}
	}
	// The store charges listed machines only. A charge for any other one
	// means that the costs and the machines do not belong together.
	for id, seconds := range in.Spend.StartSeconds {
		if _, listed := d.machine(id); seconds > 0 && !listed {
			unknown = append(unknown, id)
		}
	}
	if in.Spend.Failed || len(unknown) > 0 {
		slices.Sort(unknown)
		d.noStart = Refusal{Reason: SpendUnknown, Detail: strings.Join(slices.Compact(unknown), ", ")}
	}
}

// least is what a start costs at the least: the start and the idle time before
// the stop.
func (d *decider) least(m Machine) float64 {
	return *m.USDPerHour * (d.in.Settings.StartTime + m.IdleWait(d.in.Settings)).Hours()
}

// estimate is what starting step machines at a time would come to for the same
// demand: machines are started until each piece has a slot, the next ones when
// those before are on. How long the work takes is not known, so a slot takes one
// piece and what the work itself costs is left out: it is the same for both.
// WaitS is how much longer all of the demand waits, together; USD the machines'
// start and idle time.
func (d *decider) estimate(step int, cands []Machine, demand []Demand) api.ScalerEstimate {
	set := d.in.Settings
	out := api.ScalerEstimate{Step: step, Demand: len(demand), AssumedStartS: set.StartTime.Seconds(), IdleS: set.Idle.Seconds(), USDPerHour: []float64{}}
	left, wait, usd := demand, 0.0, 0.0
	for round := 1; len(left) > 0 && len(cands) > 0; round++ {
		before := len(left)
		n := min(step, len(cands))
		for _, m := range cands[:n] {
			taken, rest := d.in.fill(m, left)
			if len(taken) == 0 {
				continue
			}
			left = rest
			out.Machines++
			idle := m.IdleWait(set).Seconds()
			if idle != out.IdleS && out.MachineIdleS == nil {
				for range out.USDPerHour {
					out.MachineIdleS = append(out.MachineIdleS, out.IdleS)
				}
			}
			if idle != out.IdleS || out.MachineIdleS != nil {
				out.MachineIdleS = append(out.MachineIdleS, idle)
			}
			out.USDPerHour = append(out.USDPerHour, *m.USDPerHour)
			usd += d.least(m)
		}
		wait += float64(before-len(left)) * float64(round) * set.StartTime.Seconds()
		cands = cands[n:]
	}
	out.Unserved = len(left)
	if set.StartTime > 0 {
		out.WaitS, out.USD = &wait, &usd
	}
	return out
}
