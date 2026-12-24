package web

import (
	"strings"
	"testing"
)

// 218 jobs wait and 30 run, more than the 200 rows of the live list: every
// number on the Overview is exact, and only the Live jobs table says it is
// cut, with a link to the Jobs page. The same once they are only last known.
func TestLiveTotalsPastTheListCap(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const read = main => {
  console.log(["tile:Waiting for a runner", "tile:Running", "tile:Busy runners", "live-cut", "stale"].map(k => k + ": " + scopeText(main, k)).join("\n"));
  let now = "", link = "", rows = 0;
  walk(main, n => {
    if (n.classList && n.classList.contains("lane-now")) now = squash(n);
    if (n.tag === "section" && squash(n).startsWith("Live jobs")) walk(n, x => {
      if (x.tag === "a" && squash(x) === "View in Jobs") link = x.getAttribute("href");
      if (x.tag === "tr") rows++;
    });
  });
  console.log("live jobs: " + livePanel(main).slice(0, 200) + "\nlink: " + link + "\nrows: " + rows + "\nchart: " + now);
};
const main = await overview("backlog");
read(main);
console.log("plus: " + /\b\d+\+/.test(squash(main)));
console.log("--");
read(await overview("backlog", o => { o.github = { configured: true, stale: true, last_success_at: new Date(Date.now() - 480e3).toISOString(), next_retry_at: new Date(Date.now() + 600e3).toISOString(), pause_reason: "budget" };
  Object.assign(o.waiting, { stale: true, as_of: o.github.last_success_at });
  o.running = o.running.map(j => ({ ...j, unconfirmed: true, last_known: true })); }));
console.log("--");
read(await overview("paused"));
process.exit(0);`)
	p := strings.Split(got, "\n--\n")
	if len(p) != 3 {
		t.Fatalf("output:\n%s", got)
	}
	for i, wants := range [][]string{
		{" 218 The oldest has waited ", " 30 All on your own runners.", "live-cut: Showing the first 200 of 248", "30 running · 218 waiting Showing the first 200 of 248 View in Jobs", "link: #/jobs?window=7d\n", "rows: 201", "chart: 218 waiting now", "plus: false"},
		{" 218 As of ", " 30 As of ", "218 jobs were waiting as of ", "Showing the first 200 of 248"},
		{" 133 As of ", " 16 As of ", "live-cut: \n", "link: \n"},
	} {
		for _, want := range wants {
			if !strings.Contains(p[i], want) {
				t.Errorf("page %d lacks %q in\n%s", i, want, p[i])
			}
		}
	}
	if strings.Contains(p[1], "waiting now") {
		t.Errorf("an old count is said as now:\n%s", p[1])
	}
}

// The mock's project filter narrows the totals like the server's.
func TestMockLiveTotalsFollowTheProjectFilter(t *testing.T) {
	t.Parallel()
	got := runJS(t, mockPrelude+`
const all = await handle("GET", "/api/ui/overview?window=1h", null, "backlog");
let sum = 0;
for (const r of ["acme/web", "acme/api"]) {
  const o = await handle("GET", "/api/ui/overview?window=1h&repos=" + r, null, "backlog");
  if (o.live.waiting !== o.waiting.jobs) console.log(r + ": " + o.live.waiting + " " + o.waiting.jobs);
  sum += o.live.total;
}
console.log([all.live.total, all.live.waiting, all.live.running, all.live.running_fleet, all.waiting.jobs, all.running.length, sum].join(" "));`)
	if want := "248 218 30 30 218 200 248"; strings.TrimSpace(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
