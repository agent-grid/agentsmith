package mcp

import (
	"fmt"
	"math"
	"net/netip"
	"regexp"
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
	return clip(scrub(strings.TrimRight(b.String(), " ")), MaxText)
}

// homeMounts are where a mount's path names a person.
var homeMounts = []string{"/home", "/users", "/root", "/media", "/run/media"}

// CleanMount is Clean for a disk's mount point, the one path MCP shows: an
// alert must say which disk is full. Every part of it is cleaned on its own,
// and a mount under a home directory, which would name its user, is still
// masked whole.
func CleanMount(s string) string {
	parts := strings.Split(strings.ReplaceAll(s, `\`, "/"), "/")
	for i, p := range parts {
		parts[i] = Clean(p)
	}
	out := strings.Join(parts, "/")
	low := strings.ToLower(out)
	if len(low) > 2 && low[1] == ':' {
		low = low[2:] // a Windows drive
	}
	for _, h := range homeMounts {
		if strings.HasPrefix(low, h+"/") {
			return maskPath
		}
	}
	return clip(out, MaxText)
}

// Placeholders for what scrub removes.
const (
	maskIP     = "[ip]"
	maskPath   = "[path]"
	maskSecret = "[redacted]"
)

var (
	// AgentSmith and GitHub credentials, as internal/redact knows them.
	knownTokenRE = regexp.MustCompile(`(?i)\b(asj_|asa_|ask_|asc_|asr_|gh[pousr]_|github_pat_)[A-Za-z0-9_]{4,}`)
	// key=value or key: value where the key names a secret.
	secretKVRE = regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential|bearer|authorization)(\s*[=:]\s*|\s+)\S+`)
	// A long unbroken run of key alphabet (base64, hex, base32): a key, a
	// hash or a token. Dashes and underscores break it, so runner labels and
	// group names (ubuntu-22.04-arm64-large) are left alone.
	longRunRE = regexp.MustCompile(`[A-Za-z0-9+/=]{32,}`)
	// An absolute or home-relative path, or a Windows drive path.
	pathRE = regexp.MustCompile(`(^|[\s"'=:,;(\[{<])((?:~|\.{1,2})?/[^\s"'<>]*[^\s"'<>.,;:)\]}]|[A-Za-z]:\\[^\s"'<>]+)`)
	// Candidates for IP addresses, checked with netip before masking.
	ipv4RE = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	ipv6RE = regexp.MustCompile(`[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{0,4}){2,7}(?:%[0-9A-Za-z_.-]+)?(?:\d{1,3}(?:\.\d{1,3}){3})?`)
)

// scrub removes what a result must never hold (SPEC.md §5.5) from outside
// text: credentials and secret-shaped values, IP addresses and paths. It
// works on text a machine or GitHub reported, so it errs on the side of
// masking.
func scrub(s string) string {
	if s == "" {
		return s
	}
	s = knownTokenRE.ReplaceAllString(s, maskSecret)
	s = secretKVRE.ReplaceAllString(s, "${1}="+maskSecret)
	s = ipv4RE.ReplaceAllStringFunc(s, func(m string) string {
		if _, err := netip.ParseAddr(m); err == nil {
			return maskIP
		}
		return m
	})
	s = ipv6RE.ReplaceAllStringFunc(s, func(m string) string {
		if !strings.Contains(m, "::") && strings.Count(m, ":") < 7 && !strings.Contains(m, ".") {
			return m // not an IPv6 form (a time like 12:30:45)
		}
		host := m
		if i := strings.IndexByte(host, '%'); i >= 0 {
			host = host[:i]
		}
		if _, err := netip.ParseAddr(host); err == nil {
			return maskIP
		}
		return m
	})
	s = pathRE.ReplaceAllString(s, "${1}"+maskPath)
	s = longRunRE.ReplaceAllStringFunc(s, func(m string) string {
		// Keys, hashes and tokens mix letters and digits; a run of one
		// kind (a long name, a padding of x's) is left alone.
		if strings.ContainsAny(m, "0123456789") && strings.IndexFunc(m, unicode.IsLetter) >= 0 {
			return maskSecret
		}
		return m
	})
	return s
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
