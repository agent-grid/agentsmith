package web

import "testing"

// A job cancelled before a runner took it (SPEC.md §6 "Jobs that never
// started"): the Jobs list says "not started" with its wait and no
// duration, and the Overview's queue tile counts it apart. The mock fleet has
// one of each kind.
func TestCancelledWaitingJobs(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const jobs = await import("./js/pages/jobs.js");
const api = (await import("./js/api.js")).api;
const list = (await api.jobs({ window: "24h", conclusion: "cancelled", limit: 200 })).items;
const never = list.filter(j => !j.ran_on);
console.log(never.length, never.every(j => j.started_at === null && j.duration_s === null && j.completed_at && j.queue_s > 60));
console.log(jobs.runnerCell(never[0]).textContent, never.map(j => j.queue_s).sort((a, b) => a - b).join(" "));
const o = await api.overview("24h");
const { count, superseded, not_superseded } = o.jobs.cancelled_waiting;
console.log(count, superseded, not_superseded);
const j = o.jobs;
console.log(j.queue_jobs >= j.count - 20, j.queue_over_5m >= 3, Math.abs(j.queue_over_5m_pct - 100 * j.queue_over_5m / j.queue_jobs) < 0.06);
const main = new Node("main"), ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
ov.view(ctx, await ov.load(ctx));
console.log(/Cancelled while waiting: 4\. Replaced by a newer run of the same branch, workflow and event: 3\. Not replaced: 1\./.test(main.textContent),
  /Jobs cancelled while waiting for a self-hosted runner count too/.test(main.textContent), /\d%\s+waited over 5\s+minutes\./.test(main.textContent));
process.exit(0);`)
	want := "4 true\nnot started 251 391 391 660\n4 3 1\ntrue true true\ntrue true true"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
