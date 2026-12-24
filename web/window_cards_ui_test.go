package web

import (
	"strings"
	"testing"
)

// The cards of the picked window (SPEC.md §7, #621): Jobs, Job length, Queue
// time, Utilization, Minutes. card(edit) renders the Overview with edited data
// and prints each card asked for: its number, its flag, what stands under it,
// and with "+" the rows in its info button. No card has a toggle.
const windowCards = `
const base = { count: 353, failed: 6, cancelled: 4, success_pct: 98.3, minutes: 1419, duration_jobs: 353,
  duration_mean_s: 262, duration_p5_s: 8, duration_p10_s: 9, duration_p50_s: 141, duration_p95_s: 926, duration_p99_s: 1320, duration_max_s: 1562,
  queue_jobs: 410, queue_mean_s: 9, queue_p5_s: 1, queue_p10_s: 1, queue_p50_s: 2, queue_p95_s: 16, queue_p99_s: 91, queue_over_5m: 1, queue_over_5m_pct: 0.2,
  cancelled_waiting: { count: 0, superseded: 0, not_superseded: 0 } };
const text = n => n.textContent.replace(/\s+/g, " ").replace(/ ([,.])/g, "$1").trim();
const has = (n, c) => n.classList && n.classList.contains(c);
async function cards(name, edit, ...ids) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=1h"), reload() {}, repaint() {} };
  const d = await ov.load(ctx);
  Object.assign(d.ov, { jobs: { ...base }, waiting: null, utilization_pct: 55, coverage_pct: 100,
    providers: [{ provider: "own-no-agent", name: "Your runners without an agent", jobs: 9, minutes: 408 }], runner_minutes: { fleet: 1419, outside: 408, total: 1827 } });
  edit(d.ov, d);
  ov.view(ctx, d);
  for (const want of ids) {
    const id = want.replace("+", ""), out = [];
    walk(main, n => {
      if (!n.attrs || n.attrs["data-scope"] !== "tile:" + id) return;
      const rows = [], tips = new Set();
      walk(n, k => { if (has(k, "infotip-pop")) walk(k, x => tips.add(x)); });
      walk(n, k => {
        if (has(k, "stat-value")) out.push(text(k));
        if (has(k, "flag")) out.push("[" + text(k) + "]");
        if (has(k, "stat-fig")) out.push(text(k) + (has(k, "low") ? " low" : has(k, "high") ? " high" : ""));
        if (has(k, "stat-line")) out.push(text(k) + (has(k, "warn") ? " [warn]" : ""));
        if (has(k, "stack-seg")) out.push("<" + k.attrs.title + ">");
        if (has(k, "fold")) out.push("A TOGGLE");
        if (has(k, "stat-fact") && !tips.has(k)) out.push("A ROW ON THE CARD: " + text(k));
        if (has(k, "stat-say")) out.push("A SENTENCE: " + text(k));
        if (has(k, "stat-fact")) rows.push(k.kids.filter(Boolean).map(text).join(" "));
      });
      if (want.endsWith("+")) out.push("… " + rows.join(" / "));
    });
    console.log(name + " " + id + ": " + out.join(" | "));
  }
}
`

