package web

import (
	"strings"
	"testing"
)

// ?mock=1 serves Overview.runner_minutes like the server: fleet is the
// fleet jobs' minutes, outside is the provider rows' sum, and total is
// fleet + outside, in every Overview window (SPEC §5.2).
func TestMockRunnerMinutesAddUp(t *testing.T) {
	got := runJS(t, `
const store = new Map();
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
await handle("POST", "/api/ui/login", { password: "x" }, "");
for (const w of ["1h", "24h", "7d"]) {
  const d = await handle("GET", "/api/ui/overview?window=" + w, null, "");
  const m = d.runner_minutes;
  const providers = d.providers.reduce((a, p) => a + p.minutes, 0);
  const close = (a, b) => Math.abs(a - b) < 0.11;
  console.log(w, close(m.total, m.fleet + m.outside), close(m.fleet, d.jobs.minutes), close(m.outside, providers), m.fleet > 0);
}`)
	want := "1h true true true true\n24h true true true true\n7d true true true true"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The Overview row's last card is the split: Fleet minutes, then the
// minutes outside the fleet and their share, from runner_minutes.
func TestOverviewFleetMinutesCard(t *testing.T) {
	got := runJS(t, `
`+fakeDOM+`
Node.prototype.replaceChildren = function (...xs) { this.kids = []; this.append(...xs); };
globalThis.HTMLTableCellElement = class extends Node {};
globalThis.HTMLElement = Node;
globalThis.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
globalThis.ResizeObserver = class { observe() {} disconnect() {} };
const ov = await import("./js/pages/overview.js");
const main = new Node("main");
const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
const d = await ov.load(ctx);
d.ov.runner_minutes = { fleet: 1500, outside: 132, total: 1632 };
ov.view(ctx, d);
const text = main.textContent.replace(/\s+/g, " ");
if (!text.includes("Fleet minutes")) console.log("NO LABEL");
const j = text.indexOf("min outside fleet");
console.log(j >= 0 ? text.slice(Math.max(0, j - 40), j + 30) : "MISSING: " + text.slice(0, 400));
console.log(text.includes("Outside fleet 132") ? "old card" : "no old card");
process.exit(0); // the page starts refresh timers`)
	if !strings.Contains(got, "1,500 min 132 min outside fleet · 8%") || !strings.Contains(got, "no old card") {
		t.Fatalf("card text:\n%s", got)
	}
}
