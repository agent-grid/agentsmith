package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The summary line's waiting facts (SPEC.md §7 "Waiting jobs") count only
// buckets with queue data; null is "no queue data", never "nothing waited".
func TestWaitingSummary(t *testing.T) {
	t.Parallel()
	got := runChartsJS(t, `
const pts = [
  { waiting_jobs: null, waiting_oldest_s: null },
  { waiting_jobs: null, waiting_oldest_s: null },
  { waiting_jobs: 0, waiting_oldest_s: 0 },
  { waiting_jobs: 3, waiting_oldest_s: 240 },
  { waiting_jobs: 6, waiting_oldest_s: 718 },
  { waiting_jobs: 0, waiting_oldest_s: 0 },
];
const w = ch.waitingSummary(pts, 300);
console.log([w.buckets, w.waitedPct, w.longestS, w.peak, w.noDataS].join(" "));
const none = ch.waitingSummary([{ waiting_jobs: null }], 300);
console.log([none.buckets, none.waitedPct, none.longestS].map(String).join(" "));`)
	if got != "4 50 718 6 600\n0 null null" {
		t.Fatalf("got %q", got)
	}
}

// The lane draws one bar per bucket where jobs waited, hatches buckets
// without queue data, and leaves the main plot's series alone.
func TestRunnersChartWaitingLane(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`");
const ch = await import("./js/charts.js");
const pt = (t, w) => ({ t: new Date(Date.UTC(2026, 10, 23, 12, t * 5)).toISOString(), busy_runners: 2, online_runners: 8, waiting_jobs: w, waiting_oldest_s: w ? 120 : (w === 0 ? 0 : null) });
const pts = [pt(0, null), pt(1, null), pt(2, 0), pt(3, 4), pt(4, 6), pt(5, 0)];
const all = n => [n, ...(n.kids || []).flatMap(all)];
const count = (svg, c) => all(svg).filter(n => n.classList && n.classList.contains(c)).length;
pts[3].idle_cant_take = 3; pts[4].idle_cant_take = 3; pts[5].idle_cant_take = 0;
const lane = ch.runnerStates({ clientWidth: 800 }, pts, { stepMs: 300000, max: 8, waiting: true });
const plain = ch.runnerStates({ clientWidth: 800 }, pts, { stepMs: 300000, max: 8 });
const text = svg => all(svg).filter(n => n.tag === "#text").map(n => n.s).join("|");
// Hatched "can't take" where idle_cant_take > 0 (buckets 3 and 4).
console.log([count(lane, "waiting"), count(lane, "waiting-lane"), count(lane, "nodata-fill"), count(lane, "cant"), count(plain, "waiting"), count(plain, "waiting-lane"), count(plain, "cant")].join(" "));
console.log([text(lane).includes("Waiting jobs"), text(lane).includes("waiting now"), count(lane, "now")].join(" "));
// #170 review (Codex): the last bucket peaked at 6, none wait now. "Waiting
// now" is the live count (the Waiting card's), never the bucket peak.
const nowPts = pts.map(p => ({ ...p })); nowPts[5].waiting_jobs = 6;
const peakOnly = ch.runnerStates({ clientWidth: 800 }, nowPts, { stepMs: 300000, max: 8, waiting: true, waitingNow: null });
const live = ch.runnerStates({ clientWidth: 800 }, nowPts, { stepMs: 300000, max: 8, waiting: true, waitingNow: 2 });
// Slot 2: under a project filter the band shows only where the filter's lane
// waits: bucket 4 waits (filtered 6), bucket 3 has can't-take data but the
// filtered lane is 4 there too; make bucket 3 empty for the filter.
const fPts = pts.map(p => ({ ...p })); fPts[3].waiting_jobs = 0;
const unfiltered = ch.runnerStates({ clientWidth: 800 }, fPts, { stepMs: 300000, max: 8, waiting: true });
const filtered = ch.runnerStates({ clientWidth: 800 }, fPts, { stepMs: 300000, max: 8, waiting: true, filtered: true });
console.log("filter " + count(unfiltered, "cant") + " " + count(filtered, "cant"));
console.log([text(peakOnly).includes("waiting now"), text(live).includes("2 waiting now"), text(live).includes("6 waiting now"), count(live, "now")].join(" "));
process.exit(0);`)
	if got != "2 1 1 2 0 0 0\ntrue false 0\nfilter 2 1\nfalse true false 1" {
		t.Fatalf("bars, lane, no-data runs, can't-take rects, plain bars, plain lane, plain can't-take; labels; filter; now = %q", got)
	}
}

