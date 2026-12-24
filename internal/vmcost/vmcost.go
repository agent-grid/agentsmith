// Package vmcost prices machines and works out when each was on (SPEC.md
// §3.9). It knows no cloud: prices come from Settings, times from the agents.
package vmcost

import (
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// HoursPerMonth turns a monthly price into an hourly one, as clouds do.
const HoursPerMonth = 730

// Prices are the price rows of Settings.
type Prices []api.VMPrice

// ComputeUSDPerHour is what machine costs an hour while it is on; ok is false
// when no row gives it a compute price.
func (p Prices) ComputeUSDPerHour(machine string) (usd float64, ok bool) {
	r, found := p.For(machine)
	if !found || r.ComputeUSDPerHour == nil {
		return 0, false
	}
	return *r.ComputeUSDPerHour, true
}

// For is the row for machine: an exact name beats a pattern, then the pattern
// with the most characters besides * wins, then the first row. Unattached
// storage is for no machine.
func (p Prices) For(machine string) (api.VMPrice, bool) {
	best, at := 0, -1
	for i, r := range p {
		if r.Unattached {
			continue
		}
		if n := rank(r.Names, machine); n > best {
			best, at = n, i
		}
	}
	if at < 0 {
		return api.VMPrice{}, false
	}
	return p[at], true
}

// OwnedUSDPerMonth spreads a purchase price over its lifetime; 0 without one.
func OwnedUSDPerMonth(r api.VMPrice) float64 {
	if r.PurchaseUSD == nil || r.LifetimeMonths < 1 {
		return 0
	}
	return *r.PurchaseUSD / float64(r.LifetimeMonths)
}

// DiskUSDPerMonth is what one machine's disks cost.
func DiskUSDPerMonth(r api.VMPrice) (usd float64) {
	for _, d := range r.Disks {
		if d.USDPerMonth != nil {
			usd += *d.USDPerMonth
		}
	}
	return usd
}

// Matches says whether a name or pattern in names is for machine.
func Matches(names []string, machine string) bool { return rank(names, machine) > 0 }

// rank is 0 for no match; an exact name ranks above every pattern.
func rank(names []string, machine string) int {
	const exact = 1 << 30
	m, best := strings.ToLower(machine), 0
	for _, n := range names {
		n = strings.ToLower(n)
		switch {
		case !strings.Contains(n, "*"):
			if n == m {
				return exact
			}
		case glob(n, m):
			best = max(best, 1+len(n)-strings.Count(n, "*"))
		}
	}
	return best
}

// glob matches s against a pattern in which * is any run of characters.
func glob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	first, last := parts[0], parts[len(parts)-1]
	if len(s) < len(first)+len(last) || !strings.HasPrefix(s, first) || !strings.HasSuffix(s, last) {
		return false
	}
	s = s[len(first) : len(s)-len(last)]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return true
}

// Spend is what a set of machines cost in compute today.
type Spend struct {
	USD float64 // since 00:00 UTC, the running hour included
	// NoPrice are the ids of machines that were on today and have no compute
	// price: they are not in USD.
	NoPrice []string
	// NotRecorded are ids that don't exist, or whose hours are missing or not
	// up to date: USD may be too low.
	NotRecorded []string
}

// DayStart is 00:00 UTC of now's day.
func DayStart(now time.Time) time.Time { return now.UTC().Truncate(24 * time.Hour) }

// MonthStart is 00:00 UTC on the first of now's month.
func MonthStart(now time.Time) time.Time {
	y, m, _ := now.UTC().Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
}
