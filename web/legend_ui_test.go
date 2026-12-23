package web

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// A chart legend wraps: on one line, seven entries are wider than a phone and
// the whole page scrolls sideways.
func TestLegendWraps(t *testing.T) {
	css, err := os.ReadFile("static/css/app.css")
	if err != nil {
		t.Fatal(err)
	}
	rule := regexp.MustCompile(`(?m)^\.legend \{[^}]*\}`).FindString(string(css))
	if !strings.Contains(rule, "flex-wrap: wrap;") {
		t.Fatalf(".legend rule does not wrap: %q", rule)
	}
}