// The words beside the waiting count, and the links.
func TestWaitingWords(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = { jobs: 6, idle_runners: 4, idle_can_take: 0, idle_possible: 0, idle_cant_take: 4, idle_cant_take_reserved: 1, idle_cant_take_labels: 3, idle_cant_take_scope: 0,
  groups: [{ repo: "acme/web", labels: ["self-hosted", "macos", "mac-ci"], jobs: 6, hosted: false, eligible: 2, eligible_busy: 2, possible: 0 }] };
console.log([
  w.cantTakeWords(now),
  w.cantTakeWords({ ...now, idle_cant_take: 3, idle_cant_take_reserved: 0 }),
  String(w.cantTakeWords({ ...now, idle_cant_take: 0 })),
  w.groupWords(now.groups[0]),
  w.groupWords({ jobs: 1, labels: ["self-hosted", "gpu"], eligible: 0, eligible_busy: 0, possible: 1 }),
  w.groupWords({ jobs: 2, labels: ["self-hosted"], eligible: 3, eligible_busy: 1, possible: 0 }),
  w.groupWords({ jobs: 1, labels: ["ubuntu-latest"], hosted: true }),
  w.routingHref(now),
  String(w.routingHref({ groups: [...now.groups, { ...now.groups[0], repo: "acme/api" }] })),
  w.freeWords(now),
  String(w.freeWords({ ...now, jobs: 0 })),
  w.freeWords(now, ["acme/web"]),
  w.freeWords(now, ["acme/web", "acme/api"]),
  w.reservedWords(1, ["acme-release"]),
  w.reservedWords(2, []),
  String(w.reservedWords(0, ["x"])),
  w.cantTakeWords({ jobs: 1, idle_cant_take: 1, idle_cant_take_scope: 1 }),
].join("\n"));`)
	want := strings.Join([]string{
		"4 idle runners can't take them: 3 don't have the jobs' labels, 1 is kept for releases",
		"3 idle runners can't take them: 3 don't have the jobs' labels",
		"null",
		"6 waiting · 2 eligible runners, both busy",
		"1 waiting · no eligible runner online · 1 org runner may match",
		"2 waiting · 3 eligible runners, 2 idle",
		"1 waiting · GitHub-hosted labels: no fleet runner takes them",
		"#/repos/acme/web?tab=routing",
		"null",
		"0 of 4 idle can take the 6 waiting",
		"null",
		"0 of 4 idle can take acme/web's 6 waiting",
		"0 of 4 idle can take the selected repos' 6 waiting",
		"1 reserved (acme-release)",
		"2 reserved",
		"null",
		"1 idle runner can't take it: 1 is registered to another repo",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

const mockPrelude = `
const store = new Map();
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
await handle("POST", "/api/ui/login", { password: "x" }, "");
`

// ?mock=waiting: six jobs wait beside four idle runners that can't take
// them; the mac pool is busy, the release runner reserved, and the chart's
// queue lane has no data before recording began.
func TestMockWaitingState(t *testing.T) {
	t.Parallel()
	got := runJS(t, mockPrelude+`
const ov = await handle("GET", "/api/ui/overview?window=24h", null, "waiting");
const w = ov.waiting;
console.log([w.jobs, w.idle_runners, w.idle_cant_take, w.idle_cant_take_labels, w.idle_cant_take_reserved, w.groups.length, w.groups[0].eligible, w.groups[0].eligible_busy].join(" "));
console.log([ov.runners.online, ov.runners.busy, ov.runners.reserved].join(" "));
const ts = ov.timeseries;
console.log([String(ts[0].waiting_jobs), ts[ts.length - 1].waiting_jobs, ts.every(p => "waiting_jobs" in p && "waiting_oldest_s" in p && "idle_cant_take" in p)].join(" "));
const waitingQueued = ov.running.filter(j => j.status === "queued").length;
const rt = await handle("GET", "/api/ui/repos/acme/web/routing", null, "waiting");
const e2e = rt.items.find(i => i.job === "e2e (safari)");
const line = n => e2e.machines.find(l => l.machine === n);
console.log([e2e.eligible_runners, line("mac-1").eligible_runners, line("mac-1").reason || "-", line("release-1").missing_labels.join("+"), line("build-2").reason, w.reserved_labels.join(",")].join(" "));
const rr = await handle("GET", "/api/ui/repos/acme/web/runners", null, "waiting");
if (rr.runners.length !== 6 || new Set(rr.runners.map(r => r.machine)).size !== 4) console.log("repo runners: " + JSON.stringify(rr.runners));
const ms = await handle("GET", "/api/ui/machines", null, "waiting");
console.log(waitingQueued + " " + ms.items.map(m => m.display_name + ":" + (m.runners.reserved || 0) + "/" + (m.idle_cant_take || 0)).join(","));`)
	want := strings.Join([]string{
		"6 4 4 3 1 1 2 2",
		"8 4 1",
		"null 6 true",
		"2 2 - mac-ci no_runner acme-release",
		"6 mac-1:0/0,release-1:1/0,build-1:0/2,build-2:0/0,laptop-1:0/1",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The default mock carries the new contract fields too: every point has
// the waiting keys, null before queue recording began (3 h before load).
func TestMockDefaultQueueSeries(t *testing.T) {
	t.Parallel()
	got := runJS(t, mockPrelude+`
const ov = await handle("GET", "/api/ui/overview?window=24h", null, "");
const ts = ov.timeseries;
const keys = ts.every(p => "waiting_jobs" in p && "waiting_oldest_s" in p && "idle_cant_take" in p);
const early = ts.slice(0, 200).every(p => p.waiting_jobs === null);
const late = ts.slice(-30).every(p => typeof p.waiting_jobs === "number");
console.log([keys, early, late, typeof ov.waiting.jobs, Array.isArray(ov.waiting.groups)].join(" "));`)
	if got != "true true true number true" {
		t.Fatalf("got %q", got)
	}
}

// ?mock=waiting under a project filter: waiting follows the filter, runners
// and the can't-take band stay fleet-wide and are listed in fleet_wide.
func TestMockWaitingProjectFilter(t *testing.T) {
	t.Parallel()
	got := runJS(t, mockPrelude+`
const ov = await handle("GET", "/api/ui/overview?window=24h&repos=acme/api", null, "waiting");
const last = ov.timeseries[ov.timeseries.length - 1];
console.log([ov.waiting.jobs, ov.waiting.idle_cant_take, ov.runners.reserved, ov.running.every(j => j.repo === "acme/api"), last.waiting_jobs, last.idle_cant_take,
  ["waiting.idle_runners", "waiting.reserved_labels", "timeseries.idle_cant_take", "runners"].every(f => ov.fleet_wide.includes(f))].join(" "));
const web = await handle("GET", "/api/ui/overview?window=24h&repos=acme/web", null, "waiting");
console.log([web.waiting.jobs, web.waiting.idle_cant_take, web.timeseries[web.timeseries.length - 1].waiting_jobs, web.jobs.count, ov.jobs.count].join(" "));
const ms = await handle("GET", "/api/ui/machines?repos=acme/api", null, "waiting");
console.log(ms.items.map(m => m.display_name + ":" + m.serves_filter + "/" + (m.idle_cant_take || 0)).join(","));`)
	want := strings.Join([]string{
		"0 0 1 true 0 4 true",
		"6 4 6 150 62",
		"mac-1:false/0,release-1:false/0,build-1:false/0,build-2:true/0,laptop-1:false/0",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
