package docs

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

const svgNS = "http://www.w3.org/2000/svg"

// svgElements is every element a diagram may contain: what mermaid-cli
// renders today plus a few inert relatives. Anything else, in any namespace,
// is refused, so a, image, animate, set, script, foreignObject and the like
// never reach the dashboard.
var svgElements = map[string]bool{
	"svg": true, "g": true, "defs": true, "style": true, "symbol": true, "use": true,
	"title": true, "desc": true, "marker": true, "clipPath": true,
	"path": true, "line": true, "polyline": true, "polygon": true, "rect": true, "circle": true, "ellipse": true,
	"text": true, "tspan": true,
	"filter": true, "feDropShadow": true, "feGaussianBlur": true, "feOffset": true, "feFlood": true,
	"feComposite": true, "feMerge": true, "feMergeNode": true,
	"linearGradient": true, "radialGradient": true, "stop": true,
}

// Named so the refusal says what was found; none is in svgElements anyway.
var forbiddenElements = map[string]bool{
	"script": true, "foreignobject": true, "iframe": true, "object": true, "embed": true,
}

// cssURL finds url( in style text or an attribute value; the reference
// inside must be a fragment (#id). CSS escapes are refused outright, so
// "u\72l(" cannot spell url( past this check.
var cssURL = regexp.MustCompile(`(?i)url\(\s*(['"]?)\s*([^'")\s]*)`)

// checkSVG parses an SVG and refuses scripts, event handlers, non-SVG
// elements, references to anything but a fragment of the same file, and
// CSS imports. It reads the XML token by token, so attribute spacing,
// quoting and case do not matter.
func checkSVG(r io.Reader) error {
	d := xml.NewDecoder(r)
	d.Strict = true
	var inStyle bool
	elements := 0
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("not well-formed XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			elements++
			local := t.Name.Local
			if forbiddenElements[strings.ToLower(local)] {
				return fmt.Errorf("<%s> element", local)
			}
			if t.Name.Space != svgNS {
				return fmt.Errorf("<%s> is not in the SVG namespace (%q)", local, t.Name.Space)
			}
			if !svgElements[local] {
				return fmt.Errorf("<%s> is not an allowed SVG element", local)
			}
			for _, a := range t.Attr {
				if err := checkAttr(local, a); err != nil {
					return err
				}
			}
			inStyle = local == "style"
		case xml.EndElement:
			inStyle = false
		case xml.CharData:
			if inStyle {
				if err := checkCSS(string(t)); err != nil {
					return fmt.Errorf("<style>: %w", err)
				}
			}
		case xml.ProcInst:
			// No <?xml-stylesheet?>; the renderer writes no XML declaration.
			return fmt.Errorf("processing instruction <?%s?>", t.Target)
		case xml.Directive:
			// No DOCTYPE, so no entities.
			return errors.New("<!DOCTYPE> or other directive")
		}
	}
	if elements == 0 {
		return errors.New("no elements")
	}
	return nil
}

func checkAttr(el string, a xml.Attr) error {
	name := a.Name.Local
	if a.Name.Space == "xmlns" || (a.Name.Space == "" && name == "xmlns") {
		return nil // namespace declarations; elements are checked by namespace
	}
	if strings.HasPrefix(strings.ToLower(name), "on") {
		return fmt.Errorf("<%s> event handler attribute %q", el, name)
	}
	if strings.EqualFold(name, "href") && !strings.HasPrefix(a.Value, "#") {
		return fmt.Errorf("<%s> %s=%q is not a fragment reference", el, name, a.Value)
	}
	if err := checkCSS(a.Value); err != nil {
		return fmt.Errorf("<%s> %s: %w", el, name, err)
	}
	return nil
}

