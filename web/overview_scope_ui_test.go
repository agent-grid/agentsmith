package web

import (
	"strings"
	"testing"
)

// #261: under a runner filter the Overview's Live now row (once, in its
// heading, for its machine and runner cards), utilization and the runners
// chart name the scope instead of "fleet-wide", and say so when the group
// inventory is unavailable and the numbers stay fleet-wide.
func TestOverviewRunnerScopeTags(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const text = (main, scope) => {
  let out = [];
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === scope) out.push(n.textContent.replace(/\s+/g, " ").trim()); });
  return out.join(" | ");
};
const has = (main, f) => { let found = false; walk(main, n => { if (f(n)) found = true; }); return found; };
async function scoped(rs, repos) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  const t0 = Date.parse(d.ov.timeseries[0].t);
  d.ov.timeseries = d.ov.timeseries.map(p => ({ ...p, online_runners: 10, busy_runners: 10 }));
  d.ov.runners = { total: 10, online: 10, busy: 4, offline: 0, draining: 0 };
  d.ov.machines = { total: 3, online: 3, busy: 1, offline: 0, draining: 0 };
  d.ov.runner_scope = rs;
  if (rs && rs.scoped) d.ov.waiting = { ...d.ov.waiting, scoped: true };
  d.ov.utilization_pct = 14;
  if (repos) { d.sel.repos = repos; d.ov.repos = repos; }
  ov.view(ctx, d);
  let liveHead = "";
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "row:Live now") liveHead = n.kids[0].textContent.replace(/\s+/g, " ").trim(); });
  return ["head: " + liveHead, text(main, "tile:Busy runners"), text(main, "tile:Machines online"), text(main, "tile:Utilization"),
    text(main, "chart-runner-scope") || text(main, "chart-fleet-wide"), text(main, "runners-summary"),
    "idle why tagged: " + (() => { let why = null; walk(main, n => { if (!why && n.attrs && /^queue:.*:why$/.test(n.attrs["data-scope"] || "")) why = n; });
      return !why ? "no row" : has(why, n => n.classList && n.classList.contains("fleet-wide")) ? "yes" : "no"; })(),
    "waiting lines: " + (text(main, "runners-free") || text(main, "runners-idle-why") ? "shown" : "none"),
    "cant legend: " + (has(main, n => n.classList && n.classList.contains("swatch") && n.classList.contains("cant")) ? "shown" : "none")].join("\n");
}
const ci = { labels: [], groups: [{ key: "acme:1", owner: "acme", id: 1, name: "self-hosted-ci" }], groups_status: "available", scoped: true, shared_machines: 1 };
console.log(await scoped(ci, ["acme/web"]));
console.log("--");
console.log(await scoped({ ...ci, groups_status: "stale", shared_machines: 0 }));
console.log("--");
console.log(await scoped({ ...ci, groups_status: "unavailable", scoped: false, shared_machines: 0 }));
console.log("--");
console.log(await scoped(undefined));
process.exit(0);`)
	parts := strings.Split(got, "\n--\n")
	if len(parts) != 4 {
		t.Fatalf("output:\n%s", got)
	}
	ci, stale, unavailable, unscoped := parts[0], parts[1], parts[2], parts[3]
	for _, want := range []string{"head: Live now Machines and runners: in self-hosted-ci\n", "in self-hosted-ci 14 %", "Runners and CPU: in self-hosted-ci · by current membership · 1 machine also hosts other runners", "peak 10 of 10",
		// The scoped card has its waiting lines, about the selected runners;
		// the chart leaves out the band, which is recorded fleet-wide only.
		"waiting lines: shown", "cant legend: none", "idle why tagged: no"} {
		if !strings.Contains(ci, want) {
			t.Errorf("scoped: lacks %q in\n%s", want, ci)
		}
	}
	if strings.Contains(ci, "fleet-wide") {
		t.Errorf("scoped numbers labelled fleet-wide:\n%s", ci)
	}
	if !strings.Contains(stale, "in self-hosted-ci · stale") || strings.Contains(stale, "other runners") {
		t.Errorf("stale membership:\n%s", stale)
	}
	// Said once for the row, never again on its cards.
	if strings.Contains(ci, "in self-hosted-ci 4 of 10 online") || strings.Contains(ci, "in self-hosted-ci 3 of 3") {
		t.Errorf("scope repeated on the Live now cards:\n%s", ci)
	}
	if !strings.Contains(unavailable, "head: Live now Machines and runners: fleet-wide · groups unavailable\n") || strings.Contains(unavailable, "by current membership") {
		t.Errorf("unavailable inventory:\n%s", unavailable)
	}
	// Unscoped and fleet-wide pages keep the waiting lines and the band.
	for _, page := range []string{unavailable, unscoped} {
		if !strings.Contains(page, "waiting lines: shown") || !strings.Contains(page, "cant legend: shown") {
			t.Errorf("fleet-wide page lost its waiting data:\n%s", page)
		}
	}
}

// #503: the page under a runner filter, from the mock server: the card, the
// attention rows and the panel are about the selected runners, and agree with
// the card's own count. No sentence says less than it can.
func TestOverviewWaitingUnderARunnerFilter(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+`
const { handle } = await import("./js/mock.js");
const txt = n => n.textContent.replace(/\s+/g, " ").trim();
async function page(mode, filter) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  d.ov = await handle("GET", "/api/ui/overview?window=24h&" + filter, null, mode);
  d.machines = null; d.details = [];
  ov.view(ctx, d);
  const out = [];
  walk(main, n => {
    const sc = n.attrs && n.attrs["data-scope"] || "";
    if (["tile:Busy runners", "waiting-plain", "capability-note", "waiting-stale"].includes(sc) || /tilization/.test(sc) || /^queue:.*:why$/.test(sc)) out.push(sc.replace(/^queue:.*:why$/, "why") + ": " + txt(n));
    if (n.classList && n.classList.contains("capability-panel")) out.push("panel: " + txt(n.kids[0]));
  });
  const all = txt(main);
  out.push("says not known here: " + all.includes("not known here"), "says no online runner: " + /[Nn]o online runner(?! in this filter)/.test(all),
    "adds up: " + (d.ov.waiting.idle_runners === d.ov.runners.online - d.ov.runners.busy));
  return out.join("\n").replace(/\d+m \d+s/g, "T");
}
console.log(await page("waiting", "runner_labels=linux"));
console.log("--");
console.log(await page("orgfleet", "runner_groups=acme:21"));
console.log("--");
console.log(await page("paused", "runner_labels=size-m"));
process.exit(0);`)
	parts := strings.Split(got, "\n--\n")
	if len(parts) != 3 {
		t.Fatalf("output:\n%s", got)
	}
	for i, wants := range [][]string{
		{"2 of 4 online", "6 jobs are waiting for a runner. None of the online runners in this filter can take them, but runners outside the filter can.",
			"waiting-plain: None of the online runners in this filter can take them, but 2 runners outside the filter can.", "in linux",
			"Not full on average. The jobs waiting now need other runners."},
		{"4 of 5 online", "5 jobs are waiting for a runner, 3 of them for runners in this filter. 1 runner in this filter is idle, but it does not have the macOS and mac-ci labels. The oldest of those 3 has waited T: a long wait. The 2 runners in this filter that can take them are both busy, on mac-1. 2 other jobs are waiting, and none of the online runners in this filter can take them.",
			"waiting-plain: Both runners in this filter that can take them are busy.", "in ci",
			"yet jobs are waiting now: see Busy runners."},
		// Paused (#507): the selected runners are live, the jobs last known.
		{"4 of 5 online", "1 runner in this filter is idle (live, from the agents). 133 jobs were waiting as of ", "so they may have started since. None of the online runners in this filter can take 106 of them, but runners outside the filter can.",
			"waiting-stale: As of ", "yet jobs were waiting at the last GitHub sync: see Busy runners."},
	} {
		for _, want := range append(wants, "panel: Runners by what jobs ask for", "says not known here: false", "says no online runner: false", "adds up: true") {
			if !strings.Contains(parts[i], want) {
				t.Errorf("page %d lacks %q in\n%s", i, want, parts[i])
			}
		}
	}
}

// A scope no runner is in (an empty or removed group, an unmatched label,
// disjoint filters) gets its own empty state, never the empty fleet's
// "No machines yet · Add machine"; a partial inventory stays fleet-wide.
func TestOverviewRunnerScopeEmptyAndPartial(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+`
const ci = { labels: [], groups: [{ key: "acme:1", owner: "acme", id: 1, name: "self-hosted-ci" }], groups_status: "available", scoped: true, shared_machines: 0 };
async function page(rs, empty) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  d.ov.runner_scope = rs;
  if (empty) {
    d.ov.machines = { total: 0, online: 0, busy: 0, offline: 0, draining: 0 };
    d.ov.runners = { total: 0, online: 0, busy: 0, offline: 0, draining: 0 };
    d.ov.timeseries = d.ov.timeseries.map(p => ({ ...p, online_runners: null, busy_runners: null, cpu_pct: null, outside_busy_runners: 0 }));
    d.ov.running = []; d.ov.live = { total: 0, waiting: 0, queued: 0, oldest_created_at: null, running: 0, running_fleet: 0, unconfirmed: 0 }; d.ov.recent = []; d.ov.providers = [];
  }
  ov.view(ctx, d);
  return main.textContent.replace(/\s+/g, " ");
}
console.log(await page(ci, true));
console.log("--");
console.log(await page(undefined, true));
console.log("--");
console.log(await page({ ...ci, groups_status: "partial", scoped: false }, false));
process.exit(0);`)
	parts := strings.Split(got, "\n--\n")
	if len(parts) != 3 {
		t.Fatalf("output:\n%s", got)
	}
	empty, fleet, partial := parts[0], parts[1], parts[2]
	if !strings.Contains(empty, "No runners in self-hosted-ci") || strings.Contains(empty, "No machines yet") ||
		strings.Contains(empty, "Add machine") || !strings.Contains(empty, "Busy runners") {
		t.Errorf("scoped empty state:\n%s", empty)
	}
	if !strings.Contains(fleet, "No machines yet") || strings.Contains(fleet, "No runners in") {
		t.Errorf("unscoped empty fleet lost its state:\n%s", fleet)
	}
	if !strings.Contains(partial, "fleet-wide · groups incomplete") || strings.Contains(partial, "in self-hosted-ci") {
		t.Errorf("partial inventory:\n%s", partial)
	}
}

// The Overview request carries the runner filters.
func TestOverviewRequestCarriesRunnerFilters(t *testing.T) {
	t.Parallel()
	got := runJS(t, fakeDOM+`
globalThis.sessionStorage = { getItem: () => null };
let url = "";
globalThis.fetch = u => { url = u; return Promise.resolve({ ok: true, status: 200, text: async () => "{}" }); };
const { api } = await import("./js/api.js");
await api.overview("24h", ["acme/web"], ["linux"], ["acme:1", "acme:2"]);
const q = new URL(url, "http://example.com").searchParams;
console.log([q.get("window"), q.get("repos"), q.get("runner_labels"), q.get("runner_groups")].join(" "));`)
	if got != "24h acme/web linux acme:1,acme:2" {
		t.Fatalf("query: %s", got)
	}
}
