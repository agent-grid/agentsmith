package web

import (
	"strings"
	"testing"
)

// #188: machine alerts in words, and ?mock=saturated carrying all three.
func TestMachinePressureWords(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const p = await import("./js/pressure.js");
const now = Date.parse("2026-11-30T12:00:00Z");
const w = a => { const x = p.alertWords(a, now); return [x.what, x.meta].filter(Boolean).join(" | "); };
console.log([
  w({ kind: "disk_full", severity: "warning", disk_pct: 94.2, disk_free: 14 * 1024 ** 3, since: "2026-11-30T10:00:00Z", last_at: "2026-11-30T11:00:00Z" }),
  w({ kind: "memory_pressure", severity: "critical", mem_pct: 99.4, swap_used: 35 * 1024 ** 3, since: "2026-11-30T06:00:00Z" }),
  w({ kind: "memory_pressure", severity: "warning", mem_pct: 60, mem_stall_pct: 23.4, swap_used: 1, since: "2026-11-30T11:00:00Z" }),
  w({ kind: "memory_pressure", severity: "warning", mem_level: 2, since: "2026-11-30T11:00:00Z" }),
  w({ kind: "jobs_slow", severity: "warning", factor: 3.2, p50_s: 960, baseline_p50_s: 300, jobs: 14, baseline_jobs: 210 }),
  [p.diskLevel(89.9), p.diskLevel(90), p.diskLevel(95)].map(String).join(","),
  p.alertKind({ severity: "critical" }) + "," + p.alertKind({ severity: "warning" }),
].join("\n"));`)
	want := strings.Join([]string{
		"disk 94% full (14.0 GiB free) | for 1h 00m",
		"memory 99% full and swapping 35.0 GiB | for 6h 00m",
		"short of memory: tasks waited for it 23% of the last minute | for 1h 00m",
		"short of memory: macOS reports high pressure | for 1h 00m",
		"jobs take 3.2× their usual time | median 16m 00s vs 5m 00s",
		"null,warn,fail",
		"fail,warn",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestMockSaturatedMachineAlerts(t *testing.T) {
	t.Parallel()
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

// #510: swap as used / total, "no swap", or as before from an older agent;
// the fullest disk with its mount, and an older agent's unnamed one.
func TestSwapAndDiskWords(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const p = await import("./js/pressure.js");
const w = await import("./js/waiting.js");
const G = 1024 ** 3;
const f = l => { const d = p.fullestDisk(l); return d ? [d.mount, Math.round(d.pct), d.home].join("|") : "none"; };
console.log([
  p.swapWords({ swap_total: 4 * G }, { swap_used: 1.5 * G }), p.swapWords({ swap_total: 4 * G }, { swap_used: 0 }),
  p.swapWords({ swap_total: 0 }, { swap_used: 0 }), p.swapWords({}, { swap_used: 2 * G }), String(p.swapWords({}, { swap_used: G - 1 })),
  f(null), f({ disk_total: 100, disk_used: 40 }),
  f({ disk_total: 100, disk_used: 40, disks: [{ mount: "/", total: 100, used: 40 }, { mount: "/mnt/data", total: 100, used: 94 }] }),
  f({ disk_total: 100, disk_used: 97, disks: [{ mount: "/mnt/data", total: 50, used: 10 }] }),
  p.alertWords({ kind: "disk_full", disk_pct: 94, disk_mount: "/mnt/data" }).what,
  w.pressureWords({ pressure: ["disk_full", "memory_swap"], disk_pct: 94, disk_mount: "/mnt/data" }),
].join("\n"));`)
	want := strings.Join([]string{
		"swap 1.5 / 4.0 GiB", "swap 0 B / 4.0 GiB", "no swap", "swap 2.0 GiB", "null",
		"none", "|40|true", "/mnt/data|94|false", "|97|true",
		"disk /mnt/data 94% full",
		"94% disk-full on /mnt/data and short of memory",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
