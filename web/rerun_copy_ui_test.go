package web

import "testing"

// The Jobs list marks a re-run copy (Job.copied, SPEC.md §6) with a small
// "Re-run copy" tag under its result, with an info tip (a button, so
// keyboard and touch reach it) saying it is not counted;
// a job that ran is not marked.
func TestJobsListMarksRerunCopy(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const jobs = await import("./js/pages/jobs.js");
const job = { id: 11, status: "completed", conclusion: "success", run_attempt: 2, started_at: "2026-01-01T00:00:00Z" };
const tag = jobs.copyTag({ ...job, copied: true });
let label = "", btn = null, tip = "";
walk(tag, n => {
  if (n.classList && n.classList.contains("tag")) label = n.textContent;
  if (n.classList && n.classList.contains("infotip-btn")) btn = n;
  if (n.classList && n.classList.contains("infotip-pop")) tip = n.textContent;
});
console.log(label, btn !== null && btn.attrs["aria-label"] === "About re-run copies", /not counted/.test(tip));
console.log(jobs.copyTag(job) === null);
process.exit(0);`)
	if want := "Re-run copy true true\ntrue"; got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
