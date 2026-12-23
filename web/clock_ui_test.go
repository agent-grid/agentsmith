package web

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every clock time names the viewer's zone (SPEC.md §7 "Time zones"). The
// browser's names and offsets are stubbed: zone data differs by machine.
func TestClockNamesItsZone(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const dec = Date.UTC(2026, 11, 22, 7, 17), july = Date.UTC(2026, 6, 2, 21, 42);
const summer = d => +d >= Date.UTC(2026, 2, 8, 10) && +d < Date.UTC(2026, 10, 1, 9);
let zone;
Date.prototype.getTimezoneOffset = function () { return -60 * (summer(this) ? zone.july : zone.dec)[1]; };
Date.prototype.toLocaleTimeString = () => "23:17";
Intl.DateTimeFormat = class {
  constructor(locale, { timeZoneName }) {
    if (timeZoneName === "shortGeneric" && zone.generic === undefined) throw new RangeError("Value shortGeneric out of range");
    Object.assign(this, { locale, style: timeZoneName });
  }
  formatToParts(d) {
    const names = this.style === "short" ? (summer(d) ? zone.july : zone.dec)[0] : zone.generic;
    // A name only one locale has: the others say the offset, or a place.
    const value = names[this.locale] || names.other || names;
    return [{ type: "literal", value: " " }, { type: "timeZoneName", value }];
  }
};
const gb = (name, other) => ({ "en-GB": name, other });
const zones = {
  "Pacific, always UTC-7": { dec: ["PDT", -7], july: ["PDT", -7], generic: "PT" },
  "Pacific": { dec: ["PST", -8], july: ["PDT", -7], generic: "PT" },
  "Pacific, no shortGeneric": { dec: ["PDT", -7], july: ["PDT", -7] },
  "Berlin": { dec: [gb("CET", "GMT+1"), 1], july: [gb("CEST", "GMT+2"), 2], generic: gb("CET", "Germany Time") },
  "Berlin, long names only": { dec: [gb("CET", "GMT+1"), 1], july: [gb("CEST", "GMT+2"), 2], generic: "Germany Time" },
  "London": { dec: ["GMT", 0], july: [gb("BST", "GMT+1"), 1], generic: gb("GMT", "United Kingdom Time") },
  "Phoenix": { dec: ["MST", -7], july: ["MST", -7], generic: "MST" },
  "Adelaide": { dec: [{ "en-AU": "ACDT", other: "GMT+10:30" }, 10.5], july: [{ "en-AU": "ACST", other: "GMT+9:30" }, 9.5], generic: { "en-AU": "ACT", other: "South Australia Time" } },
  "Tokyo": { dec: ["GMT+9", 9], july: ["GMT+9", 9], generic: "Japan Time" },
  "Kolkata": { dec: ["GMT+5:30", 5.5], july: ["GMT+5:30", 5.5], generic: "India Time" },
  "UTC": { dec: ["UTC", 0], july: ["UTC", 0], generic: "GMT" },
};
for (const [name, z] of Object.entries(zones)) {
  zone = z;
  const c = await import("./js/clock.js?" + encodeURIComponent(name));
  console.log(name + ": " + [c.clock(dec), c.zoneCaption(dec), c.zoneCaption(july)].join(" | "));
}
zone = zones.Pacific;
const c = await import("./js/clock.js?again");
console.log(c.zoneCaption(july, dec));
// 00:30, both 01:30s and 02:30 on the night the clocks go back; both sides of
// the hour they skip in spring.
const at = (m, d, h) => c.zoneName(Date.UTC(2026, m, d, h, 30));
console.log([at(10, 1, 7), at(10, 1, 8), at(10, 1, 9), at(10, 1, 10), at(2, 8, 9), at(2, 8, 10)].join(" "));`)
	want := strings.Join([]string{
		"Pacific, always UTC-7: 23:17 PT | Times in PT (UTC\u22127) | Times in PT (UTC\u22127)",
		"Pacific: 23:17 PT | Times in PT (UTC\u22128) | Times in PT (UTC\u22127)",
		"Pacific, no shortGeneric: 23:17 PDT | Times in PDT (UTC\u22127) | Times in PDT (UTC\u22127)",
		"Berlin: 23:17 CET | Times in CET (UTC+1) | Times in CEST (UTC+2)",
		"Berlin, long names only: 23:17 CET | Times in CET (UTC+1) | Times in CEST (UTC+2)",
		"London: 23:17 GMT | Times in GMT (UTC) | Times in BST (UTC+1)",
		"Phoenix: 23:17 MST | Times in MST (UTC\u22127) | Times in MST (UTC\u22127)",
		"Adelaide: 23:17 ACDT | Times in ACDT (UTC+10:30) | Times in ACST (UTC+9:30)",
		"Tokyo: 23:17 UTC+9 | Times in UTC+9 | Times in UTC+9",
		"Kolkata: 23:17 UTC+5:30 | Times in UTC+5:30 | Times in UTC+5:30",
		"UTC: 23:17 UTC | Times in UTC | Times in UTC",
		"Times in PT (UTC\u22127), then PT (UTC\u22128)",
		"PT PDT PST PT PT PT",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The forms a clock time takes, in runJS's zone.
func TestClockForms(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const t = Date.UTC(2026, 0, 2, 22, 42);
const c = await import("./js/clock.js");
console.log([c.stamp(t), c.clockRange(t, t + 300e3), c.clockOrStamp(t, t + 60e3), c.clockOrStamp(t, t + 86400e3), c.bareTime(t)].join(" | "));
console.log(JSON.stringify([c.clock(null), c.clock(""), c.stamp("nope"), c.clockOrStamp(undefined), c.zoneName("nope")]));`)
	want := "02 Jan, 14:42 PT | 14:42\u201314:47 PT | 14:42 PT | 2 Jan, 14:42 PT | 14:42\n" + `["","","","",""]`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A clock time is formatted only by clock.js, which names the zone: any
// other file asking for hours or minutes would show a bare local time.
func TestClockTimesOnlyFromClockJS(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
		"last known 14:42 PT",
		"Drained · offline, last known 14:42 PT",
		"offline since 2 Jan, 14:42 PT",
		"Times in PT (UTC\u22128)",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
