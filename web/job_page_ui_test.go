package web

import (
	"strings"
	"testing"
)

// jobPage: page(id) is the words of #/jobs/<id> in the mock, at a fixed time.
var jobPage = cardHarness + `
Node.prototype.setAttributeNS = Node.prototype.setAttribute;
const now = Date.parse("2026-12-22T22:42:00Z"); // 14:42 PT
Date.now = () => now;
const { handle } = await import("./js/mock.js");
const jobPg = await import("./js/pages/job.js");
const squash = n => n.textContent.replace(/\s+/g, " ").replace(/ ([,.])/g, "$1").trim();
const all = (root, pred) => { const out = []; walk(root, n => { if (pred(n)) out.push(n); }); return out; };
const has = c => n => n.classList && n.classList.contains(c);
const hrefs = root => all(root, n => n.tag === "a").map(n => n.attrs.href);
function show(j) {
  const main = new Node("main");
  jobPg.view({ main, params: {}, query: new URLSearchParams(), page_refresh: false }, j);
  return main;
}
const words = main => {
  const out = [all(main, has("mhead-row")).map(n => n.kids.filter(k => !has("job-copy")(k)).map(squash).join(" | ") + (all(n, has("job-copy")).length ? " | Re-run copy" : ""))[0]];
  for (const n of all(main, has("statusline"))) out.push("! " + squash(n));
  for (const s of all(main, n => n.tag === "section")) {
    out.push("# " + squash(s.kids[0]));
    for (const dl of all(s, n => n.tag === "dl")) for (let i = 0; i < dl.kids.length; i += 2) out.push(squash(dl.kids[i]) + ": " + squash(dl.kids[i + 1]));
    for (const p of all(s, n => n.tag === "p" || n.tag === "summary")) out.push("> " + squash(p));
  }
  return out.join("\n");
};
const page = async id => show(await handle("GET", "/api/ui/jobs/" + id, null, "1"));
`

