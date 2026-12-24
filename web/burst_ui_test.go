package web

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The Overview's on-demand runners panel in words (SPEC.md §3.7): what would
// run now, what holds it down, and the last 24 hours with how much of them
// was recorded.
func TestBurstWords(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const b = await import("./js/burst.js");
const day = (peak_vms, vm_hours, hours_covered, peak_unserved = 0) => ({ peak_vms, vm_hours, usd: vm_hours / 2, hours_covered, peak_unserved });
const say = x => console.log(b.burstWords({ max_usd_per_day: 10, ...x }).join(" "));
say({ wanted: 0, groups: [], day: day(0, 0, 0) });
say({ wanted: 1, groups: [], day: day(1, 0.5, 3) });
say({ wanted: 6, unserved: 1, reason: "max_vms", groups: [], day: day(6, 41.25, 24, 29) });
say({ wanted: 0, unserved: 3, reason: "hours_cap", groups: [], day: day(0, 0, 24, 1) });
const read_at = new Date().toISOString(), hm = new Date(read_at).toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" });
for (const jobs of [1, 92]) console.log(b.burstWords({ wanted: 5, groups: [], day: day(0, 0, 0), earlier_read: { jobs, read_at } })[0].replace(hm, "HH:MM").replace(/ [^ ]+\.$/, " ZONE."));
say({ wanted: 0, reason: "stale", groups: [], day: day(2, 1, 24) });
console.log(["not_overdue", "public_repo", "no_pool", "idle_runner", "max_vms", "hours_cap", "spend_cap", "stale", undefined].map(b.burstReason).join("|"));
console.log(b.burstPanel(undefined));`)
	want := strings.Join([]string{
		"Would run no cloud VM now. Nothing recorded yet for the last 24 hours.",
		"Would run 1 cloud VM now. Last 24 hours: at most 1 VM at once, about 0.5 VM-hours, from the 3.0 h recorded, about $0.25 of the $10.00 a day allowed.",
		"Would run 6 cloud VMs now (VM limit reached). 1 more job would still wait. Last 24 hours: at most 6 VMs at once, about 41.3 VM-hours, about $20.63 of the $10.00 a day allowed. At the worst moment 29 more jobs would still have waited.",
		"Would run no cloud VM now (the day's VM-hours are used). 3 jobs would still wait. Last 24 hours: at most 0 VMs at once, about 0.0 VM-hours, about $0.00 of the $10.00 a day allowed. At the worst moment 1 job would still have waited.",
		"Would run 5 cloud VMs now. 1 of the waiting jobs was last read HH:MM ZONE.",
		"Would run 5 cloud VMs now. 92 of the waiting jobs were last read HH:MM ZONE.",
		"Would run no cloud VM now (GitHub was not read recently). Last 24 hours: at most 2 VMs at once, about 1.0 VM-hours, about $0.50 of the $10.00 a day allowed.",
		"Not waiting long enough yet|Public repositories get no on-demand VMs|Not allowed in Settings|Left to your free runners|VM limit reached|The day's VM-hours are used|The day's spend limit is reached|GitHub was not read recently|",
		"null",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The mock serves the panel's data under ?mock=burst, for the whole fleet
// under a project or runner filter too, and nothing while the setting is off.
func TestMockBurstOverview(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map([["agentsmith.mock", "burst"], ["agentsmith.mock.authed", "1"]]);
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
const say = async q => {
  const d = await handle("GET", "/api/ui/overview?window=24h" + q, null, "burst");
  console.log(d.burst ? [d.burst.wanted, d.burst.unserved, d.burst.reason].join(" ") : "none", (d.fleet_wide || []).includes("burst"));
};
await say("");
await say("&repos=acme/api");
await say("&runner_labels=macos");
const { burst } = await handle("GET", "/api/ui/settings", null, "burst");
await handle("PATCH", "/api/ui/settings", { burst: { ...burst, mode: "off" } }, "burst");
await say("");
// As on the server, a page that does not send azure keeps it, and null removes it.
const save = async x => (await handle("PATCH", "/api/ui/settings", { burst: { ...burst, ...x } }, "burst")).burst.azure;
console.log((await save({ azure: { region: "westeurope" } })).region, (await save({})).region, await save({ azure: null }));`)
	want := "2 2 max_vms false\n2 2 max_vms true\n2 2 max_vms false\nnone false\nwesteurope westeurope null"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The mock's Delete all pauses, Resume ends it, and both want the password.
