package web

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The dry run's panel in sentences (SPEC.md §3.7): how many VMs would start,
// what holds the rest back and which setting that is, and a rough cost of the
// recorded part of the last 24 hours. The limits are those of the saved settings.
func TestBurstWords(t *testing.T) {
	t.Parallel()
	got := runJS(t, `const b = await import("./js/burst.js");
const set = { wait_s: 600, max_vms: 6, max_vm_hours_per_day: 48, max_usd_per_day: 10 };
const day = (peak_vms, vm_hours, hours_covered, peak_unserved = 0) => ({ peak_vms, vm_hours, usd: vm_hours / 2, hours_covered, peak_unserved });
const say = (x, more) => console.log(b.burstWords({ max_usd_per_day: 10, unserved: 0, groups: [], ...x }, { ...set, ...more }).join(" / ").replace(" This is a dry run: nothing is started and nothing is spent.", " DRY."));
say({ wanted: 0, day: day(2, 0, 0) });
say({ wanted: 0, day: day(0, 0, 0.1) });
say({ wanted: 1, day: day(1, 0.5, 3) }, { wait_s: 90 });
say({ wanted: 6, unserved: 1, reason: "max_vms", day: day(6, 41.25, 24, 29) });
say({ wanted: 0, unserved: 1, reason: "max_vms", existing_no_agent: 1, day: day(1, 1, 24) }, { max_vms: 1 });
say({ wanted: 0, unserved: 3, reason: "hours_cap", existing_no_agent: 2, day: day(2, 19, 24, 1) }, { max_vm_hours_per_day: 19 });
say({ wanted: 0, unserved: 3, reason: "hours_cap", day: day(2, 48, 24) });
say({ wanted: 0, unserved: 3, reason: "spend_cap", day: day(2, 30, 24) });
say({ wanted: 0, reason: "stale", as_of: new Date().toISOString(), day: day(0, 0, 24) });
say({ wanted: 3, kept: 2, day: day(3, 1, 24) });
say({ wanted: 1, kept: 1, day: day(0, 0, 0) });
const read_at = new Date().toISOString(), hm = new Date(read_at).toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" });
const at = (x, st) => console.log(b.burstWords({ wanted: 5, as_of: read_at, day: day(0, 0, 0), ...x }, set, st).join(" / ").replaceAll(hm, "HH:MM").replace(/(HH:MM) [^ .,]+/g, "$1 ZONE"));
for (const jobs of [1, 92]) at({ earlier_read: { jobs, read_at } });
at({}, { asOf: "", why: "" });`)
	const cost = "It counts the time jobs waited too long and the VMs kept after a read that was not complete, not how long the jobs then run, so the real cost can be very different."
	const none = "If cloud VMs were turned on, none would start now. DRY. / "
	const five = "If cloud VMs were turned on, 5 would start now for jobs that have waited over 10 min. This is a dry run: nothing is started and nothing is spent. Read at HH:MM ZONE. / Too little of the last 24 hours is recorded to show a cost. / "
	want := strings.Join([]string{
		none + "Too little of the last 24 hours is recorded to show a cost.",
		none + "In the 0.1 hours recorded of the last 24, no cloud VM would have started.",
		"If cloud VMs were turned on, 1 would start now for a job that has waited over 1.5 min. DRY. / Rough cost for the 3.0 hours recorded of the last 24: $0.25 (your limit is $10.00 a day). " + cost + " At most 1 VM at once.",
		"If cloud VMs were turned on, 6 would start now for jobs that have waited over 10 min. DRY. / 1 more job would keep waiting, because of your limit of 6 VMs at once. To change it, see “VMs at once, at most” above. / Rough cost for the last 24 hours: $20.63 (your limit is $10.00 a day). " + cost + " At most 6 VMs at once. Your limits would have kept up to 29 jobs waiting at a time.",
		none + "1 job would keep waiting, because of your limit of 1 VM at once. To change it, see “VMs at once, at most” above. / 1 online runner without an AgentSmith agent has the labels listed under “Jobs that may use them”, so it counts toward your limit of 1 VM at once. / Rough cost for the last 24 hours: $0.50 (your limit is $10.00 a day). " + cost + " At most 1 VM at once.",
		none + "3 jobs would keep waiting, because the last 24 hours would already have used up your limit of 19 VM-hours a day. To change it, see “VM-hours a day, at most” (under “More limits”) above. / 2 online runners without an AgentSmith agent have the labels listed under “Jobs that may use them”, so they count toward your limit of 6 VMs at once. / Rough cost for the last 24 hours: $9.50 (your limit is $10.00 a day), for 19.0 VM-hours (the hours of all VMs added up). " + cost + " At most 2 VMs at once. Your limits would have kept up to 1 job waiting at a time.",
		none + "3 jobs would keep waiting, because the last 24 hours would already have used up your limits of 48 VM-hours a day and $10.00 a day. To change them, see “VM-hours a day, at most” (under “More limits”) and “Spend a day, at most, US$” above. / Rough cost for the last 24 hours: $24.00 (your limit is $10.00 a day), for 48.0 VM-hours (the hours of all VMs added up). " + cost + " At most 2 VMs at once.",
		none + "3 jobs would keep waiting, because the last 24 hours would already have used up your limit of $10.00 a day. To change it, see “Spend a day, at most, US$” above. / Rough cost for the last 24 hours: $15.00 (your limit is $10.00 a day). " + cost + " At most 2 VMs at once.",
		"How many cloud VMs would start now is not known: the list of waiting jobs is not up to date. DRY. / In the last 24 hours, no cloud VM would have started.",
		"If cloud VMs were turned on, 1 would start now for a job that has waited over 10 min. DRY. / The last read of the waiting jobs was not complete, so 2 VMs from the count before it would be kept until a complete read, or until half of a daily limit is used. / Rough cost for the last 24 hours: $0.50 (your limit is $10.00 a day). " + cost + " At most 3 VMs at once.",
		none + "The last read of the waiting jobs was not complete, so 1 VM from the count before it would be kept until a complete read, or until half of a daily limit is used. / Too little of the last 24 hours is recorded to show a cost.",
		five + "1 of the waiting jobs was last seen on GitHub at HH:MM ZONE and may have started since.",
		five + "92 of the waiting jobs were last seen on GitHub some time ago, the first of them at HH:MM ZONE, and may have started since.",
		"How many cloud VMs would start now is not known: the list of waiting jobs is not up to date. This is a dry run: nothing is started and nothing is spent. / Too little of the last 24 hours is recorded to show a cost.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Each reason that the decision gives a row, taken from its source, has a
// sentence, with the saved limits.
func TestBurstReasonsHaveWords(t *testing.T) {
	t.Parallel()
	read := func(file, re string) [][]string {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return regexp.MustCompile(re).FindAllStringSubmatch(string(b), -1)
	}
	code := map[string]string{}
	for _, m := range read("../internal/api/burst.go", `(BurstReason\w+)\s+= "(\w+)"`) {
		code[m[1]] = m[2]
	}
	want := map[string]string{
		"":            "One for each job that waited that long.",
		"not_overdue": "None of these jobs has waited over 10 min.",
		"public_repo": "Public repositories get no cloud VMs.",
		"no_pool":     "This repository with these labels is not in the list “Jobs that may use them” above.",
		"idle_runner": "Free runners of yours can take 2 of these jobs, so they need no VM.",
		"max_vms":     "Your limit of 6 VMs at once allows no more.",
		"hours_cap":   "The last 24 hours would already have used up your limit of 48 VM-hours a day.",
		"spend_cap":   "The last 24 hours would already have used up your limit of $10.00 a day.",
		"stale":       "GitHub was not read recently.",
	}
	used := map[string]bool{"": true}
	for _, m := range read("../internal/burst/burst.go", `api\.(BurstReason\w+)`) {
		if used[code[m[1]]] = true; code[m[1]] == "" || want[code[m[1]]] == "" {
			t.Errorf("%s (%q) has no sentence here", m[1], code[m[1]])
		}
	}
	if len(used) != len(want) {
		t.Errorf("the decision has %d reasons, this test %d", len(used), len(want))
	}
	in, _ := json.Marshal(want)
	got := runJS(t, `const { burstReason } = await import("./js/burst.js");
const set = { wait_s: 600, max_vms: 6, max_vm_hours_per_day: 48, max_usd_per_day: 10 }, b = { day: { usd: 9.99 } };
for (const [reason, want] of Object.entries(`+string(in)+`)) { const got = burstReason({ waiting: 5, overdue: 5, wanted: 3, reason }, b, set); if (got !== want) console.log(reason, got); }
for (const [g, usd] of [[{ overdue: 1, wanted: 1 }], [{ overdue: 3, wanted: 2, reason: "idle_runner" }], [{ waiting: 1, overdue: 0, reason: "not_overdue" }], [{ reason: "hours_cap" }, 10]]) console.log(burstReason(g, { day: { usd } }, set));`)
	if got != "One for the job that waited that long.\nA free runner of yours can take 1 of these jobs, so it needs no VM.\nThis job has not waited over 10 min.\nThe last 24 hours would already have used up your limits of 48 VM-hours a day and $10.00 a day." {
		t.Error(got)
	}
}

// The table: for which jobs, how many of them waited that long, how many VMs
// would start and why. A number that may be wrong says so, one that is not
// known is no 0, and without a job to serve it says that.
func TestBurstDetailRows(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+staleHarness+`
const { burstDetail } = await import("./js/burst.js");
const set = { wait_s: 600, max_vms: 6, max_vm_hours_per_day: 48, max_usd_per_day: 10 };
const g = (overdue, wanted, reason, waiting = 5) => ({ repo: "acme/web", labels: ["linux", "large"], waiting, overdue, wanted, reason });
const show = (x, st) => { const kids = burstDetail({ wanted: 3, unserved: 0, max_usd_per_day: 10, day: null, groups: [], ...x }, set, st); console.log(squash(kids[1])); let labels = []; walk(kids[1], n => { if (n.tag === "td") labels.push(n.attrs["data-label"]); }); return labels; };
const groups = [g(3, 2, "idle_runner"), g(1, 1, undefined, 1), g(0, 0, "not_overdue")];
console.log(show({ groups }).slice(0, 4).join("|"));
show({ groups: [...groups, g(3, 0, "max_vms")], no_agent_unknown: [{ scope: "acme/web", reason: "list_refused" }] });
show({ groups: [g(3, 0, "stale")], wanted: 0, reason: "stale" });
show({ groups: [], wanted: 0 });
show({ groups: [], wanted: 0, reason: "stale" });
process.exit(0);`)
	const head = "Repository and runner labels Waited over 10 min Would start Why acme/web linux large "
	want := strings.Join([]string{
		head + "3 of 5 jobs 2 VMs A free runner of yours can take 1 of these jobs, so it needs no VM. acme/web linux large 1 of 1 job 1 VM One for the job that waited that long. acme/web linux large 0 of 5 jobs No VM None of these jobs has waited over 10 min.",
		"Repository and runner labels|Waited over 10 min|Would start|Why",
		head + "3 of 5 jobs about 2 VMs A free runner of yours can take 1 of these jobs, so it needs no VM. acme/web linux large 1 of 1 job about 1 VM One for the job that waited that long. acme/web linux large 0 of 5 jobs No VM None of these jobs has waited over 10 min. acme/web linux large 3 of 5 jobs Perhaps none Your limit of 6 VMs at once allows no more.",
		head + "3 of 5 jobs Not known GitHub was not read recently.",
		"No job is waiting that a cloud VM could take.",
		"Too little of the last 24 hours is recorded to show a cost.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The mock serves the dry run's data under ?mock=burst, for the whole fleet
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

// #507: from a paused sync the panel says its jobs are last known, and since
// when.
func TestBurstDetailLastKnown(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const { burstDetail } = await import("./js/burst.js");
const { overviewBurst, BURST_DEMO } = await import("./js/mock_burst.js");
const { staleSync } = await import("./js/stale.js");
const now = Date.now(), ago = m => new Date(now - m * 60e3).toISOString();
const groups = [{ repo: "acme/web", labels: ["self-hosted", "large"], jobs: 2, eligible: 0, eligible_busy: 0, oldest_created_at: ago(22) }];
const set = { ...BURST_DEMO, wait_s: 600 };
const b = overviewBurst(set, { groups, stale: true, as_of: ago(20) }, now);
console.log(b.wanted, b.reason, b.groups[0].overdue);
console.log(burstDetail(b, set, staleSync({ configured: true, stale: true, last_success_at: ago(20), pause_reason: "github_reserve", next_retry_at: ago(-30) })).map(squash).join(" "));
process.exit(0);`)
	for _, want := range []string{"0 stale 0\n", "Waited over 10 min, last known", " 0 of 2 jobs Not known GitHub was not read recently.", "Waiting jobs: As of ", "GitHub sync paused until ", "How many cloud VMs would start now is not known: "} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q in\n%s", want, got)
		}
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

// #600: the Overview has no table of the dry run, only one line that is its
// last element, in words for somebody who does not know the feature. None
// while there is no dry run, or nothing on the page yet.
func TestOverviewDryRunLine(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const { dryRunLine } = await import("./js/burst.js");
const say = (x, ...rest) => { const p = dryRunLine(x && { mode: "dry_run", ...x }, ...rest); console.log(p ? squash(p) : "none"); };
say(undefined);
say({ mode: "on", wanted: 2 });
say({ wanted: 0 });
say({ wanted: 0, unserved: 3, reason: "hours_cap" });
say({ wanted: 1 });
say({ wanted: 38, unserved: 4, reason: "max_vms", earlier_read: { jobs: 9, read_at: new Date().toISOString() } });
say({ wanted: 0, reason: "stale" });
say({ wanted: 2 }, { asOf: "", why: "" });
say({ wanted: 38 }, null, true);
say({ wanted: 0, reason: "stale" }, null, true);
const unread = { no_agent_unknown: [{ scope: "acme/web", reason: "list_refused" }] }, old = { no_agent_stale: true, no_agent_as_of: new Date().toISOString() };
for (const x of [unread, old]) for (const wanted of [38, 1, 0]) say({ wanted, ...x });
say({ wanted: 38, existing_no_agent: 3, no_agent_as_of: old.no_agent_as_of, no_agent_unknown: [] });
say({ wanted: 0, reason: "stale", ...unread });

console.log("--");
const page = async (mode, tweak) => {
  const main = await overview(mode, tweak), last = main.kids.at(-1);
  let href = "";
  walk(last, n => { if (n.tag === "a") href = n.attrs.href; });
  console.log(last.attrs["data-scope"] === "on-demand-line" ? squash(last) + " " + href : "no line", squash(main).split("If cloud VMs").length - 1, squash(main).includes("Why not more"));
};
const burst = { mode: "dry_run", wanted: 2, groups: [] }; // this harness's mock has it off
await page("1", d => { d.burst = burst; });
await page("1", d => { d.burst = burst; d.runner_scope = { labels: ["linux"], groups: [], groups_status: "available", scoped: true }; });
await page("1", (o, d) => { o.burst = burst; d.sel.repos = ["acme/web"]; });
await page("1");
await page("empty", d => { d.burst = burst; });
process.exit(0);`)
	const end = " Dry run: nothing is started. Details"
	const all = " This is for the whole fleet, whatever the filter."
	const unknown = "How many cloud VMs would start now is not known: the list of waiting jobs is not up to date."
	want := strings.Join([]string{
		"none",
		"none",
		"If cloud VMs were turned on, none would start now." + end,
		"If cloud VMs were turned on, none would start now." + end,
		"If cloud VMs were turned on, 1 would start now for a job that has waited too long." + end,
		"If cloud VMs were turned on, 38 would start now for jobs that have waited too long." + end,
		unknown + end,
		unknown + end,
		"If cloud VMs were turned on, 38 would start now for jobs that have waited too long." + all + end,
		unknown + all + end,
		// a runner list that can't be read, then an old one
		"If cloud VMs were turned on, up to 38 would start now for jobs that have waited too long." + end,
		"If cloud VMs were turned on, at most 1 would start now for a job that has waited too long." + end,
		"If cloud VMs were turned on, none would start now." + end,
		"If cloud VMs were turned on, up to 38 would start now for jobs that have waited too long." + end,
		"If cloud VMs were turned on, at most 1 would start now for a job that has waited too long." + end,
		"If cloud VMs were turned on, none would start now." + end,
		// every list is current
		"If cloud VMs were turned on, 38 would start now for jobs that have waited too long." + end,
		unknown + end,
		"--",
		"If cloud VMs were turned on, 2 would start now for jobs that have waited too long." + end + " #/settings?burst=dry_run 1 false",
		"If cloud VMs were turned on, 2 would start now for jobs that have waited too long." + all + end + " #/settings?burst=dry_run 1 false",
		"If cloud VMs were turned on, 2 would start now for jobs that have waited too long." + all + end + " #/settings?burst=dry_run 1 false",
		"no line 0 false",
		"no line 0 false",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// #600: the panel in Settings. It reads on opening and after each save that
// changed something, a late answer never replaces a newer one, and the focus
// stays on the page.
func TestDryRunPanel(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+`
globalThis.HTMLTableCellElement = class extends Node {};
const { dryRunPanel } = await import("./js/burst.js");
const { ApiError } = await import("./js/api.js");
const { BURST_DEMO } = await import("./js/mock_burst.js");
Node.prototype.focus = function () { document.activeElement = this; };
let reads = [];
api.overview = (...a) => new Promise((ok, no) => { reads.push({ ok, no, a }); });
const group = { repo: "acme/web", labels: ["linux"], waiting: 3, overdue: 2, wanted: 2, oldest_created_at: new Date().toISOString() };
const ov = (wanted, x) => ({ github: { stale: false }, burst: { mode: "dry_run", wanted, unserved: 0, max_usd_per_day: 10, groups: [group], day: { hours_covered: 0 }, ...x } });
const store = makeStore({ burst: { ...BURST_DEMO, mode: "off" } });
api.settings = async () => ({ burst: { ...BURST_DEMO, max_vms: 7, wait_s: 720 } }); // as changed elsewhere
api.patchSettings = async p => ({ burst: { ...store.st.burst, ...p.burst } });
const mode = new Node("select");
const { el } = dryRunPanel(store, () => mode.focus()), body = () => text(el.kids[1]);
let high = 0; // as a browser lays it out
Object.defineProperty(el.kids[1], "offsetHeight", { get: () => high });
const height = what => console.log(what + " height: " + (el.kids[1].style.minHeight || "its own"));
const say = async what => { await tick(5); console.log(what + ": " + (el.hidden ? "hidden" : body()) + " | " + reads.length + " open"); };
await say("off");
await store.burst({ mode: "dry_run" });
await say("turned on");
height("first");
console.log("window " + reads[0].a.join());
reads.shift().no(new ApiError(500, "internal", "internal error"));
await say("fails");
const retry = find(el, n => n.tag === "button" && text(n) === "Retry");
retry.focus();
fire(retry, "click");
await say("retry");
console.log("focus on the panel: " + (document.activeElement === el));
reads.shift().ok(ov(2));
await say("works");
height("read");
high = 321;
await store.sync({});
await say("another card saved");
await store.burst({ max_vms: 3 });
await store.burst({ max_vms: 4 });
await say("limits saved twice");
height("read again");
const [first, second] = reads.splice(0);
second.ok(ov(4));
first.ok(ov(3));
await say("answers in the wrong order");
await store.burst({ max_vms: 5 });
const old = new Date(Date.now() - 20 * 60e3).toISOString();
const stale = ov(0, { reason: "stale" });
stale.github = { configured: true, stale: true, last_success_at: old };
stale.burst.groups = [{ ...group, wanted: 0, reason: "stale", oldest_created_at: new Date(Date.parse(old) - 120e3).toISOString() }];
reads.shift().ok(stale);
await tick(5);
console.log("stale: " + ["Waited over 12 min, last known", "Not known", "Waiting jobs: As of ", "would start now is not known"].filter(x => !body().includes(x)).join() + "|");
await store.burst({ max_vms: 6 });
find(el, n => n.classList.contains("panel-head")).focus();
await store.burst({ mode: "off" });
reads.shift().ok(ov(5));
await say("turned off while it read");
console.log("focus on the mode: " + (document.activeElement === mode));
await store.burst({ mode: "dry_run" });
el.focus();
reads.shift().ok({ github: { stale: false } });
await say("off elsewhere");
console.log("focus on the mode: " + (document.activeElement === mode));
document.activeElement = null;
await store.burst({ mode: "off" });
console.log("focus left alone: " + (document.activeElement === null));
api.settings = async () => { throw new ApiError(500, "internal", "internal error"); };
await store.burst({ mode: "dry_run" });
reads.shift().ok(ov(2));
await say("only the settings fail");
`)
	table := func(n string) string {
		return "If cloud VMs were turned on, " + n + " would start now for jobs that have waited over 12 min. This is a dry run: nothing is started and nothing is spent. Repository and runner labels Waited over 12 min Would start Why acme/web linux 2 of 3 jobs 2 VMs One for each job that waited that long. Too little of the last 24 hours is recorded to show a cost. | 0 open"
	}
	want := strings.Join([]string{
		"off: hidden | 0 open",
		"turned on: Reading what would start… | 1 open",
		"first height: 200px",
		"window 1h",
		"fails: Couldn't load what would start.",
		"retry: Reading what would start… | 1 open",
		"focus on the panel: true",
		"works: " + table("2"),
		"read height: its own",
		"another card saved: " + table("2"),
		"limits saved twice: Reading what would start… | 2 open",
		"read again height: 321px",
		"answers in the wrong order: " + table("4"),
		"stale: |",
		"turned off while it read: hidden | 0 open",
		"focus on the mode: true",
		"off elsewhere: hidden | 0 open",
		"focus on the mode: true",
		"focus left alone: true",
		"only the settings fail: Couldn't load what would start.",
	}, "\n")
	// The error's tip has its own words between the sentence and Retry.
	got = regexp.MustCompile(`(?m)^((?:only the settings )?fails?: Couldn't load what would start\.).* Retry \| 0 open$`).ReplaceAllString(got, "$1")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Links into Settings: ?burst=dry_run goes to the panel, or to the card when
// there is no dry run. ?agent=1 goes to its card, and there again once the panel
// above it has its first answer, unless the reader went elsewhere.
func TestSettingsDryRunLinks(t *testing.T) {
	t.Parallel()
	got := runConnectJS(t, confirmDOM+`
globalThis.HTMLTableCellElement = class extends Node {};
const { view } = await import("./js/pages/settings.js");
const { BURST_DEMO } = await import("./js/mock_burst.js");
// "#id", "tag" and ":not([hidden])".
Node.prototype.querySelector = function (sel) {
  const s = sel.replace(":not([hidden])", ""), n = find(this, n => (s[0] === "#" ? n.attrs.id === s.slice(1) : n.tag === s));
  return n && !(s !== sel && n.hidden) ? n : null;
};
let log = [], answer;
Node.prototype.focus = function () { document.activeElement = this; };
Node.prototype.scrollIntoView = function () { log.push(this.attrs.id); };
api.overview = () => new Promise(r => { answer = r; });
api.burst = async () => null;
const st = await api.settings();
api.settings = async () => st; // the panel's own read, without the mock's delay
const open = async (query, mode) => {
  log = []; document.activeElement = null; window.scrollY = 700;
  view({ ...ctx, main: new Node("main"), query: new URLSearchParams(query) }, { ...st, burst: { ...BURST_DEMO, mode } });
  await waitFor(() => log.length, "initial scroll for " + query);
};
const done = async what => {
  answer?.({ github: { stale: false }, burst: { mode: "dry_run", wanted: 0, groups: [], day: null } });
  await tick(20);
  console.log(what + ": " + log.join() + " | " + document.activeElement?.attrs.id);
};
await open("burst=dry_run", "dry_run");
await done("to the panel");
await open("burst=dry_run", "off");
await done("no dry run");
await open("burst=1", "dry_run");
await done("to the card");
await open("agent=1", "dry_run");
await done("agent");
await open("agent=1", "dry_run");
window.scrollY = 300;
await done("agent, scrolled away");
await open("agent=1", "dry_run");
document.activeElement = document.body;
await done("agent, focus elsewhere");
`)
	want := strings.Join([]string{
		"to the panel: burst-dry-run | burst-dry-run",
		"no dry run: burst | burst-mode",
		"to the card: burst | burst-mode",
		"agent: connect-agent,connect-agent | ca-create",
		"agent, scrolled away: connect-agent | ca-create",
		"agent, focus elsewhere: connect-agent | undefined",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
