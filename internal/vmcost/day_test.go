package vmcost

import (
	"testing"
	"time"
	_ "time/tzdata"
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	z, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return z
}

func TestDayStart(t *testing.T) {
	for _, c := range []struct{ zone, now, day, next, month, clock string }{
		{"UTC", "2026-04-30T23:59:59Z", "2026-04-30T00:00:00Z", "2026-05-01T00:00:00Z", "2026-04-01T00:00:00Z", "00:00 UTC"},
		// The day there is not the day in UTC, and neither is the month.
		{"America/New_York", "2026-05-01T03:59:59Z", "2026-04-30T04:00:00Z", "2026-05-01T04:00:00Z", "2026-04-01T04:00:00Z", "00:00 EDT (UTC−4)"},
		{"America/New_York", "2026-05-01T04:00:00Z", "2026-05-01T04:00:00Z", "2026-05-02T04:00:00Z", "2026-05-01T04:00:00Z", "00:00 EDT (UTC−4)"},
		// 23 hours, then 25, and a month that begins at the other offset.
		{"Europe/Berlin", "2026-03-29T12:00:00Z", "2026-03-28T23:00:00Z", "2026-03-29T22:00:00Z", "2026-02-28T23:00:00Z", "00:00 CET (UTC+1)"},
		{"Europe/Berlin", "2026-10-25T22:59:00Z", "2026-10-24T22:00:00Z", "2026-10-25T23:00:00Z", "2026-09-30T22:00:00Z", "00:00 CEST (UTC+2)"},
		// Midnight is skipped here, and comes twice there.
		{"Asia/Beirut", "2024-03-31T12:00:00Z", "2024-03-30T22:00:00Z", "2024-03-31T21:00:00Z", "2024-02-29T22:00:00Z", "01:00 EEST (UTC+3)"},
		{"America/Havana", "2024-11-03T12:00:00Z", "2024-11-03T04:00:00Z", "2024-11-04T05:00:00Z", "2024-11-01T04:00:00Z", "00:00 CDT (UTC−4)"},
		// Hours are recorded per UTC hour: the day begins with the first full one.
		{"Asia/Kolkata", "2026-05-10T18:59:59Z", "2026-05-09T19:00:00Z", "2026-05-10T19:00:00Z", "2026-04-30T19:00:00Z", "00:30 IST (UTC+5:30)"},
		{"Asia/Kolkata", "2026-05-10T19:00:00Z", "2026-05-10T19:00:00Z", "2026-05-11T19:00:00Z", "2026-04-30T19:00:00Z", "00:30 IST (UTC+5:30)"},
		{"Asia/Kathmandu", "2026-05-10T18:30:00Z", "2026-05-09T19:00:00Z", "2026-05-10T19:00:00Z", "2026-04-30T19:00:00Z", "00:45 UTC+5:45"},
	} {
		z := zone(t, c.zone)
		now, err := time.Parse(time.RFC3339, c.now)
		if err != nil {
			t.Fatal(err)
		}
		at := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
		day := DayStart(now, z)
		if at(day) != c.day || at(NextDay(now, z)) != c.next || at(MonthStart(now, z)) != c.month || Clock(day, z) != c.clock {
			t.Errorf("%s %s: day %s, next %s, month %s, %q; want %+v", c.zone, c.now, at(day), at(NextDay(now, z)), at(MonthStart(now, z)), Clock(day, z), c)
		}
	}
}

// Every hour of two years is in exactly one day and one month, and each day is
// at most 25 hours: nothing is counted twice, and no hour is left out.
func TestDaysCoverEveryHour(t *testing.T) {
	for _, name := range []string{"UTC", "America/New_York", "Europe/Berlin", "Asia/Beirut", "America/Havana", "Asia/Kolkata", "Australia/Lord_Howe"} {
		z := zone(t, name)
		day := DayStart(time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC), z)
		for day.Year() < 2026 {
			next := NextDay(day, z)
			if d := next.Sub(day); d < 23*time.Hour || d > 25*time.Hour {
				t.Fatalf("%s: the day from %s has %s", name, day, d)
			}
			for h := day; h.Before(next); h = h.Add(time.Hour) {
				if !DayStart(h, z).Equal(day) || !DayStart(h.Add(59*time.Minute), z).Equal(day) {
					t.Fatalf("%s: %s is not in the day from %s", name, h, day)
				}
			}
			if m := MonthStart(day, z); !m.Equal(DayStart(m, z)) || m.After(day) {
				t.Fatalf("%s: the month of %s begins at %s", name, day, m)
			}
			day = next
		}
	}
}