func TestMockBurstStatus(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map([["agentsmith.mock", "burst"], ["agentsmith.mock.authed", "1"]]);
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
const call = (m, p, b) => handle(m, "/api/ui/burst" + p, b, "burst");
const say = s => console.log(s.blocked.includes("unavailable"), s.pause?.reason, s.pools[0].reason, s.vms.length);
say(await call("GET", "", null));
await call("POST", "/delete-all", { password: "wrong" }).catch(e => console.log(e.code));
const all = await call("POST", "/delete-all", { password: "demo" });
console.log(all.result);
say(all.status);
say(await call("POST", "/resume", { password: "demo" }));`)
	want := "true undefined off 0\nwrong_password\nnothing\ntrue delete_all paused 0\ntrue undefined off 0"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// #507: from a paused sync the panel says its jobs are last known, and their
// waits stop at that sync.
func TestBurstPanelLastKnown(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const { burstPanel } = await import("./js/burst.js");
const { overviewBurst, BURST_DEMO } = await import("./js/mock_burst.js");
const { staleSync } = await import("./js/stale.js");
const now = Date.now(), ago = m => new Date(now - m * 60e3).toISOString();
const groups = [{ repo: "acme/web", labels: ["self-hosted", "large"], jobs: 2, eligible: 0, eligible_busy: 0, oldest_created_at: ago(22) }];
const b = overviewBurst({ ...BURST_DEMO, wait_s: 600 }, { groups, stale: true, as_of: ago(20) }, now);
console.log(b.wanted, b.reason, b.groups[0].overdue);
console.log(squash(burstPanel(b, null, staleSync({ configured: true, stale: true, last_success_at: ago(20), pause_reason: "github_reserve", next_retry_at: ago(-30) }))));
process.exit(0);`)
	for _, want := range []string{"0 stale 0\n", "Waiting, last known", "Oldest wait, last known", " 2m 00s ", "Waiting jobs: As of ", "GitHub sync paused until ", "Would run no cloud VM now (GitHub was not read recently)."} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "22m 00s") {
		t.Errorf("the wait grew:\n%s", got)
	}
}

// The Settings card says when a dry run's limits are above the server's
// defaults, and only then.
func TestBurstRaisedLimits(t *testing.T) {
	t.Parallel()
	def, err := json.Marshal(api.DefaultBurstSettings())
	if err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `const { raisedLimits } = await import("./js/burst.js");
const def = `+string(def)+`;
const say = x => console.log(raisedLimits({ ...def, mode: "dry_run", ...x }) || "none");
say({});
say({ max_vms: 1, max_usd_per_day: 5, max_vm_hours_per_day: 10 });
say({ mode: "off", max_vms: 50 });
say({ max_vms: 50, max_usd_per_day: 1000, max_vm_hours_per_day: 480 });
for (const k of ["max_vms", "max_usd_per_day", "max_vm_hours_per_day"]) console.log(raisedLimits({ ...def, mode: "dry_run", [k]: def[k] + 1 }) !== "");`)
	want := "none\nnone\nnone\n" +
		"These limits are raised for measuring: 50 VMs at once, $1000.00 and 480 VM-hours a day. The defaults are 6 VMs at once, $10.00 and 48 VM-hours a day. " +
		"A dry run spends nothing, but lower them before cloud VMs can be turned on.\ntrue\ntrue\ntrue"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// #576: a public repository has its own reason before no_pool, and a new pool
// can't name one.
func TestMockBurstPublicRepo(t *testing.T) {
	t.Parallel()
	got := runJS(t, `
const store = new Map([["agentsmith.mock", "burst"], ["agentsmith.mock.authed", "1"]]);
globalThis.sessionStorage = { getItem: k => (store.has(k) ? store.get(k) : null), setItem: (k, v) => store.set(k, String(v)) };
globalThis.location = { search: "" };
const { handle } = await import("./js/mock.js");
const { overviewBurst, BURST_DEMO } = await import("./js/mock_burst.js");
const now = Date.now(), labels = ["self-hosted", "large"];
const say = (min, isPublic) => console.log(overviewBurst({ ...BURST_DEMO, wait_s: 600 }, { groups: [{ repo: "Acme/Docs", labels, jobs: 2, eligible: 0, eligible_busy: 0, oldest_created_at: new Date(now - min * 60e3).toISOString() }] }, now, isPublic).groups[0].reason);
say(20, () => true); say(5, () => true); say(20);
const { burst } = await handle("GET", "/api/ui/settings", null, "burst");
const pools = [{ repos: ["Acme/Docs"], labels, group: "ci" }];
const save = () => handle("PATCH", "/api/ui/settings", { burst: { ...burst, pools } }, "burst").then(() => "saved", e => e.status + " " + e.code + " " + e.message);
console.log(await save());`)
	want := "public_repo\nnot_overdue\nno_pool\n409 burst_public_repo pool 1: acme/docs is public. Public repositories get no on-demand VMs."
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
