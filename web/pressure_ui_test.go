package web

import (
	"strings"
	"testing"
)

// #188: machine alerts in words, and ?mock=saturated carrying all three.
func TestMachinePressureWords(t *testing.T) {
	got := runJS(t, `const p = await import("./js/pressure.js");
const now = Date.parse("2026-11-30T12:00:00Z");
const w = a => { const x = p.alertWords(a, now); return [x.what, x.meta].filter(Boolean).join(" | "); };
console.log([
  w({ kind: "disk_full", severity: "warning", disk_pct: 94.2, disk_free: 14 * 1024 ** 3, since: "2026-11-30T10:00:00Z", last_at: "2026-11-30T11:00:00Z" }),
  w({ kind: "memory_pressure", severity: "critical", mem_pct: 99.4, swap_used: 35 * 1024 ** 3, since: "2026-11-30T06:00:00Z" }),
  w({ kind: "jobs_slow", severity: "warning", factor: 3.2, p50_s: 960, baseline_p50_s: 300, jobs: 14, baseline_jobs: 210 }),
  [p.diskLevel(89.9), p.diskLevel(90), p.diskLevel(95)].map(String).join(","),
  p.alertKind({ severity: "critical" }) + "," + p.alertKind({ severity: "warning" }),
].join("\n"));`)
	want := strings.Join([]string{
		"disk 94% full (14.0 GiB free) | for 1h 00m",
		"memory 99% full and swapping 35.0 GiB | for 6h 00m",
		"jobs take 3.2× their usual time | median 16m 00s vs 5m 00s",
		"null,warn,fail",
		"fail,warn",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestMockSaturatedMachineAlerts(t *testing.T) {
	got := runJS(t, mockPrelude+`
const ov = await handle("GET", "/api/ui/overview?window=24h", null, "saturated");
console.log(ov.machine_alerts.map(a => a.kind + ":" + a.severity).join(","));
const ms = await handle("GET", "/api/ui/machines", null, "saturated");
console.log(ms.items.filter(m => m.alerts).map(m => m.display_name + "=" + m.alerts.length).join(","));
const d = await handle("GET", "/api/ui/overview?window=24h", null, "");
console.log(Array.isArray(d.machine_alerts));`)
	want := "memory_pressure:critical,disk_full:warning,jobs_slow:warning\nmac-1=3\ntrue"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
