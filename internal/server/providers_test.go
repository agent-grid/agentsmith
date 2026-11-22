package server

import (
	"reflect"
	"testing"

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
