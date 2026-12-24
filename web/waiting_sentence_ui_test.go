package web

import (
	"strings"
	"testing"
)

// #602: the Busy runners card's words. The fixture is the state it was
// reported from: three label sets, the largest not the oldest, and 9 idle
// runners that all lack chromium.
const sentencePage = `
const { handle } = await import("./js/mock.js");
const txt = n => n.textContent.replace(/\s+/g, " ").trim();
async function busyCard(mode, filter = "", tweak = () => {}) {
  const main = new Node("main");
  const ctx = { main, query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
  const d = await ov.load(ctx);
  d.ov = await handle("GET", "/api/ui/overview?window=24h&" + filter, null, mode);
  d.machines = null; d.details = [];
  tweak(d.ov);
  ov.view(ctx, d);
  let tile = null;
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "tile:Busy runners") tile = n; });
  const pick = f => { const out = []; walk(tile, n => { if (f(n)) out.push(txt(n)); }); return out; };
  return { say: pick(n => n.classList && n.classList.contains("stat-say")).join(""), more: pick(n => n.attrs && n.attrs["data-scope"] === "runners-more").join(""),
    details: pick(n => n.classList && n.classList.contains("stat-note")), scope: d.ov.runner_scope };
}
`

func TestBusyRunnersCardLabelSets(t *testing.T) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+sentencePage+`
for (const filter of ["", "runner_groups=acme:31"]) {
  const c = await busyCard("labelsets", filter);
  console.log([c.say, c.more, ...c.details].join("\n"));
}
process.exit(0);`)
	const rest = "54 of the jobs ask for general-ci and chromium; 21 more are in 2 other label sets. The oldest job has waited 1h 45m: far too long. " +
		"It asks for chromium, macOS and pr-storybook, and the 3 runners with those labels are all busy, on mac-1, which is overloaded."
	want := strings.Join([]string{
		"75 jobs are waiting for a runner. 9 runners are idle, but none of them has the chromium label.",
		rest,
		"acme/web's 7 waiting need macOS · chromium · pr-storybook: 3 match, all busy, on mac-1, which is overloaded (+2 other groups)",
		"9 idle runners can't take them: 9 are Linux X64",
		"75 jobs are waiting for a runner. 9 runners in this filter are idle, but none of them has the chromium label.",
		rest,
		"acme/web's 7 waiting need macOS · chromium · pr-storybook: 3 runners in this filter match, all busy, on mac-1, which is overloaded (+2 other groups)",
		"9 idle runners in this filter can't take them: 9 are Linux X64",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The label is named only when the data shows that every idle runner lacks it
// and every waiting job asks for it; the largest set is named with its count,
// and never joined with another.
func TestRunnersSentenceLabelSets(t *testing.T) {
	got := runJS(t, `const w = await import("./js/waiting.js");
const now = Date.parse("2026-01-02T12:00:00Z");
const lacks = (runners, ...missing) => ({ reason: "missing_labels", runners, missing });
const g = (min, labels, jobs, idle, more = {}) => ({ repo: "acme/web", labels: ["self-hosted", ...labels], jobs, cause: "busy", hosted: false, eligible: 2, eligible_busy: 2, possible: 0,
  oldest_created_at: new Date(now - min * 60e3).toISOString(), matching: [{ machine: "build-1", runners: 2, busy: 2, pressure: [] }], idle, ...more });
const say = (name, groups, idle = 9, more = {}) => {
  const s = w.runnersSentence({ jobs: 0, idle_runners: idle, idle_can_take: 0, idle_possible: 0, groups, ...more }, { idle, busy: 2, waiting: true, now });
  console.log(name + ": " + [s.text, s.more].filter(Boolean).join(" / "));
};
say("one set", [g(5, ["general-ci", "chromium"], 75, [lacks(9, "chromium")])]);
say("one set, two repos", [g(5, ["chromium"], 2, [lacks(9, "chromium")]), g(4, ["chromium"], 1, [lacks(9, "chromium")], { repo: "acme/api" })]);
say("one idle runner", [g(5, ["gpu"], 1, [lacks(1, "gpu")])], 1);
say("different labels lacking", [g(5, ["gpu", "big"], 2, [lacks(5, "gpu"), lacks(4, "big")])]);
say("two labels lacking", [g(5, ["gpu", "big"], 2, [lacks(5, "gpu", "big"), lacks(4, "Big", "GPU")])]);
say("not every reason is a label", [g(5, ["gpu"], 2, [lacks(8, "gpu"), { reason: "other_repo", runners: 1 }])]);
say("not every job asks for it", [g(5, ["gpu"], 2, [lacks(9, "gpu")]), g(4, ["big"], 1, [lacks(9, "big")])]);
say("not every idle runner is explained", [g(5, ["gpu"], 2, [lacks(8, "gpu")])]);
say("no runner has it", [g(5, ["gpu"], 2, [lacks(9, "gpu")], { cause: "no_match", eligible: 0, matching: [] })]);
const on = (pressure, ...machines) => ({ cause: "saturated", matching: machines.map((machine, i) => ({ machine, runners: 1, busy: 1, pressure: i ? [] : pressure, disk_pct: 94, load_pct: 327 })) });
say("overloaded", [g(5, ["gpu"], 2, [], on(["load_high"], "mac-1"))], 0);
say("disk, swap and load", [g(5, ["gpu"], 2, [], on(["disk_full", "memory_swap", "load_high"], "mac-1"))], 0);
say("three machines, one overloaded", [g(5, ["gpu"], 2, [], on(["load_high"], "mac-1", "mac-2", "mac-3"))], 0);
// Five sentences at most: what the jobs ask for goes first, then why the
// oldest waits; the jobs of other kinds stay.
const bare = { repo: "acme/web", labels: [], jobs: 1, cause: "labels_unknown", oldest_created_at: new Date(now - 60e3).toISOString() };
const hosted = { repo: "acme/web", labels: ["ubuntu-latest"], jobs: 2, hosted: true, cause: "hosted", oldest_created_at: new Date(now - 40 * 60e3).toISOString() };
const other = { ...g(5, ["windows"], 3, []), eligible: 0, matching: [], cause: "no_match" };
say("one more kind", [g(12, ["gpu"], 2, [lacks(9, "gpu")]), bare]);
say("every kind", [g(12, ["gpu"], 2, [lacks(9, "gpu")]), bare, hosted, other], 9, { scoped: true });
say("no labelled job", [bare, { ...bare, repo: "acme/api", oldest_created_at: hosted.oldest_created_at }, hosted, other], 9, { scoped: true });`)
	want := strings.Join([]string{
		"one set: 75 jobs are waiting for a runner. 9 runners are idle, but none of them has the chromium label. / The jobs ask for general-ci and chromium. The 2 runners with those labels are both busy, on build-1.",
		"one set, two repos: 3 jobs are waiting for a runner. 9 runners are idle, but none of them has the chromium label. / The jobs ask for chromium. The 2 runners that can take the oldest job are both busy, on build-1.",
		"one idle runner: 1 job is waiting for a runner. 1 runner is idle, but it does not have the gpu label. / The job asks for gpu. The 2 runners with that label are both busy, on build-1.",
		"different labels lacking: 2 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / The jobs ask for gpu and big. The 2 runners with those labels are both busy, on build-1.",
		"two labels lacking: 2 jobs are waiting for a runner. 9 runners are idle, but none of them has the gpu or big label. / The jobs ask for gpu and big. The 2 runners with those labels are both busy, on build-1.",
		"not every reason is a label: 2 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / The jobs ask for gpu. The 2 runners that can take them are both busy, on build-1.",
		"not every job asks for it: 3 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / 2 of the jobs ask for gpu; 1 more is in 1 other label set. The oldest job asks for gpu, and the 2 runners with that label are both busy, on build-1.",
		"not every idle runner is explained: 2 jobs are waiting for a runner. 9 runners are idle, but none of them can take these jobs. / The jobs ask for gpu. The 2 runners with that label are both busy, on build-1.",
		"no runner has it: 2 jobs are waiting for a runner. 9 runners are idle, but none of them has the gpu label, and no busy runner can take these jobs either. / The jobs ask for gpu.",
		"overloaded: 2 jobs are waiting for a runner. The one runner that can take them is busy, on mac-1, which is overloaded.",
		"disk, swap and load: 2 jobs are waiting for a runner. The one runner that can take them is busy, on mac-1, which is 94% disk-full, swapping and overloaded.",
		"three machines, one overloaded: 2 jobs are waiting for a runner. The 3 runners that can take them are all busy, on mac-1, mac-2 and 1 more; some of these machines are short of disk or memory, or overloaded.",
		"one more kind: 2 jobs are waiting for a runner. 9 runners are idle, but none of them has the gpu label. / The oldest job has waited 12m 00s: a long wait. The 2 runners that can take them are both busy, on build-1. 1 other job names no labels, so what it asks for is not known.",
		"every kind: 2 jobs are waiting for a runner. 9 runners in this filter are idle, but none of them has the gpu label. / The oldest of these jobs has waited 12m 00s: a long wait. 1 other job names no labels, so what it asks for is not known. 2 other jobs ask for GitHub-hosted runners, and the oldest of those has waited 40m 00s: far too long; 3 other jobs are waiting, and none of these online runners can take them.",
		"no labelled job: 4 jobs are waiting for a runner. 2 name no labels, so what they ask for is not known: they may ask for a runner group. / The oldest of those has waited 40m 00s: far too long. 2 ask for GitHub-hosted runners. The oldest of those has waited 40m 00s: far too long; 3 other jobs are waiting, and none of the online runners in this filter can take them.",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Every mock state, without and with each runner filter it offers: whole
// sentences, five at most, each with one full stop, the filter named once and
// nothing called "selected".
func TestBusyRunnersCardSentences(t *testing.T) {
	got := runJS(t, mockPrelude+`
const w = await import("./js/waiting.js");
const { staleSync, staleRunnersSentence } = await import("./js/stale.js");
const { WAITING_MODES } = await import("./js/mock_waiting.js");
let cards = 0, scoped = 0, long = 0;
const bad = [];
for (const mode of ["", "healthy", "slowed", "windows", ...WAITING_MODES]) {
  const inv = await handle("GET", "/api/ui/runner-labels", null, mode);
  const filters = ["", ...(inv.group_options || []).map(g => "runner_groups=" + g.key), ...(inv.options || []).map(o => "runner_labels=" + encodeURIComponent(o.label || o))];
  const pages = await Promise.all(filters.map(f => handle("GET", "/api/ui/overview?window=1h&" + f, null, mode)));
  for (const [i, f] of filters.entries()) {
    for (const idle of [true, false]) {
      const o = structuredClone(pages[i]);
      if (!o.waiting) continue;
      if (!idle) { o.runners.busy = o.runners.online; Object.assign(o.waiting, { idle_runners: 0, idle_can_take: 0, idle_possible: 0, idle_cant_take: 0 }); }
      const st = staleSync(o.github), free = o.runners.online - o.runners.busy;
      const c = st ? staleRunnersSentence(st, o.waiting, { idle: free, waiting: o.live.waiting })
        : w.runnersSentence(o.waiting, { idle: free, busy: o.runners.busy, waiting: o.live.waiting > 0 });
      const details = [w.tileWords(o.waiting), w.tileIdleWords(o.waiting)].filter(Boolean), inFilter = !!o.waiting.scoped;
      const text = [c.text, c.more].filter(Boolean).join(" "), at = mode + " " + f + ": ";
      cards++; if (inFilter) scoped++; if (c.more) long++;
      const n = text.split(/\.(?= |$)/).length - 1;
      if (/\.\.|\.\s*\./.test(text)) bad.push(at + "two full stops: " + text);
      if (!text.endsWith(".")) bad.push(at + "no full stop: " + text);
      if (n > 5) bad.push(at + n + " sentences: " + text);
      if (c.text.split(/\.(?= |$)/).length > 3) bad.push(at + "a long headline: " + c.text);
      if ([text, ...details].some(s => /selected|selection|undefined|null|NaN/.test(s))) bad.push(at + "words: " + text + details.join());
      if (inFilter ? text.split("in this filter").length !== 2 : /filter/.test(text)) bad.push(at + "the filter: " + text);
    }
  }
}
console.log(bad.join("\n") || "ok", cards > 60 && scoped > 40 && long > 20 ? "enough" : [cards, scoped, long].join());
process.exit(0);`)
	if got != "ok enough" {
		t.Fatal(got)
	}
}

// Nothing on the Overview calls runners "selected" or a machine "the machine
// with …", in any mock state, without and with each runner filter: the rows
// above the card, their Why lines and tips, the panel and the chart's notes.
func TestOverviewNeverSaysSelectedRunner(t *testing.T) {
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+`
const { handle } = await import("./js/mock.js");
const { WAITING_MODES } = await import("./js/mock_waiting.js");
const w = await import("./js/waiting.js");
const words = /selected (online |org )?runner|(outside|of) the selection|[Tt]he machines? (with|that can)|undefined|\bNaN\b|\.\.(?!\.)|\.,/;
let pages = 0, rows = 0, filtered = 0;
const bad = new Set();
const check = (at, t) => { const m = words.exec(t); if (m) bad.add(at + "…" + t.slice(Math.max(0, m.index - 80), m.index + 80) + "…"); };
const ctx = { main: null, query: new URLSearchParams("window=24h"), reload() {}, repaint() {} };
ctx.main = new Node("main");
const loaded = await ov.load(ctx);
for (const mode of ["", "healthy", "slowed", "windows", ...WAITING_MODES]) {
  const inv = await handle("GET", "/api/ui/runner-labels", null, mode);
  const filters = ["", ...(inv.group_options || []).map(g => "runner_groups=" + g.key), ...(inv.options || []).map(o => "runner_labels=" + encodeURIComponent(o))];
  const got = await Promise.all(filters.map(f => handle("GET", "/api/ui/overview?window=24h&" + f, null, mode)));
  for (const [i, f] of filters.entries()) {
    const at = mode + " " + f + ": ", o = got[i];
    ctx.main = new Node("main");
    ov.view(ctx, { ...loaded, ov: o, machines: null, details: [] });
    pages++;
    check(at, ctx.main.textContent);
    walk(ctx.main, n => {
      for (const v of Object.values(n.attrs || {})) if (typeof v === "string") check(at, v);
      if (n.attrs && n.attrs["data-scope"] === "waiting-plain") { rows++; if (o.waiting.scoped) filtered++; }
    });
    // The rows stop at three groups: the words of all of them.
    for (const g of (o.waiting && o.waiting.groups) || []) {
      const sel = !!o.waiting.scoped, s = w.plainWhy(g, sel);
      for (const t of [s, w.causeText(g, sel), ...w.whyLines(g, sel)]) check(at, t);
      if (!/[^.]\.$/.test(s) || (!sel && /this filter/.test(s)) || s.split("in this filter").length > 2) bad.add(at + s);
    }
  }
}
console.log([...bad].join("\n") || "ok", pages > 60 && rows > 60 && filtered > 40 ? "enough" : [pages, rows, filtered].join());
process.exit(0);`)
	if got != "ok enough" {
		t.Fatal(got)
	}
}
