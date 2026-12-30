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
const { costTile, costPanels, costWarning, usd } = await import("./js/costs.js");
const now = Date.UTC(2026, 4, 10, 12), machine = (display_name, status = "online") => ({ id: "m-" + display_name, display_name, status });
const fleet = [machine("box-1"), machine("box-2", "offline"), machine("build-1"), machine("new-1")];
const scaler = { machines: ["m-box-1", "m-box-2", "m-build-1"].map(machine_id => ({ machine_id })) };
const c = costs({ ...COST_SETTINGS, scaler }, fleet, now);
const tile = t => { const main = new Node("main"); main.appendChild(t); return show(read(main, "Cost")); };
console.log("card: " + tile(costTile(c)));
c.limit.usd = 25; c.limit.reached = true;
console.log("reached: " + text(costTile(c)).includes("daily limit"));
c.runs_today = 34;
console.log("a run: " + text(costTile(c)).includes("$0.30 a CI run today"));
const w = costWarning(c);
console.log("warning: " + [w.what, w.meta, w.sig, costWarning(null), costWarning({})].join(" | "));
console.log("not read: " + tile(costTile(null)));
// The server's day, in its own words, whatever the browser's zone is.
const there = structuredClone(c);
Object.assign(there, { day_starts: "00:00 CET (UTC+1)", month_start: "2026-05-01T00:00:00+01:00", since: "2026-05-04T00:00:00+01:00" });
const said = text(costTile(there));
console.log("zone: " + ["Today began at 00:00 CET (UTC+1), the server's time.", "counts from 4 May", "starts again with the day", "UTC."].map(x => said.includes(x)));
const none = costs({ vm_prices: [], vm_limit: { usd_per_day: 100 }, scaler: { machines: [] } }, fleet, now);
console.log("no prices: " + costTile(none) + " " + costPanels(none).length);
for (const p of costPanels(c)) {
  console.log(p.attrs["data-scope"]);
  walk(p, n => { if (n.tag === "tr") console.log("  " + n.kids.flat().filter(Boolean).map(text).join(" | ")); });
  walk(p, n => { if (n.attrs && ["storage-sum", "cost-no-agent"].includes(n.attrs["data-scope"])) console.log("  = " + text(n)); });
}
// build-1 removed and enrolled again: one disk, not two, and no link to the old one.
const again = structuredClone(c), old = structuredClone(c.machines.find(m => m.name === "build-1"));
again.machines.push({ ...old, id: "m-old", on: false, removed: true });
const [cost, disks] = costPanels(again);
const rowsOf = p => { const out = []; walk(p, n => { if (n.tag === "tr" && text(n).includes("build-1")) out.push(n.kids.flat().filter(Boolean).slice(0, 2).map(text).join(" ")); }); return out.sort().join(", "); };
console.log("enrolled again: " + rowsOf(cost) + " / " + rowsOf(disks));
console.log([0, 0.004, 12.345, 1234.5].map(usd).join(" "));
process.exit(0);`)
	want := `card: $0.85 /h | $10.20 today | $2.52 idle | $126.70 month | $6.30 of $25.00 limit | 1 without a price … Machines on (3) = $0.53/h / Disks, addresses, owned hardware = $0.32/h / Machines under the limit = 3
reached: true
a run: true
warning: Daily cost limit reached | $25.00 of $25.00 today | limit:2026-05-10T00:00:00.000Z |  | 
not read: – not available | Could not be read
zone: true,true,true,false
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
enrolled again: build-1 On, build-1 Removed / build-1 On, build-1 On
$0.00 $0.00 $12.35 $1,235`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The import reads the day, service, region and amount of an export and drops
// everything else in it, so that is all the server is ever sent.
func TestCloudBill(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+liveCards+`
const { billRows, billPanel } = await import("./js/cloudbill.js");
const rows = billRows("\ufeffSubscriptionId,Date,MeterCategory,ResourceId,Resource Location,Cost USD\r\n" +
  'sub-secret,05/09/2026,Storage,"/group/secret, ""x""",EastUS,1.5\r\n' +
  "sub-secret,2026-05-09,Storage,/group/other,eastus,2.5E-1\n\n" +
  "sub-secret,20260510,,/group/other,,-1\n");
console.log(JSON.stringify(rows));
for (const [text, name] of [["", "empty"], ["Date,Cost\n1,2", "columns"], ["Date,ServiceName,ResourceLocation,Cost\n2026-05-09,a,b,1", "no currency"],
  ["Date,ServiceName,ResourceLocation,Cost,Currency\n2026-05-09,a,b,1,USD\n2026-05-09,a,b,1,EUR", "euros"], ["Date,ServiceName,ResourceLocation,CostUSD\nsoon,a,b,1", "date"], ["Date,ServiceName,ResourceLocation,CostUSD\n13/05/2026,a,b,1", "day first"], ["Date,ServiceName,ResourceLocation,CostUSD\n2026-02-30,a,b,1", "no such day"],
  ["Date,ServiceName,ResourceLocation,CostUSD\n2026-05-09,a,b,", "no amount"], ['Date,ServiceName\n"2026', "cut off"]]) {
  try { billRows(text); console.log(name + ": read"); } catch (e) { console.log(name + ": " + e.message); }
}
const b = { month: "2026-05", month_usd: 30, year_usd: 90, services: [{ name: "Storage", usd: 30 }], regions: [{ name: "eastus", usd: 30 }],
  days: [{ day: "2026-05-10", usd: 10, provisional: true }, { day: "2026-05-09", usd: 20, estimate_usd: 19, unpriced: 2 }, { day: "2026-05-08", usd: -0.5, unpriced: 1 }] };
const p = billPanel(b);
walk(p, n => { if (n.attrs && /^bill-/.test(n.attrs["data-scope"] || "")) console.log(text(n)); if (n.tag === "tr") console.log("  " + n.kids.flat().filter(Boolean).map(text).join(" | ")); });
console.log("none: " + billPanel(null) + " " + billPanel({ days: [] }));
process.exit(0);`)
	want := `[{"day":"2026-05-09","service":"Storage","region":"eastus","usd":1.75},{"day":"2026-05-10","service":"Unassigned","region":"unassigned","usd":-1}]
empty: The file has no rows.
columns: Missing: ServiceName, ResourceLocation.
no currency: Missing: CostUSD, or Currency beside Cost.
euros: Row 3: the currency is not USD.
date: Row 2: the date can't be read, use 2026-05-10 or 05/10/2026 (month first).
day first: Row 2: the date can't be read, use 2026-05-10 or 05/10/2026 (month first).
no such day: Row 2: the date can't be read, use 2026-05-10 or 05/10/2026 (month first).
no amount: Row 2: the cost is not a number.
cut off: The file ends inside a quoted cell. Is it complete?
$30.00 in May · $90.00 in 2026
Storage $30.00
eastus $30.00
  Day | Billed | Estimate
  10 May | $10.00 not final | – not available
  9 May | $20.00 | $19.00 + 2 without a price
  8 May | -$0.50 | – not available + 1 without a price
none: null null`
	if strings.TrimSpace(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