// Every state of the page, by the mock's jobs 1 to 17: what it must say, and
// what it must not. A missing time is never 0, and no job without a runner has one.
func TestJobPageStates(t *testing.T) {
	t.Parallel()
	got := runJS(t, jobPage+`
for (let id = 1; id <= 17; id++) console.log("== " + id + "\n" + words(await page(id)));
process.exit(0);`)
	states := strings.Split(got, "== ")
	if len(states) != 18 {
		t.Fatalf("%d states:\n%s", len(states)-1, got)
	}
	wait := []string{"Started: Not started yet", "No runner yet"}
	for id, c := range map[int]struct{ want, not []string }{
		1: {[]string{"unit (linux) | Passed | Open on GitHub", "Started by: dependabot[bot], by a pull request\n", "Commit: a1b2c3d", "Where: box-1", "Name: box-1-a1b2", "Labels asked for: self-hosted, Linux, X64",
			"> Why here?", "Queued: 14:22 PT, 20m ago", "Started: 14:24 PT, 18m ago", "Finished: 14:30 PT, 12m ago", "Queue time: 2m 00s", "Duration: 6m 00s",
			"# What it used", "CPU: 2.4 cores on average, 7.8 in the busiest 10 seconds", "Memory: 3.1 GiB on average, 6.2 GiB in the highest reading", "> Memory includes file cache, also what earlier jobs on this runner left, so the job may have needed much less."}, []string{"attempt", "!", "Swap", "at least", "at most", "at its peak"}},
		2:  {[]string{"| Failed |", "alice, by a push", "Where: GitHub-hosted", "Name: GitHub Actions 12", "Duration: 6m 00s"}, []string{"What it used"}},
		3:  {append(wait, "| Queued |", "by a pull request from a fork", "it waits for one with its labels. See where it can run", "Queue time: Waiting 6m 00s"), []string{"Finished", "Duration", "Name:", "Why here"}},
		4:  {append(wait, "| Awaiting approval |", "alice, by a manual start", "it waits for an approval or another rule on GitHub.", "Queue time: Waiting 1h 30m"), []string{"Finished", "Duration", "its labels"}},
		5:  {[]string{"| Running |", "Started by: The schedule (GitHub names alice for it)", "Where: box-1", "Duration: Running 5m 00s", "Queue time: 1m 00s"}, []string{"Finished", "alice, by"}},
		6:  {[]string{"| Cancelled |", "Where: No runner took it.", "Started: Never started", "Finished: 14:23 PT, 19m ago", "Queue time: 11m 00s"}, []string{"Duration", "Name:", "Why here"}},
		7:  {[]string{"| Passed | Open on GitHub | Re-run copy", "attempt 2", "First started by: alice", "Started: 14:02 PT", "Finished: 14:06 PT", "Duration: 4m 00s", "Copied: 14:32 PT", "did not run again"}, []string{"Queued", "Queue time"}},
		8:  {[]string{"| Running? |", "! Not confirmed GitHub has not confirmed this job since 12:12 PT. It may have finished since.", "Duration: Running? · as of 12:12 PT"}, []string{"Finished", "Running 3h"}},
		9:  {[]string{"| Probably finished |", "Duration: Runner went idle 14:38 PT, waiting for GitHub to confirm"}, []string{"!", "Finished", "Running 28m"}},
		10: {[]string{"| Waiting? |", "! Last known As of 14:02 PT, 40m ago; GitHub sync paused until 15:02 PT. It may have started or finished since.", "It had no runner when GitHub last confirmed it.", "Started: Not started when last confirmed", "Queue time: Had waited 2m 00s"}, []string{"Waiting 42m", "yet"}},
		11: {[]string{"| Timed out |", "First started by: alice, by a pull request", "attempt 2", "> Who started the re-run is not known here.", "Where: staging-runner-1", "Duration: 7m 00s"}, []string{"\nStarted by", "Name:"}},
		12: {[]string{"Started by: Not known (merge_group)", "Where: Unknown runner", "Name: – not available", "Duration: Running 2m 00s"}, []string{"undefined"}},
		13: {[]string{"Started: Never started", "Queue time: – not available"}, []string{"Duration", "0s"}},
		14: {[]string{"! Not confirmed GitHub has never confirmed this job; GitHub is not connected. It may have started or finished since.", "Where: Not known\n", "Started: Not known\n", "Queue time: Waiting? · never confirmed"}, []string{"Waiting 3h", "yet", "last confirmed"}},
		15: {[]string{"No runner yet. The job names no labels, so what it asks for is not known: maybe a runner group.", "Labels asked for: – not available", "Queue time: Waiting 6m 00s"}, []string{"with its labels", "See where"}},
		16: {[]string{"| Skipped |", "Where: No runner: the job was skipped.", "Created: 14:36 PT", "Started: Never started"}, []string{"Queue", "Duration", "Name:", "Why here"}},
		17: {[]string{"| Passed |", "Where: No runner: GitHub lists a check made by an app here.", "Created: 14:36 PT", "Finished: 14:37 PT"}, []string{"Started:", "Never", "Queue", "Duration", "took"}},
	} {
		s := states[id]
		for _, w := range c.want {
			if !strings.Contains(s, w) {
				t.Errorf("%d lacks %q", id, w)
			}
		}
		for _, n := range append(c.not, "null", "NaN") {
			if strings.Contains(s, n) {
				t.Errorf("%d says %q", id, n)
			}
		}
	}
	if t.Failed() {
		t.Log(got)
	}
}

