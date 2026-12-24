package web

import "testing"

// The Overview's Median queue time tile shows the same three lines as the
// Jobs tile's duration: average and median, the best cases (p5, p10),
// the worst (p95, p99), over the same jobs (Overview.jobs). No queue time
// at all leaves no line; a missing p99 beside a p95 is the quiet dash,
// never 0.
func TestOverviewQueueTileShowsP99(t *testing.T) {
	t.Parallel()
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
const a = await queue({ queue_mean_s: 95, queue_p5_s: 2, queue_p10_s: 4, queue_p50_s: 21, queue_p95_s: 540, queue_p99_s: 1150, queue_jobs: 212, queue_over_5m: 14, queue_over_5m_pct: 6.6 });
console.log(JSON.stringify(a.lines), /every number here is over the same jobs/.test(a.all));
const b = await queue({ queue_mean_s: 95, queue_p5_s: 2, queue_p10_s: 4, queue_p50_s: 21, queue_p95_s: 540, queue_p99_s: null, queue_over_5m_pct: null });
console.log(JSON.stringify(b.lines));
const c = await queue({ queue_mean_s: null, queue_p5_s: null, queue_p10_s: null, queue_p50_s: null, queue_p95_s: null, queue_p99_s: null });
console.log(JSON.stringify(c.lines), JSON.stringify(c.sub));
process.exit(0);`)
	want := `["Queue time: avg 1m 35s · median 21s","p5 2s · p10 4s","p95 9m 00s · p99 19m 10s","over 5 minutes 6.6% · 14 of 212 jobs"] true
["Queue time: avg 1m 35s · median 21s","p5 2s · p10 4s","p95 9m 00s · p99 – not available"]
[] ""`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
