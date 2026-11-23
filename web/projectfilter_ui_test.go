package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runProjectStateJS(t *testing.T, body string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "check.mjs")
	if err := os.WriteFile(script, []byte(`import { resolve, parse, label, search } from "./js/projectstate.js";`+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The project filter's state (SPEC §7.1): the URL wins and is remembered,
// the remembered filter fills an empty URL, the old ?repo= reads as the
// filter, unwatched and malformed names are dropped, clearing clears both.
func TestProjectFilterState(t *testing.T) {
	out := runProjectStateJS(t, `
const watched = ["acme/web", "acme/api", "acme/docs"];
const show = (name, r) => console.log(name + " repos=" + r.repos.join(",") + " url=" + r.url + " remember=" + (r.remember === null ? "-" : JSON.stringify(r.remember)));
show("url wins", resolve({ urlRepos: "acme/web", stored: "acme/api", watched }));
show("stored fills", resolve({ urlRepos: null, stored: "acme/api,acme/web", watched }));
show("nothing", resolve({ urlRepos: null, stored: "", watched }));
show("legacy repo=", resolve({ urlRepos: null, urlRepo: "Acme/API", stored: "acme/web", watched }));
show("unwatched dropped", resolve({ urlRepos: "acme/web,other/x,../y,bad", stored: "", watched }));
show("stale stored", resolve({ urlRepos: null, stored: "gone/repo", watched }));
show("cleared url", resolve({ urlRepos: "", stored: "acme/web", watched }));
show("settings unknown", resolve({ urlRepos: "other/x", stored: "", watched: null }));
console.log("cap " + parse(Array.from({ length: 25 }, (_, i) => "o/r" + i).join(",")).length);
console.log("labels " + [label([]), label(["acme/web"]), label(["a/b", "c/d", "e/f"])].join("|"));
console.log("search " + search(watched, "AP").join(","));`)
	want := strings.Join([]string{
		`url wins repos=acme/web url=acme/web remember="acme/web"`,
		`stored fills repos=acme/api,acme/web url=acme/api,acme/web remember=-`,
		`nothing repos= url= remember=-`,
		`legacy repo= repos=acme/api url=acme/api remember="acme/api"`,
		`unwatched dropped repos=acme/web url=acme/web remember="acme/web"`,
		`stale stored repos= url= remember=""`,
		`cleared url repos= url= remember=""`,
		`settings unknown repos=other/x url=other/x remember="other/x"`,
		`cap 20`,
		`labels All projects|acme/web|3 projects`,
		`search acme/api`,
	}, "\n")
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}

// The Jobs page has no Repo dropdown of its own: the global picker
// replaces it, and its old ?repo= links become ?repos=.
func TestJobsPageHasNoRepoDropdown(t *testing.T) {
	src, err := os.ReadFile("static/js/pages/jobs.js")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if strings.Contains(s, "select('repo'") || strings.Contains(s, "'repo', 'workflow'") {
		t.Fatal("jobs.js still has a Repo filter")
	}
	if !strings.Contains(s, "projects.picker(") || !strings.Contains(s, "selection(ctx, { legacy: true })") {
		t.Fatal("jobs.js does not use the global project picker")
	}
	repos, err := os.ReadFile("static/js/pages/repos.js")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(repos), "#/jobs?repo=") {
		t.Fatal("repos.js still links to Jobs with ?repo=")
	}
}