// What GitHub sends is text: no markup, no link but to GitHub, and only for
// the page's own link.
func TestJobPageHostileText(t *testing.T) {
	t.Parallel()
	got := runJS(t, jobPage+`
const x = "<img src=x onerror=alert(1)>";
const j = await handle("GET", "/api/ui/jobs/1", null, "1");
const main = show({ ...j, name: x, started_by: x, event: x, branch: x, workflow: x, runner_name: x, runner_group: x, labels: [x], html_url: "javascript:alert(1)", machine_id: "a/b" });
console.log(all(main, n => n.tag === "img").length, words(main).split(x).length - 1, hrefs(main).join(" "));
const used = squash(show({ ...j, usage: { ...j.usage, mem_peak_sampled: false, swap_peak: 2 ** 30, swap_peak_sampled: true } }));
console.log(/on average, 6.2 GiB at its peak/.test(used), /Swap 1.0 GiB in the highest reading/.test(used));
for (const [id, want] of [[1, "waited_busy box-1"], [2, "hosted undefined"], [11, "unknown undefined"]]) {
  const p = await handle("GET", "/api/ui/jobs/" + id + "/placement", null, "1");
  if (p.reason + " " + p.machine !== want) console.log("placement", id, p.reason, p.machine);
}
const real = hrefs(await page(1)).filter(h => h.startsWith("https:"));
console.log(real.join(" "));
for (const id of ["99", "abc", "1.5x"]) await handle("GET", "/api/ui/jobs/" + id, null, "1").then(() => console.log("found"), e => console.log(e.status));
process.exit(0);`)
	want := "0 8 #/jobs #/machines/a%2Fb\ntrue true\nhttps://github.com/acme/web/actions/runs/11873500001/job/1\n404\n404\n404"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Every job table leads to the page, by the name and by a click on the row, and
// has a link to GitHub beside the name. A click with a modifier key, on a
// control or that ends a text selection does nothing more.
func TestJobListsLeadToTheJob(t *testing.T) {
	t.Parallel()
	got := runJS(t, jobPage+`
const ui = await import("./js/ui.js"), jobs = await import("./js/pages/jobs.js"), machine = await import("./js/pages/machine.js");
const rows = main => all(main, n => n.tag === "tr" && /^job:/.test(n.attrs["data-scope"] || ""));
const lead = (what, main) => {
  const rs = rows(main), ok = rs.every(r => {
    const id = r.attrs["data-scope"].slice(4), name = all(r, has("job-name"))[0], gh = all(r, has("job-gh"))[0];
    location.hash = "";
    r.listeners.click[0]({ target: { closest: () => null } });
    return name.attrs.href === "#/jobs/" + id && location.hash === "#/jobs/" + id && gh.attrs.href.startsWith("https://github.com/") && gh.attrs["aria-label"].endsWith(" on GitHub");
  });
  console.log(what, rs.length > 0, ok);
};
const ctx = q => ({ main: new Node("main"), params: {}, query: new URLSearchParams(q), reload() {}, repaint() {}, setQuery() {} });
let c = ctx("window=24h");
jobs.view(c, await jobs.load(c));
lead("jobs", c.main);
c = ctx("window=24h");
ov.view(c, await ov.load(c));
lead("overview", c.main);
c = { ...ctx("window=24h"), params: { id: "m-c41d8e09" } };
machine.view(c, await machine.load(c));
lead("machine", c.main);

const tr = rows(ui.jobsTable([{ id: 7, name: "lint", repo: "acme/web", html_url: "javascript:alert(1)" }]))[0];
const copy = { ...await handle("GET", "/api/ui/jobs/6", null, "1"), copied: true, queue_s: null };
console.log("copy of one never started", /Never started.*copied it from an earlier attempt/.test(squash(show(copy))), /It ran|Queue/.test(squash(show(copy))));
console.log("bad url", hrefs(tr).join(" "), all(tr, has("job-gh")).length);
const click = (what, e, selected) => {
  location.hash = "#/jobs?status=queued";
  globalThis.getSelection = () => ({ isCollapsed: !selected });
  tr.listeners.click[0]({ target: { closest: () => null }, ...e });
  console.log(what, location.hash);
};
click("plain", {});
for (const k of ["metaKey", "ctrlKey", "shiftKey", "altKey"]) click(k, { [k]: true });
click("selected", {}, true);
for (const tag of ["a", "button", "details", ".infotip"]) click(tag, { target: { closest: s => s.split(",").includes(tag) ? {} : null } });
process.exit(0);`)
	want := []string{"jobs true true", "overview true true", "machine true true", "copy of one never started true false", "bad url #/jobs/7 0", "plain #/jobs/7"}
	for _, k := range []string{"metaKey", "ctrlKey", "shiftKey", "altKey", "selected", "a", "button", "details", ".infotip"} {
		want = append(want, k+" #/jobs?status=queued")
	}
	if got != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
}

// A refresh that finds the page's subject gone says so; any other failure, or
// one while the user is busy, keeps what the page shows.
func TestRefreshOfARemovedItem(t *testing.T) {
	t.Parallel()
	runFilterJS(t, `
const { ApiError } = await import("./js/api.js");
const fail = async (status, paused) => {
  hold = () => Promise.reject(new ApiError(status, "x", "x"));
  pageCtx.paused = paused;
  await pageCtx.reload({ quiet: true });
  return $("#main").textContent;
};
globalThis.hold = null;
assert.match(await fail(500, false), /Refresh failed/);
assert.match(await fail(404, true), /Refresh failed/);
assert.equal(data(), "all all all");
const gone = await fail(404, false);
assert.match(gone, /Page not found/);
assert.doesNotMatch(gone, /Refresh failed/);
assert.equal(data(), undefined);
hold = null;
await pageCtx.reload({ quiet: true });
assert.equal(data(), "all all all");`)
}

// A job that an approval let go days after it was created says until when it
// was held, and waits from then (#686).
func TestJobPageHeldUntil(t *testing.T) {
	t.Parallel()
	got := runJS(t, jobPage+`
const j = await handle("GET", "/api/ui/jobs/3", null, "1");
console.log("before: " + words(show(j)).includes("Held until"));
console.log(words(show({ ...j, created_at: "2026-12-17T22:42:00Z", released_at: "2026-12-22T22:36:00Z", confirmed_at: "2026-12-22T22:41:00Z" })));
process.exit(0);`)
	for _, want := range []string{"before: false", "Held until: 14:36 PT, 6m ago", "Queue time: Waiting 5m 00s"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
}
