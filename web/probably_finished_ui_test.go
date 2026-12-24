package web

import (
	"strings"
	"testing"
)

// #556: probably finished jobs (?mock=finished) are out of the running count,
// and the lists say so with the time, in place of a running time.
func TestProbablyFinishedJobs(t *testing.T) {
	t.Parallel()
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

// With every running job probably finished, the Running tile doesn't say that
// nothing was running, nor that there are "more".
func TestAllRunningProbablyFinished(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const all = n => o => { Object.assign(o.live, { total: o.live.waiting + n, running: 0, running_fleet: 0, running_own_no_agent: 0, probably_finished: n }); };
const current = n => o => { all(n)(o); o.github = { configured: true, last_success_at: new Date().toISOString() }; delete o.waiting.stale; };
for (const tweak of [all(16), all(1), current(16), current(1)]) console.log(scopeText(await overview("finished", tweak), "tile:Running"));
process.exit(0);`)
	lines := strings.Split(strings.TrimSpace(got), "\n")
	wants := []string{
		"16 were running then; all have probably finished since.",
		"1 was running then; it has probably finished since.",
		"GitHub still shows 16 running; all have probably finished.",
		"GitHub still shows 1 running; it has probably finished.",
	}
	if len(lines) != len(wants) {
		t.Fatalf("output:\n%s", got)
	}
	for i, want := range wants {
		if !strings.Contains(lines[i], want) || !strings.Contains(lines[i], "outside it. 0 ") {
			t.Errorf("lacks a 0 and %q in\n%s", want, lines[i])
		}
		for _, bad := range []string{"Nothing", " more "} {
			if strings.Contains(lines[i], bad) {
				t.Errorf("says %q in\n%s", bad, lines[i])
			}
		}
	}
}
