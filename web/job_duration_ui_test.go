package web

import "testing"

// The mock's Overview.jobs carries the mean, over the same finished jobs as
// the median, so ?mock=1 shows the rows filled in, and its counts fit together.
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
  typeof j.duration_p99_s === "number" && j.duration_p99_s >= j.duration_p95_s && j.duration_max_s >= j.duration_p99_s,
  j.duration_jobs > 0 && j.duration_jobs <= j.count && j.failed + j.cancelled < j.count);
process.exit(0);`)
	if got != "true true true true" {
		t.Fatalf("got %q", got)
	}
}
