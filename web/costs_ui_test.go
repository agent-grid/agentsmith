package web

import (
	"strings"
	"testing"
)

// The pages of SPEC.md §3.9 over ?mock=costs' settings: what is flagged, and
// what is never shown as $0.
func TestCostPages(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+liveCards+`
const { costs, COST_SETTINGS } = await import("./js/mock_costs.js");
const { costTile, costPanels, usd } = await import("./js/costs.js");
const now = Date.UTC(2026, 4, 10, 12), machine = (display_name, status = "online") => ({ id: "m-" + display_name, display_name, status });
const fleet = [machine("box-1"), machine("box-2", "offline"), machine("build-1"), machine("new-1")];
const c = costs(COST_SETTINGS, fleet, now);
const tile = t => { const main = new Node("main"); main.appendChild(t); return show(read(main, "Cost")); };
console.log("card: " + tile(costTile(c)));
c.limit.usd = 25; c.limit.reached = true;
console.log("reached: " + text(costTile(c)).includes("daily limit"));
console.log("not read: " + tile(costTile(null)));
const none = costs({ vm_prices: [], vm_limit: { usd_per_day: 100, names: [] } }, fleet, now);
console.log("no prices: " + costTile(none) + " " + costPanels(none).length);
for (const p of costPanels(c)) {
  console.log(p.attrs["data-scope"]);
  walk(p, n => { if (n.tag === "tr") console.log("  " + n.kids.flat().filter(Boolean).map(text).join(" | ")); });
  walk(p, n => { if (n.attrs && ["storage-sum", "cost-no-agent"].includes(n.attrs["data-scope"])) console.log("  = " + text(n)); });
}
console.log([0, 0.004, 12.345, 1234.5].map(usd).join(" "));
process.exit(0);`)
	want := `card: $0.85 /h | $10.20 today | $2.52 idle | $126.70 month | $6.30 of $25.00 limit | 1 without a price … Machines on (3) = $0.53/h / Disks, addresses, owned hardware = $0.32/h / Machines under the limit = 3
reached: true
not read: – not available | Could not be read
no prices: null 0
panel:Cost by machine
  Machine | State | Per hour on | Hours on today | Idle today | Today | Month
  All | 3 on, 1 off | $0.53 | 36.0 | $2.52 | $10.20 | $126.70
  box-1 | On | $0.40 | 12.0 | $1.92 | $5.19 | $48.81
  build-1 | On | $0.125 | 12.0 | $0.60 | $3.98 | $45.92
  box-2 | Off | $0.40 | 0.0 | $0.00 | $0.39 | $23.85
  new-1 | On | no price | 12.0 | – not available | – not available | – not available
  = 3 priced names have no agent: not counted
panel:Storage
  Machine | State | Disk | Size | Tier | Month
  attached to nothing | – not available | old build disk | 256 GB | Premium P15 | $38.00
  build-1 | On | data | 1,024 GB | Premium P30 | $130.00
  build-1 | On | – not available | 256 GB | Standard SSD E15 | $21.00 + operations, not in list price
  box-1 | On | – not available | 128 GB | Premium P10 | $20.00
  box-2 | Off | – not available | 128 GB | Premium P10 | $20.00
  = $229.00 a month · $20.00 on machines that are off · $38.00 attached to nothing
$0.00 $0.00 $12.35 $1,235`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
