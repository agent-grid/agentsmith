package burst

import "context"

// Status is what the server shows. It starts nothing and asks nobody outside.
type Status struct {
	Pause Pause
	Live  []Row // not deleted, oldest first
	// VMHours and USD are those of the last 24 hours that the daily caps count.
	// USD is nil when a VM in them has no price.
	VMHours float64
	USD     *float64
	// Held is, for each pool asked about, why the next VM would not start: the
	// code that Evaluate would give, or "".
	Held []string
}

// Status reads the rows, the pause and the limits. A pause that could not be
// stored counts.
func (e *Engine) Status(ctx context.Context, pools []Pool) (Status, error) {
	var out Status
	var err error
	if out.Pause, err = e.PauseState(ctx); err != nil && out.Pause.Reason == "" {
		return out, err // not read: it only counts as paused
	}
	now := e.Now()
	rows, err := e.Ledger.BurstVMsSince(ctx, now.Add(-capWindow))
	if err != nil {
		return out, err
	}
	hours, usd := used(rows, now)
	out.VMHours, out.USD = hours, &usd
	for _, r := range rows {
		if r.Live() {
			out.Live = append(out.Live, r)
		}
		if !r.CreatingAt.IsZero() && !(r.USDPerHour > 0) {
			out.USD = nil
		}
	}
	for _, p := range pools {
		reason, err := e.held(ctx, StartSpec{Org: p.Org, Group: p.Group, Labels: p.Labels}, 0)
		if err != nil && reason != HeldPaused {
			return out, err
		}
		out.Held = append(out.Held, reason)
	}
	return out, nil
}
