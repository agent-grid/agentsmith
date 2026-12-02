package web

import "testing"

// The Overview's Median queue time tile shows the 95th percentile, then the
// 99th on its own line below it, over the same jobs (Overview.jobs). No
// queue time at all leaves no line; a missing 99th beside a 95th is the
// quiet dash, never 0.
func TestOverviewQueueTileShowsP99(t *testing.T) {
	got := runJS(t, cardHarness+`
const tile = main => {
  let found = null;
  walk(main, n => { if (!found && n.attrs && n.attrs["data-scope"] === "tile:Median queue time") found = n; });
  return found;
};
async function queue(jobs) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  d.ov.jobs = { ...d.ov.jobs, ...jobs };
  ov.view(ctx, d);
  const t = tile(main);
  const lines = [];
  let sub = null;
  walk(t, n => {
    if (n.classList && n.classList.contains("stat-sub-line")) lines.push(n.textContent.replace(/\s+/g, " ").trim());
    if (n.classList && n.classList.contains("stat-sub")) sub = n;
  });
  return { lines, sub: sub ? sub.textContent.replace(/\s+/g, " ").trim() : null, all: t.textContent };
}
const a = await queue({ queue_p50_s: 21, queue_p95_s: 540, queue_p99_s: 1150 });
console.log(JSON.stringify(a.lines), /99th percentiles are over the same jobs/.test(a.all));
const b = await queue({ queue_p50_s: 21, queue_p95_s: 540, queue_p99_s: null });
console.log(JSON.stringify(b.lines));
const c = await queue({ queue_p50_s: null, queue_p95_s: null, queue_p99_s: null });
console.log(JSON.stringify(c.lines), JSON.stringify(c.sub));
process.exit(0);`)
	want := `["95th percentile 9m 00s","99th percentile 19m 10s"] true
["95th percentile 9m 00s","99th percentile – not available"]
[] ""`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
