package web

import (
	"strings"
	"testing"
)

// #733: Live now has two sources. The agents report machines and runners; the
// job counts are GitHub's as of its last read. Six runners are busy on four of
// eight online machines (2+2+1+1) while that read still says nothing runs: the
// running card leads with the busy runners and says what GitHub showed.
const liveNowSources = `
const ago = s => new Date(Date.now() - s * 1000).toISOString();
const busyOn = [2, 2, 1, 1, 0, 0, 0, 0];
const lag = (edit = () => {}) => (o, d) => {
  d.machines = busyOn.map((busy, i) => ({ id: "build-" + (i + 1), display_name: "build-" + (i + 1), status: "online", host: { os: "linux" }, runners: { total: 3, online: 3, offline: 0, busy } }));
  Object.assign(o, { running: [], capability: [], waiting: null,
    machines: { total: 8, online: 8, busy: busyOn.filter(Boolean).length, offline: 0, draining: 0 },
    runners: { total: 22, online: 22, busy: busyOn.reduce((a, b) => a + b, 0), offline: 0, draining: 0, stopped: 0 },
    live_runners: { busy: 6, idle_machines: 4 },
    live: { total: 0, waiting: 0, queued: 0, pending: 0, oldest_created_at: null, running: 0, running_fleet: 0, running_own_no_agent: 0, unconfirmed: 0, probably_finished: 0 },
    github: { configured: true, watched_repos: 2, last_success_at: ago(200), queue: { interval_s: 60, read_at: ago(45) } } });
  edit(o, d);
  // As a server of today sends them; old: one without these two.
  if (!o.old) { o.live.running_serving ??= o.live.running_fleet; if (o.live_runners) o.live_runners.busy_draining ??= 0; }
};
const face = (main, id) => { let t = null; walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "tile:" + id) t = n; });
  const tip = new Set(); walk(t, n => { if (n.classList && n.classList.contains("infotip-pop")) walk(n, x => tip.add(x)); });
  const say = n => tip.has(n) ? "" : n.kids && n.kids.length ? n.kids.map(k => k ? say(k) : "").join(" ") : n.textContent || "";
  return say(t).replace(/\s+/g, " ").trim(); };
const page = async (name, edit) => { const main = await overview("backlog", lag(edit));
  console.log("== " + name + "\nnote: " + scopeText(main, "live-scope"));
  for (const id of ["Machines online", "Busy runners", "Waiting for a runner", "Running"]) console.log(face(main, id));
  console.log("panel: " + livePanel(main));
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "tile:Running") walk(n, a => { if (a.attrs && a.attrs.href) console.log("link: " + a.textContent.trim() + " " + a.attrs.href); }); });
  walk(main, n => { if (n.attrs && n.attrs["data-scope"] === "tile:Machines online" && n.textContent.includes("safe to turn off")) console.log("idle is explained"); }); };
`