func TestWindowCards(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+windowCards+`
const all = ["Jobs+", "Job length+", "Queue time+", "Utilization+", "Minutes+"];
await cards("usual", () => {}, ...all);
await cards("empty", o => {
  o.jobs = { count: 0, failed: 0, cancelled: 0, success_pct: null, minutes: 0, duration_jobs: 0, queue_jobs: 0, queue_over_5m: 0, queue_over_5m_pct: null, cancelled_waiting: { count: 0, superseded: 0, not_superseded: 0 } };
  Object.assign(o, { utilization_pct: null, coverage_pct: null, providers: [], runner_minutes: { fleet: 0, outside: 0, total: 0 } });
}, ...all);
const jobs = more => o => Object.assign(o.jobs, more);
await cards("one failed of many", jobs({ count: 20000, failed: 1, success_pct: 99.995 }), "Jobs");
await cards("all cancelled", jobs({ count: 3, failed: 0, cancelled: 3, success_pct: null }), "Jobs+");
// A percentile is a dash until enough jobs back it: 10 for p10, 20 for p95,
// 100 for p99, each over its own set.
for (const n of [1, 9, 10, 19, 20, 99, 100]) await cards(n + " jobs", jobs({ duration_jobs: n, queue_jobs: n }), "Job length", "Queue time");
await cards("long waits", jobs({ queue_p95_s: 1200, cancelled_waiting: { count: 4, superseded: 3, not_superseded: 1 } }), "Queue time+");
await cards("long wait of too few", jobs({ queue_p95_s: 1200, queue_jobs: 19 }), "Queue time");
process.exit(0);`)
	want := strings.Join([]string{
		"usual Jobs: 353 | <Ok: 98.3%> | <Failed: 6> | 98.3% ok | … Failed or timed out 6 / Cancelled 4",
		"usual Job length: 2m 21s p50 | 9s p10 low | 15m 26s p95 high | 22m 00s p99 high | max 26m 02s | … Average 4m 22s / p5 8s / Finished jobs 353",
		"usual Queue time: 2s p50 | 1s p10 low | 16s p95 | 1m 31s p99 high | 1 job over 5m | … Average 9s / p5 1s / Over 5m 0.2% of 410 jobs",
		"usual Utilization: 55 % | … Time with samples 100%",
		"usual Minutes: 1,827 min | <With agent: 1,419 min> | <Your runners without an agent: 408 min> | 408 without agent · 22% | … With agent 1,419 min · 78% / Without agent 408 min · 22%",
		"empty Jobs: 0 | No jobs | … Failed or timed out 0 / Cancelled 0",
		"empty Job length: – not available | – not available p10 | – not available p95 | – not available p99 | No finished jobs | … Average – not available / p5 – not available / Finished jobs 0",
		"empty Queue time: – not available | – not available p10 | – not available p95 | – not available p99 | No jobs started | … Average – not available / p5 – not available",
		"empty Utilization: – not available | No runner data | … Time with samples – not available",
		"empty Minutes: 0 min | No finished jobs | … ",
		"one failed of many Jobs: 20,000 | <Ok: >99.9%> | <Failed: 1> | >99.9% ok",
		"all cancelled Jobs: 3 | None ok or failed | … Failed or timed out 0 / Cancelled 3",
		"1 jobs Job length: 2m 21s p50 | – needs 10 jobs p10 | – needs 20 jobs p95 | – needs 100 jobs p99 | max 26m 02s",
		"1 jobs Queue time: 2s p50 | – needs 10 jobs p10 | – needs 20 jobs p95 | – needs 100 jobs p99 | 1 job over 5m",
		"9 jobs Job length: 2m 21s p50 | – needs 10 jobs p10 | – needs 20 jobs p95 | – needs 100 jobs p99 | max 26m 02s",
		"9 jobs Queue time: 2s p50 | – needs 10 jobs p10 | – needs 20 jobs p95 | – needs 100 jobs p99 | 1 job over 5m",
		"10 jobs Job length: 2m 21s p50 | 9s p10 low | – needs 20 jobs p95 | – needs 100 jobs p99 | max 26m 02s",
		"10 jobs Queue time: 2s p50 | 1s p10 low | – needs 20 jobs p95 | – needs 100 jobs p99 | 1 job over 5m",
		"19 jobs Job length: 2m 21s p50 | 9s p10 low | – needs 20 jobs p95 | – needs 100 jobs p99 | max 26m 02s",
		"19 jobs Queue time: 2s p50 | 1s p10 low | – needs 20 jobs p95 | – needs 100 jobs p99 | 1 job over 5m",
		"20 jobs Job length: 2m 21s p50 | 9s p10 low | 15m 26s p95 high | – needs 100 jobs p99 | max 26m 02s",
		"20 jobs Queue time: 2s p50 | 1s p10 low | 16s p95 | – needs 100 jobs p99 | 1 job over 5m",
		"99 jobs Job length: 2m 21s p50 | 9s p10 low | 15m 26s p95 high | – needs 100 jobs p99 | max 26m 02s",
		"99 jobs Queue time: 2s p50 | 1s p10 low | 16s p95 | – needs 100 jobs p99 | 1 job over 5m",
		"100 jobs Job length: 2m 21s p50 | 9s p10 low | 15m 26s p95 high | 22m 00s p99 high | max 26m 02s",
		"100 jobs Queue time: 2s p50 | 1s p10 low | 16s p95 | 1m 31s p99 high | 1 job over 5m",
		"long waits Queue time: 2s p50 | [long waits] | 1s p10 low | 20m 00s p95 high | 1m 31s p99 high | 1 job over 5m | … Average 9s / p5 1s / Over 5m 0.2% of 410 jobs / Cancelled while waiting 4 / of them, for a newer run 3",
		"long wait of too few Queue time: 2s p50 | 1s p10 low | – needs 20 jobs p95 | – needs 100 jobs p99 | 1 job over 5m",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Utilization says a problem in words, and never that there is room while
// jobs wait for a runner; Minutes names every kind of runner that is not 0,
// and its number, shares and bar are of one total.
func TestWindowCardsUtilizationAndMinutes(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+windowCards+`
const g = more => ({ repo: "acme/web", labels: ["self-hosted", "linux"], jobs: 1, cause: "busy", eligible: 1, eligible_busy: 1, possible: 0, oldest_created_at: new Date().toISOString(), matching: [], idle: [], ...more });
const waits = (more, ...groups) => o => { o.waiting = { jobs: groups.length, idle_runners: 0, reserved_labels: [], groups, ...more }; };
const none = g({ cause: "no_match", eligible: 0, eligible_busy: 0 }), bare = g({ labels: [], cause: "labels_unknown" });
await cards("full", o => { o.utilization_pct = 71; }, "Utilization");
await cards("at the mark", o => { o.utilization_pct = 70; }, "Utilization");
await cards("partial", o => { o.coverage_pct = 60; }, "Utilization");
await cards("both, with jobs waiting", o => { o.utilization_pct = 85; o.coverage_pct = 60; waits({}, g())(o); }, "Utilization");
await cards("jobs wait", waits({}, g()), "Utilization");
await cards("one starts now", waits({}, g({ cause: "idle_match" })), "Utilization");
await cards("GitHub-hosted wait", waits({}, g({ hosted: true, cause: "hosted" })), "Utilization");
await cards("no labels", waits({}, bare), "Utilization");
await cards("filter, none fits", waits({ scoped: true }, none), "Utilization");
await cards("filter, no labels too", waits({ scoped: true }, none, bare), "Utilization");
await cards("filter, one fits", waits({ scoped: true }, none, g()), "Utilization");
await cards("old sync", o => { waits({}, g())(o); o.github = { ...o.github, stale: true }; }, "Utilization");
await cards("old sync, filter", o => { waits({ scoped: true }, none)(o); o.github = { ...o.github, stale: true }; }, "Utilization");
const minutes = (fleet, ...ps) => o => { o.providers = ps.map(([provider, name, m]) => ({ provider, name, jobs: 1, minutes: m }));
  const outside = ps.reduce((a, p) => a + p[2], 0); o.runner_minutes = { fleet, outside, total: fleet + outside }; };
const own = ["own-no-agent", "Your runners without an agent", 30], gh = ["github", "GitHub-hosted", 10], bs = ["blacksmith", "Blacksmith", 20], dp = ["depot", "Depot", 5];
await cards("all with agent", minutes(40), "Minutes+");
await cards("only without", minutes(0, own), "Minutes");
await cards("every kind", minutes(40, own, gh, bs, dp), "Minutes+");
await cards("two others", minutes(70, gh, bs), "Minutes");
await cards("mostly others", minutes(10, bs), "Minutes");
process.exit(0);`)
	want := strings.Join([]string{
		"full Utilization: 71 % | Close to full [warn]",
		"at the mark Utilization: 70 %",
		"partial Utilization: 55 % | 60% telemetry [warn]",
		"both, with jobs waiting Utilization: 85 % | Close to full · 60% telemetry [warn]",
		"jobs wait Utilization: 55 % | Jobs are waiting now",
		"one starts now Utilization: 55 %",
		"GitHub-hosted wait Utilization: 55 %",
		"no labels Utilization: 55 % | Jobs are waiting now",
		"filter, none fits Utilization: 55 % | Waiting jobs need other runners",
		"filter, no labels too Utilization: 55 % | Jobs are waiting now",
		"filter, one fits Utilization: 55 % | Jobs are waiting now",
		"old sync Utilization: 55 % | Jobs waited at the last sync",
		"old sync, filter Utilization: 55 % | Waiting jobs needed other runners",
		"all with agent Minutes: 40 min | <With agent: 40 min> | All with agent | … With agent 40 min · 100%",
		"only without Minutes: 30 min | <Your runners without an agent: 30 min> | 30 without agent · 100%",
		"every kind Minutes: 105 min | <With agent: 40 min> | <Your runners without an agent: 30 min> | <GitHub-hosted: 10 min> | <Blacksmith: 20 min> | <Depot: 5 min> | 30 without agent · 29% | 35 Blacksmith +2 · 33% | … With agent 40 min · 38% / Without agent 30 min · 29% / Blacksmith 20 min · 19% / GitHub-hosted 10 min · 10% / Depot 5 min · 5%",
		"two others Minutes: 100 min | <With agent: 70 min> | <GitHub-hosted: 10 min> | <Blacksmith: 20 min> | 30 Blacksmith +1 · 30%",
		"mostly others Minutes: 30 min | [mostly outside] | <With agent: 10 min> | <Blacksmith: 20 min> | 20 Blacksmith · 67%",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
