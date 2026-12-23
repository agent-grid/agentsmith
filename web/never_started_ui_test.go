package web

import "testing"

// A job cancelled before a runner took it (SPEC.md §6 "Jobs that never
// started"): the Jobs list says "not started" with its wait and no
// duration, and the Overview's queue tile counts it apart. The mock fleet has
// one of each kind.
func TestCancelledWaitingJobs(t *testing.T) {
	got := runJS(t, cardHarness+`
const jobs = await import("./js/pages/jobs.js");
const api = (await import("./js/api.js")).api;
const list = (await api.jobs({ window: "24h", conclusion: "cancelled", limit: 200 })).items;
const never = list.filter(j => !j.ran_on);
console.log(never.length, never.every(j => j.started_at === null && j.duration_s === null && j.completed_at && j.queue_s > 60));
console.log(jobs.runnerCell(never[0]).textContent, never.map(j => j.queue_s).sort((a, b) => a - b).join(" "));
const o = await api.overview("24h");
const { count, superseded, new_event, no_newer_run } = o.jobs.cancelled_waiting;
console.log(count, superseded, new_event, no_newer_run);
const main = new Node("main"), ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
ov.view(ctx, await ov.load(ctx));
console.log(/Cancelled while waiting: 4\. Replaced by a run of a newer commit: 2\. By a new run of the same commit: 1\. No newer run: 1\./.test(main.textContent));
process.exit(0);`)
	want := "4 true\nnot started 251 391 391 660\n4 2 1 1\ntrue"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
