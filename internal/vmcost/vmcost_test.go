package vmcost

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func usd(v float64) *float64 { return &v }

func TestPriceForMachine(t *testing.T) {
	p := Prices{
		{Names: []string{"*"}, ComputeUSDPerHour: usd(1)},
		{Names: []string{"build-*"}, ComputeUSDPerHour: usd(2)},
		{Names: []string{"build-*-arm"}, ComputeUSDPerHour: usd(3)},
		{Names: []string{"other", "Build-7"}, ComputeUSDPerHour: usd(4)},
		{Names: []string{"build-8"}, AddressUSDPerMonth: usd(5)},
	}
	for name, want := range map[string]float64{"mac-1": 1, "build-1": 2, "build-1-arm": 3, "BUILD-7": 4, "build-70": 2, "rebuild-1": 1} {
		if got, ok := p.ComputeUSDPerHour(name); !ok || got != want {
			t.Errorf("%s: %v %v, want %v", name, got, ok, want)
		}
	}
	// The exact row wins although it has no compute price: not known, not $2.
	if got, ok := p.ComputeUSDPerHour("build-8"); ok {
		t.Errorf("build-8 has no compute price, got %v", got)
	}
	if _, ok := p[1:].For("mac-1"); ok {
		t.Error("mac-1 matches no row")
	}
}

func TestGlob(t *testing.T) {
	for _, c := range []struct {
		pattern, s string
		want       bool
	}{
		{"a*a", "a", false}, {"a*a", "aa", true}, {"*", "", true}, {"a*b*c", "a-b-b-c", true},
		{"a*b*c", "a-c", false}, {"*-1", "build-1", true}, {"*-1", "build-11", false}, {"a**b", "ab", true},
	} {
		if got := glob(c.pattern, c.s); got != c.want {
			t.Errorf("glob(%q, %q) = %v", c.pattern, c.s, got)
		}
	}
}

func TestMonthlyPrices(t *testing.T) {
	if got := OwnedUSDPerMonth(api.VMPrice{PurchaseUSD: usd(1200), LifetimeMonths: 48}); got != 25 {
		t.Errorf("owned: %v", got)
	}
	if got := OwnedUSDPerMonth(api.VMPrice{ComputeUSDPerHour: usd(0)}); got != 0 {
		t.Errorf("owned without a purchase price: %v", got)
	}
	if got := DiskUSDPerMonth(api.VMPrice{Disks: []api.VMDisk{{USDPerMonth: usd(10)}, {USDPerMonth: usd(2.5)}}}); got != 12.5 {
		t.Errorf("disks: %v", got)
	}
}

func TestPeriods(t *testing.T) {
	now := time.Date(2026, 5, 1, 1, 30, 0, 0, time.FixedZone("", 2*3600)) // April 30, 23:30 UTC
	if got := DayStart(now); !got.Equal(time.Date(2026, 4, 30, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("day %v", got)
	}
	if got := MonthStart(now); !got.Equal(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("month %v", got)
	}
}

// Each case starts at an hour with a sample and ends with another at +until.
func TestTrack(t *testing.T) {
	const h0 = int64(1_800_000_000) // a full UTC hour
	busy, idle := int64(1), int64(0)
	for name, c := range map[string]struct {
		first         *int64
		events        []Event
		until         int64
		onS, idleS    int64
		withoutSample bool // end with Finish, not a sample
	}{
		"busy":                        {first: &busy, until: 60, onS: 60},
		"idle":                        {first: &idle, until: 60, onS: 60, idleS: 60},
		"counts not known":            {until: 60, onS: 60},
		"short gap, reboot inside":    {first: &busy, events: []Event{{h0 - 9, Boot}, {h0 + 300, Boot}}, until: 600, onS: 600},
		"long gap, no boot known":     {first: &busy, until: 7200},
		"long gap, same boot":         {first: &idle, events: []Event{{h0 - 9, Boot}}, until: 7200, onS: 7200},
		"long gap, booted inside":     {first: &idle, events: []Event{{h0 - 9, Boot}, {h0 + 7000, Boot}}, until: 7200, onS: 200},
		"stopped and started":         {first: &idle, events: []Event{{h0 + 100, PowerOff}, {h0 + 7000, PowerOn}, {h0 + 7050, Boot}}, until: 7200, onS: 300, idleS: 100},
		"sample after the stop":       {first: &busy, events: []Event{{h0 - 9, Boot}, {h0 - 5, PowerOff}, {h0 + 36000, PowerOn}, {h0 + 36030, Boot}}, until: 36060, onS: 60},
		"started after a silence":     {first: &busy, events: []Event{{h0 + 36000, PowerOn}}, until: 36060, onS: 60},
		"silent, then stopped":        {first: &idle, events: []Event{{h0 + 36000, PowerOff}}, withoutSample: true, onS: 36000},
		"silent, booted, stopped":     {first: &idle, events: []Event{{h0 + 35000, Boot}, {h0 + 36000, PowerOff}}, withoutSample: true, onS: 1000},
		"short stop":                  {first: &idle, events: []Event{{h0 + 100, PowerOff}, {h0 + 400, PowerOn}}, until: 500, onS: 200, idleS: 100},
		"stopped, never seen again":   {first: &idle, events: []Event{{h0 + 100, PowerOff}}, withoutSample: true, onS: 100, idleS: 100},
		"silent, no stop recorded":    {first: &busy, withoutSample: true},
		"event at the sample is past": {first: &busy, events: []Event{{h0, PowerOff}}, until: 60, onS: 60},
	} {
		k := &Track{Events: c.events}
		k.Sample(h0, c.first)
		if c.withoutSample {
			k.Finish()
		} else {
			k.Sample(h0+c.until, nil)
			k.Sample(h0+c.until, nil) // the same sample again adds nothing
			k.Sample(h0+1, nil)       // nor does an older one
		}
		var got Hour
		for _, h := range k.Hours {
			got.OnS, got.IdleS = got.OnS+h.OnS, got.IdleS+h.IdleS
		}
		if want := (Hour{c.onS, c.idleS}); got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
}

func TestTrackSplitsHours(t *testing.T) {
	const h0 = int64(1_800_000_000)
	idle := int64(0)
	k := &Track{}
	k.Sample(h0+3500, &idle)
	k.Sample(h0+3700, nil)
	if k.Hours[h0] != (Hour{100, 100}) || k.Hours[h0+3600] != (Hour{100, 100}) || len(k.Hours) != 2 {
		t.Errorf("%+v", k.Hours)
	}
}

func TestPendingOn(t *testing.T) {
	k := &Track{Through: 100, Started: true, Events: []Event{{50, PowerOn}, {200, PowerOff}, {300, PowerOn}, {310, Boot}}}
	if got := k.PendingOn(); got != 300 {
		t.Errorf("%d, want 300", got)
	}
	k.Events = append(k.Events, Event{400, PowerOff})
	if got := k.PendingOn(); got != 0 {
		t.Errorf("stopped again: %d, want 0", got)
	}
}
