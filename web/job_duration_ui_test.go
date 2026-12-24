package web

import "testing"

// The Overview's Jobs tile shows success %, then the mean job duration
// with the median beside it on its own line, the best cases (p5, p10) on the
// next and the worst (p95, p99) on the last (Overview.jobs). With no finished
// job each is the quiet dash, never 0; with no success % the duration lines
// still show. The info tip says what is counted and what the percentiles
// mean, and each short label says it on hover.
func TestOverviewJobsTileShowsDuration(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const tile = main => {
  let found = null;
  walk(main, n => { if (!found && n.attrs && n.attrs["data-scope"] === "tile:Jobs") found = n; });
  return found;
};
async function jobs(over) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  d.ov.jobs = { ...d.ov.jobs, ...over };
  ov.view(ctx, d);
  const t = tile(main);
  const lines = [];
  walk(t, n => { if (n.classList && n.classList.contains("stat-sub-line")) lines.push(n.textContent.replace(/\s+/g, " ").trim()); });
  return { lines, all: t.textContent, main };
}
const a = await jobs({ count: 212, success_pct: 96.1, duration_mean_s: 450, duration_p5_s: 62, duration_p10_s: 95, duration_p50_s: 310, duration_p95_s: 1642, duration_p99_s: 2531, duration_max_s: 4210 });
console.log(JSON.stringify(a.lines), /queue time is not included/.test(a.all), /left out of the success rate/.test(a.all), /Skipped jobs never ran/.test(a.all), /p5 and p10 are the best cases/.test(a.all));
const tips = [];
walk(tile(a.main), n => { if (n.tag === "abbr") tips.push(n.attrs.title); });
console.log(JSON.stringify(tips));
const b = await jobs({ count: 3, success_pct: null, duration_mean_s: null, duration_p5_s: null, duration_p10_s: null, duration_p50_s: null, duration_p95_s: null, duration_p99_s: null, duration_max_s: null });
console.log(JSON.stringify(b.lines));
process.exit(0);`)
	want := `["96.1% success","Duration: avg 7m 30s · median 5m 10s","p5 1m 02s · p10 1m 35s","p95 27m 22s · p99 42m 11s · longest 1h 10m"] true true true true
["p5: 5% of jobs were at or below this.","p10: 10% of jobs were at or below this.","p95: 95% of jobs were at or below this.","p99: 99% of jobs were at or below this."]
["Duration: avg – not available · median – not available","p5 – not available · p10 – not available","p95 – not available · p99 – not available · longest – not available"]`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The mock's Overview.jobs carries the mean, over the same finished jobs as
// the median, so ?mock=1 shows the line filled in.
func TestMockJobSummaryHasMeanDuration(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const main = new Node("main");
const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
const d = await ov.load(ctx);
const j = d.ov.jobs;
console.log(typeof j.duration_mean_s === "number" && j.duration_mean_s > 0, typeof j.duration_p50_s === "number" &&
  j.duration_p5_s <= j.duration_p10_s && j.duration_p10_s <= j.duration_p50_s &&
  typeof j.queue_mean_s === "number" && j.queue_p5_s <= j.queue_p10_s && j.queue_p10_s <= j.queue_p50_s,
  typeof j.duration_p99_s === "number" && j.duration_p99_s >= j.duration_p95_s);
process.exit(0);`)
	if got != "true true true" {
		t.Fatalf("got %q", got)
	}
}
