package server

import (
	"reflect"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestProviderUsage(t *testing.T) {
	d := func(s float64) *float64 { return &s }
	rec := func(p string, s *float64) store.JobRecord {
		return store.JobRecord{Job: api.Job{Provider: p, DurationS: s}}
	}
	got := providerUsage([]store.JobRecord{
		rec(api.ProviderOther, d(60)), rec(api.ProviderFleet, d(600)), rec("", nil),
		rec(api.ProviderBlacksmith, d(120)), rec(api.ProviderBlacksmith, d(180)), rec(api.ProviderGitHub, nil),
	})
	want := []api.ProviderUsage{
		{Provider: api.ProviderGitHub, Name: "GitHub-hosted", Jobs: 1},
		{Provider: api.ProviderBlacksmith, Name: "Blacksmith", Jobs: 2, Minutes: 5},
		{Provider: api.ProviderOther, Name: "Other", Jobs: 1, Minutes: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("providerUsage = %+v, want %+v", got, want)
	}
	if got := providerUsage(nil); got == nil || len(got) != 0 {
		t.Errorf("empty window = %#v, want []", got)
	}
}

func TestOutsideBusy(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	at := func(m int) *time.Time { v := t0.Add(time.Duration(m) * time.Minute); return &v }
	points := []api.OverviewPt{{T: t0}, {T: t0.Add(5 * time.Minute)}}
	outsideBusy(points, []store.JobRecord{
		{Job: api.Job{Provider: api.ProviderBlacksmith, StartedAt: at(0), CompletedAt: at(5)}},
		{Job: api.Job{Provider: api.ProviderOther, StartedAt: at(5)}}, // still running at now
		{Job: api.Job{Provider: api.ProviderFleet, StartedAt: at(0), CompletedAt: at(10)}},
	}, 5*time.Minute, t0.Add(10*time.Minute))
	if *points[0].OutsideBusyRunners != 1 || *points[1].OutsideBusyRunners != 1 {
		t.Fatalf("busy = %v, %v", *points[0].OutsideBusyRunners, *points[1].OutsideBusyRunners)
	}
}
