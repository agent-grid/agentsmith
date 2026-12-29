package web

import (
	"regexp"
	"strings"
	"testing"
)

// The Live now cards (SPEC.md §7, #621): Machines online, Busy runners, and by
// their ids Waiting for a runner (Jobs waiting) and Running (Jobs running). show() prints a card: its number and tone,
// what stands under it, then the rows of its info button. twice() returns what
// a card says two times, its info button included.
const liveCards = `
const text = n => n.textContent.replace(/\s+/g, " ").replace(/ ([,.])/g, "$1").trim();
const has = (n, c) => n.classList && n.classList.contains(c);
const shades = (n, ...l) => l.filter(c => has(n, c)).map(c => " [" + c + "]").join("");
const IDS = ["Machines online", "Busy runners", "Waiting for a runner", "Running"];
function read(main, id) {
  const c = { face: [], rows: [], names: [], figures: [], bad: [] };
  let tile = null;
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "tile:" + id) tile = n; });
  const tips = new Set();
  walk(tile, k => { if (has(k, "infotip-pop")) walk(k, x => tips.add(x)); });
  walk(tile, k => {
    if (["fold", "stat-say", "stat-meter"].some(x => has(k, x))) c.bad.push(k.attrs.class);
    if (has(k, "stat-fact")) { const [dt, dd] = k.kids.filter(Boolean); c.rows.push(text(dt) + " = " + text(dd)); c.names.push(text(dt)); return; }
    if (tips.has(k)) return;
    if (has(k, "stat-value")) c.face.push(text(k) + shades(k, "ok", "warn", "fail"));
    if (has(k, "stat-fig")) { const [v, l] = k.kids.filter(Boolean); c.figures.push(text(v) + " " + text(l)); c.names.push(text(l)); c.face.push(text(v) + " " + text(l) + shades(k, "high", "muted")); }
    if (has(k, "infotip-btn") && has(k, "text")) { c.figures.push(text(k)); c.names.push(text(k).replace(/^\d+ /, "")); 
      let links = []; walk(tile, x => { if (has(x, "infotip") && x.kids.includes(k)) walk(x, a => { if (a.tag === "a") links.push(text(a) + " " + a.attrs.href); }); });
      c.face.push("(" + text(k) + ": " + links.join(", ") + ")"); }
    else if (has(k, "stat-line") && !k.kids.some(x => has(x, "infotip"))) { let tone = ""; walk(k, x => { if (has(x, "stat-wait")) tone = shades(x, "warn", "fail"); }); c.figures.push(text(k)); c.face.push(text(k) + tone); }
    if (has(k, "stat-stale")) c.face.push("AS OF");
  });
  return c;
}
const show = c => c.face.join(" | ") + (c.rows.length ? " … " + c.rows.join(" / ") : "") + (c.bad.length ? " BAD " + c.bad : "");
// A name twice, a figure's words again in a row, or a row's value that is a
// whole figure of the card.
function twice(c) {
  const low = c.names.map(n => n.toLowerCase()), out = low.filter((n, i) => low.indexOf(n) !== i);
  const face = c.figures.map(f => f.toLowerCase().replace(/^(long wait|far too long): /, ""));
  out.push(...face.filter((f, i) => face.indexOf(f) !== i));
  for (const r of c.rows) for (const f of face) if (r.toLowerCase().includes(f) || (f.startsWith("oldest ") && r.includes(f.slice(7)))) out.push(f + " in " + r);
  return [...new Set(out)];
}
`

