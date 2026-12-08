package web

import (
	"strings"
	"testing"
)

// #261: under a runner filter the Overview's runner cards, utilization and
// the runners chart name the scope instead of "fleet-wide", and say so when
// the group inventory is unavailable and the numbers stay fleet-wide.
func TestOverviewRunnerScopeTags(t *testing.T) {
	got := runJS(t, cardHarness+`
const text = (main, scope) => {
  let out = [];
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === scope) out.push(n.textContent.replace(/\s+/g, " ").trim()); });
  return out.join(" | ");
};
async function scoped(rs, repos) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
  const d = await ov.load(ctx);
  const t0 = Date.parse(d.ov.timeseries[0].t);
  d.ov.timeseries = d.ov.timeseries.map(p => ({ ...p, online_runners: 10, busy_runners: 10 }));
  d.ov.runners = { total: 10, online: 10, busy: 4, offline: 0, draining: 0 };
  d.ov.machines = { total: 3, online: 3, busy: 1, offline: 0, draining: 0 };
  d.ov.runner_scope = rs;
  d.ov.utilization_pct = 14;
  if (repos) { d.sel.repos = repos; d.ov.repos = repos; }
  ov.view(ctx, d);
  return [text(main, "tile:Busy runners"), text(main, "tile:Machines online"), text(main, "tile:Fleet utilization"),
    text(main, "chart-runner-scope") || text(main, "chart-fleet-wide"), text(main, "runners-summary")].join("\n");
}
const ci = { labels: [], groups: [{ key: "acme:1", owner: "acme", id: 1, name: "self-hosted-ci" }], groups_status: "available", scoped: true, shared_machines: 1 };
console.log(await scoped(ci, ["acme/web"]));
console.log("--");
console.log(await scoped({ ...ci, groups_status: "stale", shared_machines: 0 }));
console.log("--");
console.log(await scoped({ ...ci, groups_status: "unavailable", scoped: false, shared_machines: 0 }));
process.exit(0);`)
	parts := strings.Split(got, "\n--\n")
	if len(parts) != 3 {
		t.Fatalf("output:\n%s", got)
	}
	ci, stale, unavailable := parts[0], parts[1], parts[2]
	for _, want := range []string{"in self-hosted-ci 4 of 10 online", "in self-hosted-ci 3 of 3", "in self-hosted-ci 14 %", "Runners and CPU: in self-hosted-ci · by current membership · 1 shared machine clipped", "peak 10 of 10"} {
		if !strings.Contains(ci, want) {
			t.Errorf("scoped: lacks %q in\n%s", want, ci)
		}
	}
	if strings.Contains(ci, "fleet-wide") {
		t.Errorf("scoped numbers labelled fleet-wide:\n%s", ci)
	}
	if !strings.Contains(stale, "in self-hosted-ci · stale") || strings.Contains(stale, "shared machine") {
		t.Errorf("stale membership:\n%s", stale)
	}
	if !strings.Contains(unavailable, "fleet-wide · groups unavailable 4 of 10 online") || strings.Contains(unavailable, "by current membership") {
		t.Errorf("unavailable inventory:\n%s", unavailable)
	}
}

// The Overview request carries the runner filters.
func TestOverviewRequestCarriesRunnerFilters(t *testing.T) {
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