func TestLiveNowTellsItsSourcesApart(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+liveNowSources+`
await page("lagged", o => { o.live.probably_finished = 1; });
await page("idle", o => { o.machines.busy = 0; o.runners.busy = 0; o.live_runners = { busy: 0, idle_machines: 8 }; });
await page("partial", o => { o.github.queue.runs_unread = 3; });
await page("earlier", o => { Object.assign(o.live, { total: 9, running: 5, running_fleet: 5, unconfirmed: 2, running_earlier_read: { jobs: 4, read_at: ago(400) } }); });
await page("queue late", o => { Object.assign(o.github.queue, { read_at: ago(250), failed: true, display_stale: true }); });
await page("never", o => { Object.assign(o.live, { total: 1, unconfirmed: 1 }); o.github = { configured: true, stale: true }; });
await page("agree", o => { Object.assign(o.live, { total: 6, running: 6, running_fleet: 6 }); });
await page("behind", o => { Object.assign(o.live, { total: 4, running: 4, running_fleet: 3, running_own_no_agent: 1 }); });
const github = (running, fleet, own = 0) => o => Object.assign(o.live, { total: running, running, running_fleet: fleet, running_own_no_agent: own });
await page("more elsewhere", github(3210, 0));
await page("fewer elsewhere", github(5, 0));
await page("agree, more elsewhere", github(8, 6));
await page("a runner drains", o => { o.runners.draining = 1; o.live_runners.busy_draining = 1; });
// #744: only the jobs on the machines whose runners are counted are compared.
await page("an idle runner drains", o => { o.runners.draining = 1; });
await page("drains outside the filter", o => { github(6, 6)(o); o.live.running_serving = 4; o.live_runners.busy_draining = 2; o.runner_scope = { scoped: true, groups: ["linux-build"], groups_status: "ok" }; });
await page("a job on an offline machine", o => { github(6, 6)(o); o.live.running_serving = 5; });
await page("one job, on another runner", o => { github(1, 1)(o); o.live.running_serving = 0; });
await page("only a draining runner", o => { o.machines.busy = 1; o.runners.busy = 1; o.runners.draining = 1; o.live_runners = { busy: 0, busy_draining: 1, idle_machines: 7 }; });
await page("draining runners, agree", o => { github(8, 8)(o); o.live.running_serving = 6; o.live_runners.busy_draining = 2; o.runners.draining = 2; });
await page("older server, drains", o => { o.old = true; github(5, 5)(o); o.runners.draining = 1; });
await page("project, queue late", (o, d) => { d.sel.repos = o.repos = ["acme/web"]; o.live_runners = { busy: 0, busy_maybe: 3, idle_machines: 4 }; Object.assign(o.github.queue, { read_at: ago(250), failed: true, display_stale: true }); });
await page("idle, partial", o => { o.machines.busy = 0; o.runners.busy = 0; o.live_runners = { busy: 0, idle_machines: 8 }; o.github.queue.runs_unread = 3; });
await page("project, one untied", (o, d) => { d.sel.repos = o.repos = ["acme/web"]; o.live_runners = { busy: 0, busy_maybe: 1, idle_machines: 4 }; });
await page("project, some untied", (o, d) => { d.sel.repos = o.repos = ["acme/web"]; o.live_runners = { busy: 2, busy_maybe: 3, idle_machines: 4 }; });
const project = (running, fleet, busy, maybe) => (o, d) => { d.sel.repos = o.repos = ["acme/web"]; github(running, fleet)(o); o.live_runners = { busy, busy_maybe: maybe, idle_machines: 4 }; };
await page("project, GitHub between", project(4, 4, 2, 3));
await page("project, GitHub ahead", project(6, 6, 2, 3));
await page("project, more elsewhere", project(9, 1, 0, 3));
await page("a machine drains", o => { o.machines.draining = 1; o.live_runners.busy_draining = 1; });
await page("project, none tied", (o, d) => { d.sel.repos = o.repos = ["acme/web"]; o.live_runners = { busy: 0, busy_maybe: 3, idle_machines: 4 }; });
await page("other project busy", (o, d) => { d.sel.repos = o.repos = ["acme/api"]; o.live_runners = { busy: 0, idle_machines: 4 }; });
await page("not sure idle", o => { o.live_runners.idle_machines = 3; });
await page("older server", o => { delete o.live_runners; });
await page("group", o => { o.runner_scope = { scoped: true, groups: ["linux-build"], groups_status: "ok" }; });
process.exit(0);`)
	pages := map[string]string{}
	for _, p := range strings.Split(got, "== ")[1:] {
		name, body, _ := strings.Cut(p, "\n")
		pages[name] = body
	}
	const split = "8 of 8 4 with busy runners 4 all idle"
	const six = "Jobs running 6 From busy runners GitHub showed 0 , 45s ago"
	for name, wants := range map[string][]string{
		"lagged": {"note: Machines and runners: live from agents\n", split, "6 of 22 16 idle", "link: 6 #/machines", "&status=running\n", "idle is explained", "Jobs waiting 0 GitHub read 45s ago", six + " 1 likely done",
			"No running or waiting jobs at the last GitHub read, 45s ago · 6 busy runners reported by agents"},
		"idle":                        {"8 of 8 0 with busy runners 8 all idle", "Jobs running 0 GitHub read 45s ago", "Nothing running or waiting."},
		"partial":                     {"Jobs waiting 0 GitHub read 45s ago 3 runs not read yet", six + " 3 runs not read yet", "last GitHub read, 45s ago · 3 runs not read yet · 6 busy"},
		"earlier":                     {"Jobs waiting 0 GitHub read 45s ago · 2 not confirmed", "Jobs running 6 From busy runners GitHub showed 5 , 45s ago All with agent 4 read earlier · 2 not confirmed", "GitHub showed 5 running"},
		"queue late":                  {split, "Jobs waiting 0 As of", "Jobs running 6 From busy runners GitHub showed 0 As of", "Nothing was running or waiting as of", " · 6 busy runners reported by agents"},
		"never":                       {split, "Jobs waiting – not available Not known:", "Jobs running – not available Not known:", "Running and waiting jobs are not known"},
		"agree":                       {"Jobs running 6 All with agent GitHub read 45s ago", "6 running · 0 waiting"},
		"behind":                      {"Jobs running More than GitHub showed 6 from busy runners GitHub showed 4 , 45s ago 3 with agent 1 without"},
		"more elsewhere":              {"Jobs running More than GitHub showed 6 from busy runners GitHub showed 3,210 , 45s ago All elsewhere", "GitHub showed 3,210 running"},
		"fewer elsewhere":             {"link: 6  from busy runners #/machines", "Jobs running More than GitHub showed 6 from busy runners GitHub showed 5 , 45s ago All elsewhere"},
		"agree, more elsewhere":       {"Jobs running 8 6 with agent 0 without 2 elsewhere GitHub read 45s ago"},
		"a runner drains":             {"Jobs running More than GitHub showed 6 from busy runners GitHub showed 0 , 45s ago"},
		"an idle runner drains":       {six},
		"drains outside the filter":   {"Jobs running More than GitHub showed 6 from busy runners fleet-wide GitHub showed 6 , 45s ago 2 of them on other runners All with agent"},
		"a job on an offline machine": {"Jobs running More than GitHub showed 6 from busy runners GitHub showed 6 , 45s ago 1 of them on another runner All with agent"},
		"one job, on another runner":  {"6 from busy runners GitHub showed 1 , 45s ago On another runner With agent"},
		"only a draining runner":      {"last GitHub read, 45s ago · 1 busy runner reported by agents"},
		"draining runners, agree":     {"Jobs running 8 All with agent GitHub read 45s ago"},
		"older server, drains":        {"Jobs running More than GitHub showed 6 from busy runners GitHub showed 5 , 45s ago"},
		"project, queue late":         {"Jobs running 0 As of", "3 busy runners may be on these"},
		"idle, partial":               {"Jobs running 0 GitHub read 45s ago 3 runs not read yet", "No running or waiting jobs at the last GitHub read, 45s ago · 3 runs not read yet"},
		"project, one untied":         {"Jobs running 0 1 busy runner may be on these GitHub read 45s ago", "45s ago · 1 busy runner may be on these"},
		"project, some untied":        {"Jobs running More than GitHub showed 2 from busy runners 3 more may be on these GitHub showed 0 , 45s ago", "· 2 busy runners reported by agents · 3 more may be on these"},
		"project, GitHub between":     {"Jobs running 4 5 busy runners may be on these All with agent GitHub read 45s ago", "Live jobs 4 running"},
		"project, GitHub ahead":       {"Jobs running 6 All with agent GitHub read 45s ago"},
		"project, more elsewhere":     {"Jobs running 9 3 busy runners may be on these 1 with agent 0 without 8 elsewhere GitHub read 45s ago"},
		"a machine drains":            {"Jobs running More than GitHub showed 6 from busy runners GitHub showed 0 , 45s ago"},
		"project, none tied":          {"Jobs running 0 3 busy runners may be on these GitHub read 45s ago"},
		"other project busy":          {"Jobs running 0 GitHub read 45s ago", "Nothing running or waiting."},
		"not sure idle":               {"4 with busy runners 3 all idle 1 not confirmed idle"},
		"older server":                {"8 of 8 4 with busy runners\n", "Jobs running 0 GitHub read 45s ago"},
		"group":                       {"6 From busy runners fleet-wide", "note: Machines and runners: in ", "live from agents\n", split},
	} {
		for _, want := range wants {
			if !strings.Contains(pages[name], want) {
				t.Errorf("%s lacks %q in\n%s", name, want, pages[name])
			}
		}
	}
	for _, name := range []string{"lagged", "partial", "idle, partial", "queue late", "never", "group"} {
		if strings.Contains(pages[name], "Nothing running or waiting.") {
			t.Errorf("%s says the fleet is idle:\n%s", name, pages[name])
		}
	}
	for _, name := range []string{"queue late", "never"} {
		if strings.Contains(pages[name], "GitHub read ") || strings.Contains(pages[name], "0 running") {
			t.Errorf("%s states an old or unknown count as current:\n%s", name, pages[name])
		}
	}
}
