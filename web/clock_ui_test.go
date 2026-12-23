package web

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every clock time names the viewer's zone (SPEC.md §7 "Time zones").
func TestClockNamesItsZone(t *testing.T) {
	got := runJS(t, `
const t = Date.UTC(2026, 0, 2, 22, 42), july = Date.UTC(2026, 6, 2, 21, 42);
for (const tz of ["America/Los_Angeles", "Europe/Berlin", "Australia/Sydney", "Asia/Tokyo", "Asia/Kolkata", "America/Sao_Paulo", "Europe/London", "UTC"]) {
  process.env.TZ = tz;
  const c = await import("./js/clock.js?" + tz);
  console.log([c.clock(t), c.zoneCaption(t), c.zoneName(july)].join(" | "));
}
process.env.TZ = "America/Los_Angeles";
const c = await import("./js/clock.js?again");
console.log([c.stamp(t), c.clockRange(t, t + 300e3), c.clockOrStamp(t, t + 60e3), c.clockOrStamp(t, t + 86400e3), c.bareTime(t)].join(" | "));
console.log(c.zoneCaption(Date.UTC(2026, 2, 7), Date.UTC(2026, 2, 9)));
console.log(JSON.stringify([c.clock(null), c.clock(""), c.stamp("nope"), c.clockOrStamp(undefined)]));`)
	want := strings.Join([]string{
		"14:42 PST | Times in PST (UTC\u22128) | PDT",
		"23:42 CET | Times in CET (UTC+1) | CEST",
		"09:42 AEDT | Times in AEDT (UTC+11) | AEST",
		"07:42 UTC+9 | Times in UTC+9 | UTC+9",
		"04:12 UTC+5:30 | Times in UTC+5:30 | UTC+5:30",
		"19:42 UTC\u22123 | Times in UTC\u22123 | UTC\u22123",
		"22:42 GMT | Times in GMT (UTC) | BST",
		"22:42 UTC | Times in UTC | UTC",
		"02 Jan, 14:42 PST | 14:42\u201314:47 PST | 14:42 PST | 2 Jan, 14:42 PST | 14:42",
		"Times in PST (UTC\u22128), then PDT (UTC\u22127)",
		`["","","",""]`,
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A clock time is formatted only by clock.js, which names the zone: any
// other file asking for hours or minutes would show a bare local time.
func TestClockTimesOnlyFromClockJS(t *testing.T) {
	bare := regexp.MustCompile(`toLocaleTimeString|hour: '2-digit'|toLocaleString\(\)`)
	err := filepath.WalkDir("static/js", func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".js" || filepath.Base(p) == "clock.js" {
			return err
		}
		src, err := os.ReadFile(p)
		if m := bare.Find(src); m != nil {
			t.Errorf("%s formats a clock time itself (%s): use clock.js", p, m)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Where the words appear: drain lines, chart tips, and one caption by the
// Overview's chart.
func TestClockTimesOnThePages(t *testing.T) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+`
const dr = await import("./js/drain.js");
const ff = await import("./js/routing.js");
const at = new Date(Date.UTC(2020, 0, 2, 22, 42)).toISOString();
console.log(dr.staleLabel({ stale: true, reported_at: at }));
console.log(dr.lineOf({ state: "drained", stale: true, reported_at: at }));
console.log(ff.reasonText({ reason: "offline", offline_since: at }, "acme/web"));
const main = new Node("main");
const ctx = { main, query: new URLSearchParams("window=24h"), reload() {} };
const d = await ov.load(ctx);
d.ov.timeseries = d.ov.timeseries.map((p, i) => ({ ...p, t: new Date(Date.UTC(2026, 0, 2, 8, i * 5)).toISOString() }));
ov.view(ctx, d);
walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "chart-zone") console.log(n.textContent); });
process.exit(0);`)
	want := strings.Join([]string{
		"last known 14:42 PST",
		"Drained · offline, last known 14:42 PST",
		"offline since 2 Jan, 14:42 PST",
		"Times in PST (UTC\u22128)",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
