package scaler

import "slices"

// blockedWake pairs an overdue job with the limit it hit and the first eligible machine's hourly price.
type blockedWake struct {
	job   Demand
	limit string
	price float64
}

// makeRoom may lift only the pool-wide wait hold. Never credit the saving
// here. A later decision must still find the target eligible and affordable
// after the cloud confirms off.
func (d *decider) makeRoom() {
	set := d.in.Settings
	if len(d.blocked) == 0 || len(d.out.Actions) != 0 || len(d.stopped) != 0 || d.out.On > set.MaxOn {
		return
	}
	// One whose hold is under way goes on: another choice would end that hold, and
	// none would get through its wait.
	order := stopOrder(d.in.Machines)
	slices.SortStableFunc(order, func(a, b Machine) int {
		switch {
		case a.Leaving == b.Leaving:
			return 0
		case a.Leaving:
			return -1
		}
		return 1
	})
	for _, m := range order {
		if !m.Listed || m.WakeLabels != nil || m.RoomUnknown || m.USDPerHour == nil || m.CantStop != "" || d.started[m.ID].Machine != "" {
			continue
		}
		if due, _ := CantStop(m, set, d.in.Now); !due {
			continue
		}
		if slices.ContainsFunc(d.in.Demand, func(w Demand) bool {
			// A confirmed held run cannot trigger a wake, but its route
			// is known. Still protect every machine that could serve it.
			return w.Unknown || w.StopOnly && !w.Held || w.Requires == "" || m.serves(w.Requires)
		}) {
			continue
		}
		if why, _, _ := d.stopGuard(m); why != "" {
			continue
		}
		for _, b := range d.blocked {
			if d.spent+(d.hourly-*m.USDPerHour)+b.price > set.MaxUSDPerDay {
				continue
			}
			d.out.Actions = append(d.out.Actions, Action{Machine: m.ID, Stop: true, Room: b.limit,
				Requires: b.job.Requires, Demand: []string{b.job.ID}, Idled: d.in.Now.Sub(m.IdleFrom), USDPerHour: m.USDPerHour})
			d.stopped[m.ID], d.stopping[m.ID] = true, set.Stops
			return
		}
	}
}

// RecheckRoom repeats the whole choice, including the competing starts,
// on the latest input. A normal stop cannot inherit this exception, nor
// can a change of job, policy or cap silently authorize an old proposal.
func RecheckRoom(in Input, machine, req, limit string, demand []string) Refusal {
	if len(demand) == 1 && limit != "" {
		for _, a := range Decide(in).Actions {
			if a.Stop && a.Machine == machine && a.Room == limit && a.Requires == req && slices.Equal(a.Demand, demand) {
				return Refusal{}
			}
		}
	}
	return Refusal{Machine: machine, Stop: true, Reason: WorkWaits, Requires: req}
}
