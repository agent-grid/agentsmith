package server

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

const (
	maxCloudCostRows = 20000
	maxCloudCostBody = 4 << 20
	maxCloudCostName = 100
	maxCloudCostUSD  = 1e6
	dayFormat        = "2006-01-02"
)

// handleCloudCosts: GET /api/ui/cloud-costs (SPEC.md §3.9).
func (s *Server) handleCloudCosts(w http.ResponseWriter, r *http.Request) {
	out, err := s.cloudCosts(r.Context(), s.Now().UTC())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCloudCostsPut: PUT /api/ui/cloud-costs. It replaces the days it names.
func (s *Server) handleCloudCostsPut(w http.ResponseWriter, r *http.Request) {
	var in api.CloudCostsPut
	if !readObject(w, r, &in, maxCloudCostBody) {
		return
	}
	now := s.Now().UTC()
	rows, err := cleanCloudCosts(in.Rows, now)
	if err == nil {
		err = s.Store.PutCloudCosts(r.Context(), rows, now)
	}
	if err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	s.handleCloudCosts(w, r)
}

// cleanCloudCosts validates imported rows and adds up those with the same day,
// service and region. Errors name a row's number, never its content.
func cleanCloudCosts(in []api.CloudCostRow, now time.Time) ([]api.CloudCostRow, error) {
	if len(in) == 0 || len(in) > maxCloudCostRows {
		return nil, inputErrorf("send 1–%d rows", maxCloudCostRows)
	}
	last := now.AddDate(0, 0, 1).Format(dayFormat) // a cloud's clock may be ahead
	at := map[api.CloudCostRow]int{}
	var out []api.CloudCostRow
	for i, r := range in {
		n := i + 1
		if _, err := time.Parse(dayFormat, r.Day); err != nil || r.Day < "2000" || r.Day > last {
			return nil, inputErrorf("row %d: day must be a past date such as 2026-05-10", n)
		}
		r.Service, r.Region = strings.TrimSpace(r.Service), strings.ToLower(strings.TrimSpace(r.Region))
		for _, v := range []string{r.Service, r.Region} {
			if v == "" || !printable(v) || utf8.RuneCountInString(v) > maxCloudCostName {
				return nil, inputErrorf("row %d: service and region must be 1–%d characters, without control characters", n, maxCloudCostName)
			}
		}
		if !(r.USD >= -maxCloudCostUSD && r.USD <= maxCloudCostUSD) {
			return nil, inputErrorf("row %d: usd is out of range", n)
		}
		key := r
		key.USD = 0
		if j, ok := at[key]; ok {
			out[j].USD += r.USD
			continue
		}
		at[key] = len(out)
		out = append(out, r)
	}
	return out, nil
}

func (s *Server) cloudCosts(ctx context.Context, now time.Time) (*api.CloudCosts, error) {
	out, err := s.Store.CloudCosts(ctx)
	if err != nil || len(out.Days) == 0 {
		return out, err
	}
	since, err := s.Store.MachineHoursSince(ctx)
	if err != nil || since.IsZero() {
		return out, err
	}
	prices, err := s.Store.VMPrices(ctx)
	if err != nil || len(prices) == 0 {
		return out, err
	}
	first, err := time.Parse("2006-01", out.Month)
	if err != nil {
		return nil, err
	}
	// Whole days only: today is not over, and a day before the first recorded
	// hour would look cheap.
	// The cloud bills UTC days.
	today, end := vmcost.DayStart(now, time.UTC), first.AddDate(0, 1, 0)
	if today.Before(end) {
		end = today
	}
	days, err := s.Store.MachineDays(ctx, first, end)
	if err != nil {
		return nil, err
	}
	type estimate struct {
		usd              float64
		priced, unpriced int // machines that were on
	}
	estimates := map[string]*estimate{}
	for _, d := range days {
		e := estimates[d.Day.Format(dayFormat)]
		if e == nil {
			e = &estimate{}
			estimates[d.Day.Format(dayFormat)] = e
		}
		p, _ := prices.For(d.Name)
		if p.PurchaseUSD != nil {
			continue // owned: on no cloud's bill
		}
		t := periodCost(d.MachineOn, p, d.Day, d.Day.AddDate(0, 0, 1))
		e.usd += t.TotalUSD
		e.unpriced += t.Unpriced
		if d.OnS > 0 && t.Unpriced == 0 {
			e.priced++
		}
	}
	loose := 0.0
	for _, p := range prices {
		if p.Unattached {
			loose += float64(len(p.Names)) * vmcost.DiskUSDPerMonth(p) / vmcost.HoursPerMonth * 24
		}
	}
	for i, d := range out.Days {
		at, err := time.Parse(dayFormat, d.Day)
		if err != nil {
			return nil, err
		}
		e := estimates[d.Day]
		if e == nil || !at.Before(today) || at.Before(since) {
			continue
		}
		out.Days[i].Unpriced = e.unpriced
		if e.unpriced == 0 || e.priced > 0 {
			usd := e.usd + loose
			out.Days[i].EstimateUSD = &usd
		}
	}
	return out, nil
}
