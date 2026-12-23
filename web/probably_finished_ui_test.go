package web

import (
	"strings"
	"testing"
)

// #556: probably finished jobs (?mock=finished) are out of the running count,
// and the lists say so with the time, in place of a running time.
func TestProbablyFinishedJobs(t *testing.T) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
Object.assign(location, { search: "?mock=finished" });
const { mockMode } = await import("./js/api.js");
console.log("mode: " + mockMode());
const main = await overview("finished");
console.log(scopeText(main, "tile:Running") + "\n" + livePanel(main));
const { statusCell } = await import("./js/pages/jobs.js");
const { durCell } = await import("./js/ui.js");
const list = await handle("GET", "/api/ui/jobs?status=in_progress", null, "finished");
const marked = list.items.filter(j => j.probably_finished_at);
console.log("jobs: " + list.items.length + " " + marked.length + " " + marked.some(j => j.last_known) + " " + squash(statusCell(marked[0])));
// Confirmed by a current sync too: never an elapsed time.
console.log("current: " + squash(durCell({ ...marked[0], unconfirmed: false })));
process.exit(0);`)
	for _, want := range []string{
		"mode: finished", " 13 As of ", "All on your own runners. 3 more probably finished.",
		"13 running · 133 waiting · 3 probably finished", "probably finished", "Runner went idle ", ", waiting for GitHub to confirm", "Had run ",
		"jobs: 16 3 false Probably finished", "current: Runner went idle ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q", want)
		}
	}
	if n := strings.Count(got, "waiting for GitHub to confirm"); n != 4 {
		t.Errorf("%d cells wait for GitHub, want 3 rows and the last", n)
	}
	if t.Failed() {
		t.Log(got)
	}
}