func checkCSS(s string) error {
	if strings.Contains(strings.ToLower(s), "@import") {
		return errors.New("@import")
	}
	if strings.Contains(s, `\`) {
		return errors.New("CSS escape (backslash)")
	}
	for _, m := range cssURL.FindAllStringSubmatch(s, -1) {
		if !strings.HasPrefix(m[2], "#") {
			return fmt.Errorf("url(%s) is not a fragment reference", m[2])
		}
	}
	return nil
}

func diagramNames(t *testing.T) []string {
	t.Helper()
	names, err := fs.Glob(Diagrams, "diagrams/*.svg")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("no diagrams embedded")
	}
	return names
}

// TestDiagramsAreSafe is the guard CI runs on the committed files. With
// AGENTSMITH_DIAGRAMS_DIR set, it checks the SVGs in that directory instead:
// scripts/render-diagrams.sh points it at its staging dir before anything
// replaces docs/diagrams/.
func TestDiagramsAreSafe(t *testing.T) {
	fsys, names := fs.FS(Diagrams), []string(nil)
	if dir := os.Getenv("AGENTSMITH_DIAGRAMS_DIR"); dir != "" {
		fsys = os.DirFS(dir)
		var err error
		if names, err = fs.Glob(fsys, "*.svg"); err != nil {
			t.Fatal(err)
		}
		if len(names) == 0 {
			t.Fatalf("no SVGs in AGENTSMITH_DIAGRAMS_DIR %s", dir)
		}
	} else {
		names = diagramNames(t)
	}
	for _, n := range names {
		b, err := fs.ReadFile(fsys, n)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkSVG(bytes.NewReader(b)); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
}

var nameRE = regexp.MustCompile(`^\d\d-[a-z0-9-]+\.(light|dark)\.svg$`)

// TestDiagramsAreComplete keeps the SVGs in step with the doc's mermaid
// blocks and with the dashboard page that lists them.
func TestDiagramsAreComplete(t *testing.T) {
	names := diagramNames(t)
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
		stem := base[:strings.IndexByte(base, '.')]
		if !strings.Contains(string(page), "'"+stem+"'") {
			t.Errorf("%s: not listed in web/static/js/pages/docs.js", stem)
		}
	}
}

func TestCheckSVG(t *testing.T) {
	const open = `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="10" height="10">`
	ok := []string{
		open + `<defs><marker id="m"><path d="M0 0"/></marker></defs><path marker-end="url(#m)" style="fill: url( '#g' )"/></svg>`,
		open + `<style>#my-svg{fill:#000;}@keyframes dash{to{stroke-dashoffset:0;}}</style><use href="#m" xlink:href="#m"/></svg>`,
		open + `<g><text x="1" y="2"><tspan>on load = online</tspan></text></g></svg>`,
	}
	for i, s := range ok {
		if err := checkSVG(strings.NewReader(s)); err != nil {
			t.Errorf("ok[%d]: %v", i, err)
		}
	}
	bad := map[string]string{
		// The two the regex guard missed (PR #93 review).
		"handler, space before =":  open + `<rect onload ="alert(1)"/></svg>`,
		"single-quoted remote url": open + `<rect style='fill: url(https://example.com/x.svg#a)'/></svg>`,
		// And the rest of the policy.
		"handler, upper case":        open + `<rect ONCLICK="x"/></svg>`,
		"handler, newline":           open + "<rect\n\tonmouseover\n=\n'x'/></svg>",
		"empty script":               open + `<script/></svg>`,
		"script, other namespace":    open + `<h:script xmlns:h="http://www.w3.org/1999/xhtml"/></svg>`,
		"foreignObject":              open + `<foreignObject><div xmlns="http://www.w3.org/1999/xhtml"/></foreignObject></svg>`,
		"iframe":                     open + `<iframe/></svg>`,
		"object":                     open + `<object/></svg>`,
		"embed":                      open + `<embed/></svg>`,
		"element not allowed":        open + `<image href="#x"/></svg>`,
		"animate can set href":       open + `<animate attributeName="href" to="https://example.com"/></svg>`,
		"anchor":                     open + `<a href="#x"/></svg>`,
		"href external":              open + `<use href="https://example.com/s.svg#a"/></svg>`,
		"xlink:href external":        open + `<use xlink:href="//example.com/s.svg#a"/></svg>`,
		"href relative":              open + `<use href="other.svg#a"/></svg>`,
		"href javascript":            open + `<use href="javascript:alert(1)"/></svg>`,
		"url in attribute":           open + `<path fill="url(https://example.com/#g)"/></svg>`,
		"url unquoted in style text": open + `<style>rect{fill:url(//example.com/a.svg#g)}</style></svg>`,
		"url double-quoted":          open + `<style>rect{fill:url( "data:image/svg+xml,x" )}</style></svg>`,
		"import":                     open + `<style>@import url(#x);</style></svg>`,
		"import, upper case":         open + `<style>@IMPORT "x.css";</style></svg>`,
		"css escape":                 open + `<style>rect{fill:u\72l(https://example.com/)}</style></svg>`,
		"doctype":                    `<!DOCTYPE svg [<!ENTITY x "y">]>` + open + `</svg>`,
		"stylesheet PI":              `<?xml-stylesheet href="https://example.com/x.css"?>` + open + `</svg>`,
		"not svg namespace":          `<svg><rect/></svg>`,
		"not XML":                    open + `<rect></svg>`,
		"empty":                      ``,
	}
	for name, s := range bad {
		if err := checkSVG(strings.NewReader(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