func TestLiveCards(t *testing.T) {
	t.Parallel()
	got := runJS(t, cardHarness+liveCards+`
const ago = min => new Date(Date.now() - min * 60e3).toISOString();
const group = (labels, jobs, min, more) => ({ repo: "acme/web", labels, jobs, oldest_created_at: ago(min), matching: [], idle: [], cause: "x", ...more });
const mac = ["self-hosted", "macOS"], gpu = ["self-hosted", "gpu"];
async function live(name, edit, ...ids) {
  const main = new Node("main"), ctx = { main, query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
  const d = await ov.load(ctx);
  d.machines = [];
  // The waits below are made as of now, so now is what they are measured to.
  delete d.ov.github.queue;
  delete d.ov.live_runners; // live_now_sources_ui_test.go has it
  Object.assign(d.ov, { machines: { total: 28, online: 28, busy: 9, offline: 0, draining: 0 }, runners: { total: 65, online: 50, busy: 32, offline: 15, draining: 0, stopped: 0, reserved: 0 },
    waiting: null, running: [], live: { total: 0, waiting: 0, queued: 0, running: 0, running_fleet: 0, running_own_no_agent: 0, unconfirmed: 0, probably_finished: 0 } });
  // jobs(min, groups): the waiting jobs and their picture.
  edit(d.ov, (min, groups, more = {}) => { const n = groups.reduce((a, g) => a + g.jobs, 0);
    Object.assign(d.ov.live, { total: n, waiting: n, queued: n, oldest_created_at: ago(min) }); d.ov.waiting = { jobs: n, groups, idle_runners: 18, ...more }; }, d);
  ov.view(ctx, d);
  for (const id of ids) console.log(name + ", " + id + ": " + show(read(main, id)));
}
const [M, B, W, R] = IDS;
await live("all fine", () => {}, ...IDS);
await live("down", (o, _, d) => { o.machines = { total: 28, online: 25, busy: 9, offline: 2, draining: 1 };
  const m = (id, status, more) => ({ id, display_name: id, status, runners: { total: 1, online: 0, offline: 0, busy: 0 }, host: {}, ...more });
  d.machines = [m("build-1", "offline"), m("build-2", "offline"), m("build-3", "online"), m("build-4", "draining", { drain: { state: "draining" } })]; }, M);
// Undrained on the machine itself: named as offline when it is, never as draining.
await live("undrained locally", (o, _, d) => { o.machines = { total: 5, online: 2, busy: 0, offline: 2, draining: 1 };
  const m = (id, status, state) => ({ id, display_name: id, status, runners: { total: 1, online: 0, offline: 0, busy: 0 }, host: {}, ...(state ? { drain: { state } } : {}) });
  d.machines = [m("build-1", "offline"), m("build-2", "offline", "overridden"), m("build-3", "online", "overridden"), m("build-4", "offline", "drained"), m("build-5", "online")]; }, M);
await live("not known which", o => { o.machines = { total: 3, online: 2, busy: 0, offline: 1, draining: 0 }; }, M);
await live("no machine", o => { o.machines = { total: 0, online: 0, busy: 0, offline: 0, draining: 0 }; o.runners = { total: 0, online: 0, busy: 0, offline: 0 }; }, M, B);
await live("none online", o => { o.runners = { total: 4, online: 0, busy: 0, offline: 4 }; }, B);
await live("machine stopped", o => { o.runners = { total: 3, online: 0, busy: 0, offline: 0, draining: 0, machine_stopped: 3 }; }, B);
await live("kept back", o => { Object.assign(o.runners, { stopped: 2, draining: 1, reserved: 3 }); o.waiting = { jobs: 0, groups: [], reserved_labels: ["acme-release"] }; }, B);
await live("no runner fits one", (o, jobs) => jobs(23.8, [group(gpu, 1, 23.8), group(mac, 1, 3, { eligible: 2, eligible_busy: 2 })], { idle_cant_take_labels: 18 }), B, W);
await live("busy runners fit", (o, jobs) => jobs(5, [group(mac, 2, 5, { eligible: 1, eligible_busy: 1 })]), B, W);
await live("hosted", (o, jobs) => jobs(1, [group(["ubuntu-latest"], 3, 1, { hosted: true })]), B, W);
await live("fit unknown", (o, jobs) => jobs(45, [group([], 1, 45), group(gpu, 2, 4, { possible: 2, possible_busy: 1 }), group(mac, 3, 6, { no_agent_unknown: [{ scope: "acme", reason: "list_not_read" }] })], { idle_possible: 1 }), B, W);
await live("not matched yet", (o, jobs) => { jobs(2, [group(mac, 1, 2, { eligible: 1, eligible_busy: 1 })]); o.live.waiting = 3; }, B);
await live("no picture", o => { Object.assign(o.live, { total: 2, waiting: 2, queued: 2, oldest_created_at: ago(2) }); }, B);
await live("filter", (o, jobs) => jobs(5, [group(gpu, 2, 5, { eligible_outside: 1 }), group(mac, 1, 2, { outside: { eligible_no_agent: 0, possible: 0, list_unknown: false } })], { scoped: true }), B, W);
const scoped = more => (o, jobs) => jobs(5, [group(gpu, 1, 5, more)], { scoped: true }), none = { eligible_no_agent: 0, possible: 0, list_unknown: false };
await live("filter, no-agent outside", scoped({ outside: { ...none, eligible_no_agent: 1 } }), B, W);
await live("filter, maybe outside", scoped({ outside: { ...none, possible: 2 } }), B, W);
await live("filter, lists unknown", scoped({ outside: { ...none, list_unknown: true } }), B, W);
await live("filter, truly none", scoped({ outside: none }), B, W);
await live("filter, older server", scoped({}), B, W);
await live("free", (o, jobs) => jobs(1, [group(mac, 1, 1, { eligible: 2, eligible_busy: 1, matching: [{ machine: "mac-1", runners: 2, busy: 1, pressure: ["disk_full", "load_high"], disk_pct: 96 }] })], { idle_can_take: 1, idle_cant_take_scope: 17 }), B, W);
await live("without agent", (o, jobs) => jobs(2, [group(gpu, 1, 2, { eligible_no_agent: 1 }), group(mac, 1, 2, { eligible: 1, eligible_busy: 1, eligible_no_agent: 1, eligible_busy_no_agent: 1 })]), B, W);
await live("six kinds", (o, jobs) => jobs(9, [1, 2, 3, 4, 5, 6].map(i => group(["l" + i], i, i + 3, { eligible: 1, eligible_busy: 1 }))), W);
await live("read earlier", (o, jobs) => { jobs(2, [group(gpu, 1, 2)]); Object.assign(o.live, { waiting_earlier_read: { jobs: 1, read_at: "2026-01-02T03:04:00Z" }, running: 2, running_fleet: 1, running_own_no_agent: 1, running_earlier_read: { jobs: 2, read_at: "2026-01-02T03:04:00Z" } }); }, W, R);
await live("in three places", o => Object.assign(o.live, { running: 17, running_fleet: 6, running_own_no_agent: 10, probably_finished: 36 }), R);
await live("one place", o => Object.assign(o.live, { running: 16, running_fleet: 16, probably_finished: 2 }), R);
await live("one job", o => Object.assign(o.live, { running: 1, running_own_no_agent: 1 }), R);
await live("elsewhere", o => Object.assign(o.live, { running: 4 }), R);
await live("all done", o => Object.assign(o.live, { probably_finished: 3 }), R);
await live("old sync", (o, jobs) => { jobs(30, [group(gpu, 2, 30)]); Object.assign(o.live, { running: 3, running_fleet: 1, running_own_no_agent: 2 }); Object.assign(o.github, { stale: true, last_success_at: ago(18) }); }, B, W, R);
await live("never synced", (o, jobs) => { jobs(30, [group(gpu, 2, 30)]); Object.assign(o.github, { stale: true, last_success_at: null }); }, B, W, R);
process.exit(0);`)
	got = regexp.MustCompile(`m \d\ds`).ReplaceAllString(got, "m")
	got = regexp.MustCompile(`GitHub read \d\ds ago`).ReplaceAllString(got, "GitHub read Ns ago")
	want := strings.TrimSpace(liveCardsWant)
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

const liveCardsWant = `
all fine, Machines online: 28 of 28 [ok] | 9 with busy runners
all fine, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner
all fine, Waiting for a runner: 0 | GitHub read Ns ago
all fine, Running: 0 | GitHub read Ns ago
down, Machines online: 25 of 28 | 9 with busy runners | (2 offline: build-1 #/machines/build-1, build-2 #/machines/build-2) | (1 draining: build-4 #/machines/build-4)
undrained locally, Machines online: 2 of 5 | 0 with busy runners | (2 offline: build-1 #/machines/build-1, build-2 #/machines/build-2) | (1 draining: build-4 #/machines/build-4)
not known which, Machines online: 2 of 3 | 0 with busy runners | (1 offline: All machines #/machines)
no machine, Machines online: 0 of 0
no machine, Busy runners: 0 of 0 | 0 idle | 0 offline | 0 jobs no runner
none online, Busy runners: 0 of 0 | 0 idle | 4 offline [high] | 0 jobs no runner
machine stopped, Busy runners: 0 of 0 | 0 idle | 0 offline | 3 held on purpose [muted] | 0 jobs no runner … Machine stopped on purpose = 3
kept back, Busy runners: 32 of 50 | 18 idle | 15 offline | 3 held on purpose [muted] | 0 jobs no runner … Stopped on purpose = 2 / Draining = 1 / Only for release jobs acme-release = 3
no runner fits one, Busy runners: 32 of 50 | 18 idle | 15 offline | 1 job no runner [high] … Idle, other labels = 18
no runner fits one, Waiting for a runner: 2 [warn] | Oldest long wait: 23m [warn] | GitHub read Ns ago … gpu = 1 job · oldest · no runner fits / macOS = 1 job · 3m · 2 fit, both busy
busy runners fit, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner
busy runners fit, Waiting for a runner: 2 | Oldest 5m | GitHub read Ns ago … macOS = 1 fits, busy
hosted, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner
hosted, Waiting for a runner: 3 | Oldest 1m | GitHub read Ns ago … ubuntu-latest = GitHub-hosted
fit unknown, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner … Idle, may fit = 1 / Jobs, fit unknown = 6
fit unknown, Waiting for a runner: 6 [fail] | Oldest far too long: 45m [fail] | GitHub read Ns ago … No labels = 1 job · oldest · fit unknown / gpu = 2 jobs · 4m · 1 free may fit / macOS = 3 jobs · 6m · no known runner fits
not matched yet, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner … Jobs, fit unknown = 2
no picture, Busy runners: 32 of 50 | 18 idle | 15 offline | – not available jobs no runner … Jobs, fit unknown = 2
filter, Busy runners: 32 of 50 | 18 idle | 15 offline | 1 job no runner [high]
filter, Waiting for a runner: 3 | Oldest 5m | GitHub read Ns ago … gpu = 2 jobs · oldest · fits outside this filter / macOS = 1 job · 2m · no runner fits
filter, no-agent outside, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner
filter, no-agent outside, Waiting for a runner: 1 | Oldest 5m | GitHub read Ns ago … gpu = fits outside this filter
filter, maybe outside, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner … Jobs, fit unknown = 1
filter, maybe outside, Waiting for a runner: 1 | Oldest 5m | GitHub read Ns ago … gpu = may fit outside this filter
filter, lists unknown, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner … Jobs, fit unknown = 1
filter, lists unknown, Waiting for a runner: 1 | Oldest 5m | GitHub read Ns ago … gpu = no known runner fits
filter, truly none, Busy runners: 32 of 50 | 18 idle | 15 offline | 1 job no runner [high]
filter, truly none, Waiting for a runner: 1 | Oldest 5m | GitHub read Ns ago … gpu = no runner fits
filter, older server, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner … Jobs, fit unknown = 1
filter, older server, Waiting for a runner: 1 | Oldest 5m | GitHub read Ns ago … gpu = fit unknown
free, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner … Idle, fits a waiting job = 1 / Idle, other repo = 17 / mac-1 = disk 96% · overloaded
free, Waiting for a runner: 1 | Oldest 1m | GitHub read Ns ago … macOS = 1 free
without agent, Busy runners: 32 of 50 | 18 idle | 15 offline | 0 jobs no runner
without agent, Waiting for a runner: 2 | Oldest 2m | GitHub read Ns ago … gpu = 1 job · oldest · free at last read / macOS = 1 job · oldest · 2 fit, both busy
six kinds, Waiting for a runner: 21 | Oldest 9m | GitHub read Ns ago … l1 = 1 job · 4m · 1 fits, busy / l2 = 2 jobs · 5m · 1 fits, busy / l3 = 3 jobs · 6m · 1 fits, busy / l4 = 4 jobs · 7m · 1 fits, busy / +2 more = 11 jobs
read earlier, Waiting for a runner: 1 | Oldest 2m | GitHub read Ns ago · 1 read earlier … gpu = no runner fits / Read earlier = 1 last read 1 Jan, 19:04 PT
read earlier, Running: 2 | 1 with agent | 1 without | GitHub read Ns ago · 2 read earlier … Read earlier = 2 last read 1 Jan, 19:04 PT
in three places, Running: 17 | 6 with agent | 10 without | 1 elsewhere | 36 likely done [muted] | GitHub read Ns ago
one place, Running: 16 | All with agent | 2 likely done [muted] | GitHub read Ns ago
one job, Running: 1 | Without agent | GitHub read Ns ago
elsewhere, Running: 4 | All elsewhere | GitHub read Ns ago
all done, Running: 0 | 3 likely done [muted] | GitHub read Ns ago
old sync, Busy runners: 32 of 50 | 18 idle | 15 offline | 2 jobs had no runner [high]
old sync, Waiting for a runner: 2 [warn] | AS OF | Oldest long wait: 12m [warn] … gpu = no runner fits
old sync, Running: 3 | AS OF | 1 with agent | 2 without
never synced, Busy runners: 32 of 50 | 18 idle | 15 offline | – not available jobs had no runner
never synced, Waiting for a runner: – not available | AS OF
never synced, Running: – not available | AS OF
`

// In every mock state, with and without each runner filter: no card says a
// figure or a name twice, none has a toggle or a sentence, and "no runner"
// counts only jobs that no online runner is known or thought to fit.
func TestLiveCardsSayAFactOnce(t *testing.T) {
	for _, scenario := range []string{"1", "slowed", "windows"} {
		t.Run("scenario "+scenario, func(t *testing.T) {
			got := runJS(t, `globalThis.GH_STATE = "connected";`+strings.Replace(cardHarness, `const ov = await import`, mockScenario(scenario)+`const ov = await import`, 1)+liveCards+`
const { handle } = await import("./js/mock.js");
const { WAITING_MODES } = await import("./js/mock_waiting.js");
const bad = new Set(["probe " + twice({ names: ["offline"], figures: ["9 offline", "Oldest 5m 00s"], rows: ["Now = 9 offline", "x = 5m 00s"] }).length]);
let pages = 0;
const { liveTiles } = await import("./js/livecards.js");
for (const mode of modes(WAITING_MODES)) {
  const inv = await handle("GET", "/api/ui/runner-labels", null, mode);
  const filters = ["", ...(inv.group_options || []).map(g => "runner_groups=" + g.key), ...(inv.options || []).map(o => "runner_labels=" + encodeURIComponent(o.label || o))];
  const got = await Promise.all(filters.map(f => handle("GET", "/api/ui/overview?window=24h&" + f, null, mode)));
  for (const [i, f] of filters.entries()) for (const stale of [false, true]) {
    const o = structuredClone(got[i]);
    if (stale) Object.assign(o.github, { stale: true, last_success_at: new Date(Date.now() - 9e5).toISOString() });
    const main = new Node("main");
    main.append(...liveTiles(o, ov.liveState(o), {}));
    pages++;
    const at = mode + " " + f + (stale ? " old" : "") + ": ";
    for (const id of IDS) {
      const c = read(main, id), said = show(c);
      for (const x of twice(c)) bad.add(at + id + " says twice " + x);
      if (c.bad.length || /undefined|null|NaN|\bis\b|\bare\b|\bwas\b|\bcan't\b/.test(said)) bad.add(at + id + ": " + said);
    }
    const none = +(/(\d+) jobs? (had )?no runner/.exec(show(read(main, "Busy runners"))) || [])[1];
    const fits = g => g.hosted || !(g.labels || []).length || g.eligible || g.eligible_no_agent || g.possible || g.eligible_outside || (g.no_agent_unknown || []).length || (g.no_agent_stale && g.no_agent_as_of);
    // The same jobs without the filter: what fits there is not "no runner" here.
    const fleet = (got[0].waiting && got[0].waiting.groups) || [];
    const most = ((o.waiting && o.waiting.groups) || []).filter((g, k) => !fits(g) && !(o.waiting.scoped && fits(fleet[k]))).reduce((a, g) => a + g.jobs, 0);
    if (!(none <= most)) bad.add(at + none + " jobs no runner of " + most);
  }
}
console.log([...bad].join("\n"), modes([]).length === 1 || pages > 100 ? "enough" : pages);
process.exit(0);`)
			if got != "probe 2 enough" {
				t.Fatal(got)
			}
		})
	}
}
