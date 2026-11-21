package docs

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

// unsafeSVG matches what must never reach the dashboard: scripts, event
// handlers, foreignObject (HTML inside SVG) and references to other origins.
var unsafeSVG = regexp.MustCompile(`(?i)<script|foreignObject|\son[a-z]+=|@import|(href|src)="(https?:)?//|url\(["']?(https?:)?//`)

var nameRE = regexp.MustCompile(`^\d\d-[a-z0-9-]+\.(light|dark)\.svg$`)

func TestDiagramsAreSafeAndComplete(t *testing.T) {
	names, err := fs.Glob(Diagrams, "diagrams/*.svg")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile("how-it-works.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := strings.Count(string(doc), "\n```mermaid\n")
	if len(names) != 2*blocks {
		t.Fatalf("%d SVGs for %d mermaid blocks; run scripts/render-diagrams.sh", len(names), blocks)
	}
	page, err := os.ReadFile("../web/static/js/pages/docs.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		base := strings.TrimPrefix(n, "diagrams/")
		if !nameRE.MatchString(base) {
			t.Errorf("%s: name is not NN-name.light|dark.svg", base)
		}
		b, err := fs.ReadFile(Diagrams, n)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(b), "<svg ") {
			t.Errorf("%s: does not start with <svg", base)
		}
		if m := unsafeSVG.Find(b); m != nil {
			t.Errorf("%s: contains %q", base, m)
		}
		stem := base[:strings.IndexByte(base, '.')]
		if !strings.Contains(string(page), "'"+stem+"'") {
			t.Errorf("%s: not listed in web/static/js/pages/docs.js", stem)
		}
	}
}
