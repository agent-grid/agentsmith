package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

const (
	rollHoursEvery = 30 * time.Second

	maxVMPrices     = 200
	maxVMNames      = 200
	maxVMDisks      = 32
	maxVMNameLength = 100
)

// rollMachineHours keeps machine_hours current until ctx ends.
func (s *Server) rollMachineHours(ctx context.Context) {
	t := time.NewTicker(rollHoursEvery)
	defer t.Stop()
	for {
		if err := s.Store.RollMachineHours(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("counting machine hours failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// limitResets is when the daily limit starts again after t, for a text.
func (s *Server) limitResets(t time.Time) string {
	return vmcost.Clock(vmcost.NextDay(t, s.Zone), s.Zone)
}

// handleCosts: GET /api/ui/costs (SPEC.md §3.9).
func (s *Server) handleCosts(w http.ResponseWriter, r *http.Request) {
	out, err := s.costs(r.Context(), s.Now().UTC().Truncate(time.Second))
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) costs(ctx context.Context, now time.Time) (*api.VMCosts, error) {
	prices, err := s.Store.VMPrices(ctx)
	if err != nil {
		return nil, err
	}
	limit, err := s.Store.VMLimit(ctx)
	if err != nil {
		return nil, err
	}
	covered, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return nil, err
	}
	since, err := s.Store.MachineHoursSince(ctx)
	if err != nil {
		return nil, err
	}
	day, month := vmcost.DayStart(now, s.Zone), vmcost.MonthStart(now, s.Zone)
	today, err := s.Store.MachinesOn(ctx, day, now)
	if err != nil {
		return nil, err
	}
	thisMonth, err := s.Store.MachinesOn(ctx, month, now)
	if err != nil {
		return nil, err
	}
	out := &api.VMCosts{AsOf: now, DayStart: day.In(s.Zone), MonthStart: month.In(s.Zone), DayStarts: vmcost.Clock(day, s.Zone), Machines: []api.VMCostMachine{}, Unattached: []api.VMCostRow{}, NoAgent: []api.VMCostRow{}}
	if since.IsZero() {
		since = now
	} else {
		at := since.In(s.Zone)
		out.Since = &at
	}
	byID := map[string]store.MachineOn{}
	for _, m := range today {
		byID[m.ID] = m
	}
	names := map[string]bool{}
	for _, m := range thisMonth {
		gone := m.RevokedAt != 0
		if gone && m.OnS == 0 && m.RevokedAt < month.Unix() {
			continue
		}
		p, found := prices.For(m.Name)
		row := api.VMCostMachine{ID: m.ID, Name: m.Name, On: m.OnNow, Removed: gone, Behind: m.Missing,
			Today: periodCost(byID[m.ID], p, laterOf(day, since), now), Month: periodCost(m, p, laterOf(month, since), now)}
		if found {
			shown := shownPrice(p)
			row.Price = &shown
		}
		addTotals(&out.Today, row.Today)
		addTotals(&out.Month, row.Month)
		out.Machines = append(out.Machines, row)
		names[strings.ToLower(m.Name)] = true
		if gone {
			continue
		}
		out.Now.FixedUSDPerHour += (vmcost.DiskUSDPerMonth(p) + value(p.AddressUSDPerMonth) + vmcost.OwnedUSDPerMonth(p)) / vmcost.HoursPerMonth
		switch {
		case !m.OnNow:
			out.Now.Off++
			continue
		case p.ComputeUSDPerHour == nil:
			out.Now.NoPrice++
		default:
			out.Now.ComputeUSDPerHour += *p.ComputeUSDPerHour
		}
		out.Now.On++
	}
	for _, p := range prices {
		for _, n := range p.Names {
			row := api.VMCostRow{Name: n, Price: shownPrice(p)}
			switch {
			case p.Unattached:
				out.Unattached = append(out.Unattached, row)
				out.Now.FixedUSDPerHour += vmcost.DiskUSDPerMonth(p) / vmcost.HoursPerMonth
				addTotals(&out.Today, periodCost(store.MachineOn{}, p, laterOf(day, since), now))
				addTotals(&out.Month, periodCost(store.MachineOn{}, p, laterOf(month, since), now))
			case !strings.Contains(n, "*") && !names[strings.ToLower(n)]:
				out.NoAgent = append(out.NoAgent, row)
			}
		}
	}
	out.Limit, _ = limitUsed(limit, covered.Machines, today, prices)
	out.RunsToday, err = s.Store.FleetRuns(ctx, day)
	return out, err
}

func shownPrice(p api.VMPrice) api.VMCostPrice {
	out := api.VMCostPrice{ComputeUSDPerHour: p.ComputeUSDPerHour, Disks: p.Disks, AddressUSDPerMonth: p.AddressUSDPerMonth}
	if out.Disks == nil {
		out.Disks = []api.VMDisk{}
	}
	if p.PurchaseUSD != nil {
		owned := vmcost.OwnedUSDPerMonth(p)
		out.OwnedUSDPerMonth = &owned
	}
	return out
}

// limitUsed is what counts against the daily limit, nil when none is set or it
// covers no machine, and the same by machine id. It covers the machines the
// scaler may start and stop.
func limitUsed(limit api.VMLimit, covered []api.ScalerMachine, today []store.MachineOn, prices vmcost.Prices) (*api.VMLimitUsed, vmcost.Spend) {
	var ids []string
	names := map[string]string{}
	for _, m := range today {
		if m.RevokedAt == 0 || m.OnS > 0 {
			if slices.ContainsFunc(covered, func(c api.ScalerMachine) bool { return c.MachineID == m.ID }) {
				ids, names[m.ID] = append(ids, m.ID), m.Name
			}
		}
	}
	if len(ids) == 0 || limit.USDPerDay == 0 {
		return nil, vmcost.Spend{}
	}
	spend := store.SpendOf(today, prices, ids)
	out := &api.VMLimitUsed{USDPerDay: limit.USDPerDay, USD: spend.USD, Machines: len(ids), Reached: spend.USD >= limit.USDPerDay}
	for _, id := range spend.NoPrice {
		out.NoPrice = append(out.NoPrice, names[id])
	}
	for _, id := range spend.NotRecorded {
		out.NotRecorded = append(out.NotRecorded, names[id])
	}
	return out, spend
}

// attentionCost adds cost_limit: the daily limit is reached. It returns the ids
// of covered machines whose hours are not up to date.
func (s *Server) attentionCost(ctx context.Context, now time.Time, add func(mcp.AttentionItem)) ([]string, error) {
	limit, err := s.Store.VMLimit(ctx)
	if err != nil || limit.USDPerDay == 0 {
		return nil, err
	}
	covered, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return nil, err
	}
	prices, err := s.Store.VMPrices(ctx)
	if err != nil {
		return nil, err
	}
	day := vmcost.DayStart(now, s.Zone)
	today, err := s.Store.MachinesOn(ctx, day, now)
	if err != nil {
		return nil, err
	}
	used, spend := limitUsed(limit, covered.Machines, today, prices)
	if used != nil && used.Reached {
		add(mcp.AttentionItem{ID: mcp.KindCostLimit, Kind: mcp.KindCostLimit, Severity: mcp.SeverityWarning,
			Summary:  fmt.Sprintf("The machines under the daily cost limit cost an estimated $%.2f in compute since %s; the limit is $%.2f. Nothing is stopped by it.", used.USD, vmcost.Clock(day, s.Zone), used.USDPerDay),
			Evidence: mcp.Evidence{CostUSD: &used.USD, LimitUSD: &used.USDPerDay, RunnersAffected: used.Machines},
			Next:     mcp.Next{Tool: "list_machines", Args: map[string]string{}}})
	}
	return spend.NotRecorded, nil
}

// periodCost is a machine's cost from from until now. Disks, addresses and
// owned hardware count every hour it was enrolled, on or off.
func periodCost(m store.MachineOn, p api.VMPrice, from, now time.Time) api.VMCostTotals {
	t := api.VMCostTotals{OnHours: float64(m.OnS) / 3600, IdleHours: float64(m.IdleS) / 3600}
	if p.ComputeUSDPerHour != nil {
		t.ComputeUSD, t.IdleUSD = t.OnHours**p.ComputeUSDPerHour, t.IdleHours**p.ComputeUSDPerHour
	} else if m.OnS > 0 || m.OnNow {
		t.Unpriced = 1
	}
	end := now.Unix()
	if m.RevokedAt != 0 {
		end = min(end, m.RevokedAt)
	}
	months := float64(max(end-max(from.Unix(), m.CreatedAt), 0)) / 3600 / vmcost.HoursPerMonth
	t.DiskUSD, t.AddressUSD, t.OwnedUSD = months*vmcost.DiskUSDPerMonth(p), months*value(p.AddressUSDPerMonth), months*vmcost.OwnedUSDPerMonth(p)
	t.TotalUSD = t.ComputeUSD + t.DiskUSD + t.AddressUSD + t.OwnedUSD
	return t
}

func addTotals(sum *api.VMCostTotals, t api.VMCostTotals) {
	sum.ComputeUSD += t.ComputeUSD
	sum.IdleUSD += t.IdleUSD
	sum.DiskUSD += t.DiskUSD
	sum.AddressUSD += t.AddressUSD
	sum.OwnedUSD += t.OwnedUSD
	sum.TotalUSD += t.TotalUSD
	sum.OnHours += t.OnHours
	sum.IdleHours += t.IdleHours
	sum.Unpriced += t.Unpriced
}

func value(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// cleanCostSettings validates the price list and the limit of a settings
// change, and returns the prices to store, nil when none were sent.
func cleanCostSettings(in api.SettingsPatch) (prices *[]api.VMPrice, err error) {
	if in.VMPrices != nil {
		rows, err := cleanVMPrices(*in.VMPrices)
		if err != nil {
			return nil, err
		}
		prices = &rows
	}
	if l := in.VMLimit; l != nil && l.USDPerDay != 0 && !(l.USDPerDay >= 1 && l.USDPerDay <= 100000) {
		return nil, inputErrorf("vm_limit: usd_per_day must be 1–100000, or 0 for none")
	}
	return prices, nil
}

// errCostsConfirm: while machines are really started or stopped, what lets them
// cost more needs the admin password.
var errCostsConfirm = errors.New("this change needs the admin password")

// costsWiden: more could be spent after the change: the limit is higher, or a
// listed machine counts for less, or has a price where it had none and was not
// started. A limit of 0 is none.
func costsWiden(cur store.VMCostChange, prices *[]api.VMPrice, limit *api.VMLimit) bool {
	if !scalerLive(cur.Scaler) {
		return false
	}
	return limit != nil && limit.USDPerDay > cur.Limit.USDPerDay ||
		prices != nil && slices.ContainsFunc(cur.Scaler.Machines, func(m api.ScalerMachine) bool {
			name := cur.Names[m.MachineID]
			return cheaper(cur.Prices, name, *prices, name)
		})
}

// renameWidens is costsWiden for a new name of machine id: its price goes by it.
func renameWidens(cur store.VMCostChange, id, name string) bool {
	return scalerLive(cur.Scaler) && slices.ContainsFunc(cur.Scaler.Machines, func(m api.ScalerMachine) bool { return m.MachineID == id }) &&
		cheaper(cur.Prices, cur.Names[id], cur.Prices, name)
}

// cheaper: name in next has a price, and in cur wasName had none or a higher one.
func cheaper(cur vmcost.Prices, wasName string, next vmcost.Prices, name string) bool {
	was, had := cur.ComputeUSDPerHour(wasName)
	is, has := next.ComputeUSDPerHour(name)
	return has && (!had || is < was)
}

// patchVMCosts saves the prices and the limit of a settings change, both or
// neither; false when it answered.
func (s *Server) patchVMCosts(w http.ResponseWriter, r *http.Request, prices *[]api.VMPrice, limit *api.VMLimit, password string) bool {
	answered, err := s.confirmCosts(w, r, password, func(passwordHash string) error {
		return s.Store.UpdateVMCosts(r.Context(), passwordHash, prices, limit, func(cur store.VMCostChange) error {
			if passwordHash == "" && costsWiden(cur, prices, limit) {
				return errCostsConfirm
			}
			return nil
		})
	})
	if answered {
		return false
	}
	if err != nil {
		s.internalError(w, r, err)
	}
	return err == nil
}

// confirmCosts runs save, and when that says errCostsConfirm once more with the
// hash that password was checked against. answered: it wrote why not.
func (s *Server) confirmCosts(w http.ResponseWriter, r *http.Request, password string, save func(passwordHash string) error) (answered bool, err error) {
	if err = save(""); !errors.Is(err, errCostsConfirm) {
		return false, err
	}
	if password == "" { // the form learns from this that it has to ask: no wrong try
		writeError(w, http.StatusUnauthorized, "wrong_password", "While machines are started or stopped automatically, a higher limit, a lower price or a first price needs the admin password.")
		return true, nil
	}
	hash := s.confirmedPasswordHash(w, r, nil, func() string { return password }, "machine costs")
	if hash == "" {
		return true, nil
	}
	if s.scaler.confirmed != nil {
		s.scaler.confirmed()
	}
	if err = save(hash); errors.Is(err, store.ErrPasswordChanged) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "The admin password changed; sign in again.")
		return true, nil
	}
	return false, err
}

func cleanVMPrices(in []api.VMPrice) ([]api.VMPrice, error) {
	if len(in) > maxVMPrices {
		return nil, inputErrorf("at most %d price rows", maxVMPrices)
	}
	out, seen := make([]api.VMPrice, 0, len(in)), map[string]bool{}
	for i, p := range in {
		n := i + 1
		names, err := cleanVMNames(p.Names, seen)
		if err != nil {
			return nil, inputErrorf("price row %d: %s", n, err)
		}
		if len(names) == 0 {
			return nil, inputErrorf("price row %d: name at least one machine", n)
		}
		p.Names = names
		if p.Disks, err = cleanVMDisks(p.Disks); err != nil {
			return nil, inputErrorf("price row %d: %s", n, err)
		}
		known := len(p.Disks) > 0
		for _, f := range []struct {
			name string
			v    *float64
			max  float64
		}{
			{"compute_usd_per_hour", p.ComputeUSDPerHour, 1000},
			{"address_usd_per_month", p.AddressUSDPerMonth, 100000},
			{"purchase_usd", p.PurchaseUSD, 1000000},
		} {
			if f.v == nil {
				continue
			}
			known = true
			if !(*f.v >= 0 && *f.v <= f.max) {
				return nil, inputErrorf("price row %d: %s must be 0–%d", n, f.name, int(f.max))
			}
		}
		switch {
		case p.Unattached && (len(p.Disks) == 0 || p.ComputeUSDPerHour != nil || p.AddressUSDPerMonth != nil || p.PurchaseUSD != nil || strings.Contains(strings.Join(names, ""), "*")):
			return nil, inputErrorf("price row %d: storage attached to nothing has disks, no other price and no * in its name", n)
		case !known:
			return nil, inputErrorf("price row %d: enter at least one price", n)
		case (p.PurchaseUSD != nil) != (p.LifetimeMonths != 0), p.LifetimeMonths < 0 || p.LifetimeMonths > 240:
			return nil, inputErrorf("price row %d: a purchase price needs lifetime_months, 1–240", n)
		}
		out = append(out, p)
	}
	return out, nil
}

func cleanVMDisks(in []api.VMDisk) ([]api.VMDisk, error) {
	if len(in) > maxVMDisks {
		return nil, inputErrorf("at most %d disks", maxVMDisks)
	}
	out := make([]api.VMDisk, 0, len(in))
	for i, d := range in {
		d.Name, d.Tier = strings.TrimSpace(d.Name), strings.TrimSpace(d.Tier)
		switch {
		case !printable(d.Name) || !printable(d.Tier) || utf8.RuneCountInString(d.Name) > maxVMNameLength || utf8.RuneCountInString(d.Tier) > maxVMNameLength:
			return nil, inputErrorf("disk %d: name and tier must be at most %d characters, none of them control characters", i+1, maxVMNameLength)
		case d.Tier == "":
			return nil, inputErrorf("disk %d: tier is missing", i+1)
		case d.SizeGB < 1 || d.SizeGB > 1<<20:
			return nil, inputErrorf("disk %d: size_gb must be 1–%d", i+1, 1<<20)
		case d.USDPerMonth == nil || !(*d.USDPerMonth >= 0 && *d.USDPerMonth <= 100000):
			return nil, inputErrorf("disk %d: usd_per_month must be 0–100000", i+1)
		}
		out = append(out, d)
	}
	return out, nil
}

func printable(s string) bool {
	return strings.IndexFunc(s, func(c rune) bool { return !unicode.IsPrint(c) }) < 0
}

// cleanVMNames trims machine names and patterns. seen, in lower case, holds
// those already used.
func cleanVMNames(in []string, seen map[string]bool) ([]string, error) {
	if len(in) > maxVMNames {
		return nil, inputErrorf("at most %d names", maxVMNames)
	}
	out := make([]string, 0, len(in))
	for _, n := range in {
		n = strings.TrimSpace(n)
		switch {
		case n == "" || utf8.RuneCountInString(n) > maxVMNameLength:
			return nil, inputErrorf("a name must be 1–%d characters", maxVMNameLength)
		case strings.Contains(n, ","):
			return nil, inputErrorf("a name must not contain a comma")
		case !printable(n):
			return nil, inputErrorf("a name must not contain control characters")
		case seen[strings.ToLower(n)]:
			return nil, inputErrorf("%q is there twice", n)
		}
		seen[strings.ToLower(n)] = true
		out = append(out, n)
	}
	return out, nil
}
