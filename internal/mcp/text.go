package mcp

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxText is the cap on one outside string in a result.
const MaxText = 128

// Clean makes outside text (names, branches, workflows, labels, hostnames)
// safe to hand to an agent as data: control, bidi and invisible characters
// are removed, whitespace runs become one space, and the result is cut to
// MaxText bytes with "…".
func Clean(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if r == utf8.RuneError || invisible(r) {
			continue
		}
		if unicode.IsSpace(r) {
			if !space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return clip(strings.TrimRight(b.String(), " "), MaxText)
}

// invisible reports control, format (bidi, zero-width) and other
// non-printing characters.
func invisible(r rune) bool {
	switch {
	case unicode.IsControl(r) && !unicode.IsSpace(r):
		return true
	case unicode.Is(unicode.Cf, r), unicode.Is(unicode.Co, r), unicode.Is(unicode.Cs, r):
		return true
	case r == ' ' || r == ' ':
		return true
	case r >= '︀' && r <= '️', r >= 0xe0100 && r <= 0xe01ef: // variation selectors
		return true
	case r == 'ᅟ' || r == 'ᅠ' || r == 'ㅤ' || r == 'ﾠ': // Hangul fillers
		return true
	}
	return !unicode.IsPrint(r) && !unicode.IsSpace(r)
}

// clip cuts s to at most n bytes on a rune boundary, ending in "…" when cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const ell = "…"
	cut := n - len(ell)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ell
}

func sprintf(format string, args ...any) string { return fmt.Sprintf(format, args...) }

// Time is a UTC instant written to the second, with no fraction.
type Time time.Time

// MarshalJSON implements json.Marshaler.
func (t Time) MarshalJSON() ([]byte, error) {
	return []byte(`"` + time.Time(t).UTC().Format("2006-01-02T15:04:05Z") + `"`), nil
}

// TimePtr converts a *time.Time; nil stays nil, so the field is left out.
func TimePtr(t *time.Time) *Time {
	if t == nil || t.IsZero() {
		return nil
	}
	v := Time(*t)
	return &v
}

// Pct is a percentage written with one decimal.
type Pct float64

// MarshalJSON implements json.Marshaler.
func (p Pct) MarshalJSON() ([]byte, error) {
	f := float64(p)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		f = 0
	}
	return []byte(strconv.FormatFloat(math.Round(f*10)/10, 'f', 1, 64)), nil
}

// PctPtr converts a *float64; nil stays nil.
func PctPtr(f *float64) *Pct {
	if f == nil || math.IsNaN(*f) || math.IsInf(*f, 0) {
		return nil
	}
	v := Pct(*f)
	return &v
}

// Seconds rounds a duration in seconds to whole seconds; nil stays nil.
func Seconds(f *float64) *int64 {
	if f == nil || math.IsNaN(*f) || math.IsInf(*f, 0) {
		return nil
	}
	v := int64(math.Round(*f))
	return &v
}
