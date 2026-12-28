package web

import (
	"strings"
	"testing"
)

// Every figure of the Overview's Live now and Last hour cards that counts
// something with a list of its own is a link to that list, filtered. Those
// that are not are named here too, so a new figure has to pick a side.
func TestOverviewFiguresAreLinks(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const { OWN_NO_AGENT } = await import("./js/providers.js");
const main = new Node("main"), ctx = { main, query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
const d = await ov.load(ctx);
d.machines = [];
const group = { repo: "acme/web", labels: ["self-hosted", "gpu"], jobs: 3, oldest_created_at: new Date(Date.now() - 6e5).toISOString(), matching: [], idle: [], cause: "x" };
Object.assign(d.ov, { live_runners: { busy: 0, idle_machines: 16 }, machines: { total: 28, online: 25, busy: 9, offline: 2, draining: 1 }, runners: { total: 65, online: 50, busy: 32, offline: 15 },
  waiting: { jobs: 3, groups: [group], idle_runners: 18 }, running: [],
  live: { total: 12, waiting: 3, queued: 3, oldest_created_at: group.oldest_created_at, running: 9, running_fleet: 5, running_own_no_agent: 2, unconfirmed: 0, probably_finished: 1 },
  runner_minutes: { fleet: 70 }, providers: [{ provider: OWN_NO_AGENT, minutes: 10, jobs: 2 }, { provider: "github", name: "GitHub-hosted", minutes: 20, jobs: 3 }] });
ov.view(ctx, d);
const text = n => n.textContent.replace(/\s+/g, " ").trim();
const has = (n, c) => n.classList && n.classList.contains(c);
walk(main, tile => {
  const id = tile.attrs && tile.attrs["data-scope"];
  if (!id || !id.startsWith("tile:")) return;
  const tips = new Set();
  walk(tile, k => { if (has(k, "infotip-pop")) walk(k, x => tips.add(x)); });
  walk(tile, k => {
    if (tips.has(k)) return;
    const figure = has(k, "stat-value") || has(k, "stat-fig") || has(k, "stat-link");
    if (k.tag === "a") console.log(id.slice(5) + ": " + text(k) + " -> " + k.attrs.href + (figure ? "" : " NOT A FIGURE"));
    else if (figure) console.log(id.slice(5) + ": " + text(k) + " -> none");
  });
});
process.exit(0);`)
	want := `Machines online: 25 of 28 -> #/machines?status=online
Machines online: 9 with busy runners -> none
Machines online: 16 all idle -> none
Busy runners: 32 of 50 -> #/machines
Busy runners: 18 idle -> #/machines
Busy runners: 15 offline -> #/machines
Busy runners: 3 jobs no runner -> #/jobs?window=7d&status=queued
Waiting for a runner: 3 -> #/jobs?window=7d&status=queued
Running: 9 -> #/jobs?window=7d&status=running
Running: 5 with agent -> #/jobs?window=7d&status=running&provider=fleet
Running: 2 without -> #/jobs?window=7d&status=running&provider=own-no-agent
Running: 2 elsewhere -> none
Running: 1 likely done -> #/jobs?window=7d&status=likely_done`
	live, _, _ := strings.Cut(got, "\nJobs")
	if live != want {
		t.Errorf("Live now:\n%s\nwant:\n%s", live, want)
	}
	// Last hour: the counts open their jobs; a percentile, a share and the
	// total of minutes have no list.
	rest := got[len(live):]
	for _, line := range []string{
		" -> #/jobs?window=24h&provider=fleet\nJob length:",
		"Minutes: 10 without agent -> #/jobs?window=24h&provider=own-no-agent",
		"Minutes: 20 GitHub-hosted -> #/jobs?window=24h&provider=github",
	} {
		if !strings.Contains(rest, line) {
			t.Errorf("Last hour lacks %q:\n%s", line, rest)
		}
	}
	if n := strings.Count(rest, "-> none"); n != 10 || strings.Contains(got, "NOT A FIGURE") {
		t.Errorf("Last hour: %d figures without a link, want 10:\n%s", n, rest)
	}
}
