package web

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// A chart legend wraps: on one line, seven entries are wider than a phone and
// the whole page scrolls sideways.
// This only reads the CSS text; the widths are checked by eye in a browser.
func TestLegendWraps(t *testing.T) {
	t.Parallel()
	css, err := os.ReadFile("static/css/app.css")
	if err != nil {
		t.Fatal(err)
	}
	rule := regexp.MustCompile(`(?m)^\.legend \{[^}]*\}`).FindString(string(css))
	if !strings.Contains(rule, "flex-wrap: wrap;") {
		t.Fatalf(".legend rule does not wrap: %q", rule)
	}
}

// The scope chips beside a card title stay readable: the row wraps, and a chip
// wider than the card wraps its text instead of being cut off. This only reads
// the CSS text; the widths are checked by eye in a browser.
func TestTitleChipsStayReadable(t *testing.T) {
	t.Parallel()
	css, err := os.ReadFile("static/css/app.css")
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile(`(?m)^\.stat-label:has\(> \.fleet-wide\) \{[^}]*\}`).FindString(string(css))
	if !strings.Contains(row, "flex-wrap: wrap;") {
		t.Errorf("a card title row with chips does not wrap: %q", row)
	}
	chip := regexp.MustCompile(`(?m)^\.stat-label > \.fleet-wide \{[^}]*\}`).FindString(string(css))
	if !strings.Contains(chip, "white-space: normal;") || strings.Contains(chip, "ellipsis") {
		t.Errorf("a chip beside a card title can be cut off: %q", chip)
	}
}
