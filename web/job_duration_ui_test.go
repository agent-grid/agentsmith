package web

import "testing"

// The Overview's Fleet jobs tile shows success %, then the mean job duration
// with the median beside it on its own line (Overview.jobs). With no
// finished job both are the quiet dash, never 0; with no success % the
// duration line still shows. The info tip says what is counted.
func TestOverviewJobsTileShowsDuration(t *testing.T) {
	got := runJS(t, cardHarness+`
const tile = main => {
  let found = null;
  walk(main, n => { if (!found && n.attrs && n.attrs["data-scope"] === "tile:Fleet jobs") found = n; });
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
  return { lines, all: t.textContent };
}
const a = await jobs({ count: 212, success_pct: 96.1, duration_mean_s: 450, duration_p50_s: 310 });
console.log(JSON.stringify(a.lines), /queue time is not included/.test(a.all), /left out of the success rate/.test(a.all), /Skipped jobs never ran/.test(a.all));
const b = await jobs({ count: 3, success_pct: null, duration_mean_s: null, duration_p50_s: null });
console.log(JSON.stringify(b.lines));
process.exit(0);`)
	want := `["96.1% success","Duration: avg 7m 30s · median 5m 10s"] true true true
["Duration: avg – not available · median – not available"]`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The mock's Overview.jobs carries the mean, over the same finished jobs as
// the median, so ?mock=1 shows the line filled in.
func TestMockJobSummaryHasMeanDuration(t *testing.T) {
	got := runJS(t, cardHarness+`
const main = new Node("main");
const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
const d = await ov.load(ctx);
const j = d.ov.jobs;
console.log(typeof j.duration_mean_s === "number" && j.duration_mean_s > 0, typeof j.duration_p50_s === "number");
process.exit(0);`)
	if got != "true true" {
		t.Fatalf("got %q", got)
	}
}
