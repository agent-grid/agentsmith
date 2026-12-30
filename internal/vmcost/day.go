package vmcost

import (
	"fmt"
	"time"
)

// DayStart is where now's day in zone begins: its first full UTC hour, because
// hours are recorded per UTC hour. That is midnight in every zone whose offset
// is a number of whole hours; with 30 or 45 minutes more it is the first full
// UTC hour after midnight, and the minutes before it belong to the day before.
// So every hour is in exactly one day. A day has 23 or 25 hours when the
// clocks change.
func DayStart(now time.Time, zone *time.Location) time.Time {
	return periodStart(now, zone, func(a, b time.Time) bool { return a.Year() == b.Year() && a.YearDay() == b.YearDay() })
}

// MonthStart is where now's month in zone begins, on the DayStart of its first day.
func MonthStart(now time.Time, zone *time.Location) time.Time {
	return periodStart(now, zone, func(a, b time.Time) bool { return a.Year() == b.Year() && a.Month() == b.Month() })
}

// NextDay is the DayStart of the day after now's.
func NextDay(now time.Time, zone *time.Location) time.Time {
	day := DayStart(now, zone)
	for h := day.Add(time.Hour); ; h = h.Add(time.Hour) {
		if next := DayStart(h, zone); next.After(day) {
			return next
		}
	}
}

// periodStart goes back hour by hour, which needs no rule for a midnight that
// a clock change skips or repeats.
func periodStart(now time.Time, zone *time.Location, same func(a, b time.Time) bool) time.Time {
	h := now.UTC().Truncate(time.Hour)
	for in := h.In(zone); same(h.Add(-time.Hour).In(zone), in); {
		h = h.Add(-time.Hour)
	}
	return h
}

// Clock is t as a clock in zone shows it, with the zone: "00:00 CET (UTC+1)".
func Clock(t time.Time, zone *time.Location) string {
	name, s := t.In(zone).Zone()
	at := t.In(zone).Format("15:04 ")
	if s == 0 {
		return at + "UTC"
	}
	sign := "+"
	if s < 0 {
		sign, s = "\u2212", -s
	}
	offset := fmt.Sprintf("UTC%s%d", sign, s/3600)
	if m := s % 3600 / 60; m != 0 {
		offset += fmt.Sprintf(":%02d", m)
	}
	// Zones without a short name have their offset there, such as "+0545".
	if name == "" || name[0] == '+' || name[0] == '-' {
		return at + offset
	}
	return at + name + " (" + offset + ")"
}
