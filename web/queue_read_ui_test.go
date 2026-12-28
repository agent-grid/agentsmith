package web

import (
	"regexp"
	"testing"
)

// #648: the Overview says how old the queue read is, marks the Waiting
// and Running cards alone when the server calls it outdated (display_stale, not stale, which is
// for what acts), and shows jobs held by their concurrency group apart.
func TestQueueReadOnTheOverview(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const say = main => console.log(["queue-read", "stale", "pending", "tile:Waiting for a runner"].map(k => k + ": " + scopeText(main, k)).join("\n"));
const ago = s => new Date(Date.now() - s * 1000).toISOString();
say(await overview("queuestale"));
console.log("running: " + scopeText(await overview("queuestale"), "tile:Running"));
for (const edit of [
  q => { q.failed = false; },
  q => { q.failed = false; q.pause_reason = "github_reserve"; q.paused_until = ago(-600); },
  q => { q.display_stale = false; },
]) console.log("why: " + scopeText(await overview("queuestale", o => edit(o.github.queue)), "stale"));
say(await overview("queuepending"));
// A wait is measured to the read, and pending jobs show beside no waiting ones.
console.log("read: " + scopeText(await overview("queuepending", o => { o.live.oldest_created_at = ago(340); o.github.queue.read_at = ago(40); }), "tile:Waiting for a runner").match(/Oldest \S+ \S+/)[0]);
// So is each row's in Live jobs (#594); from a server that does not say when it read the job, to now.
for (const read of [{ confirmed_at: ago(40) }, {}])
  console.log("row: " + scopeText(await overview("queuepending", o => { o.running = [{ ...o.running[0], id: 9001, status: "queued", unconfirmed: false, last_known: false, started_at: null, created_at: ago(345), confirmed_at: undefined, ...read }]; }), "job:9001").match(/\d+m \d\ds/)[0]);
// A row an earlier read brought says when that was, and only such a row (#765), also one
// the server counts nowhere as read earlier: a pending one.
const reads = o => {
  const job = (id, read, status = "requested") => ({ ...o.running[0], id, status, unconfirmed: false, last_known: false, started_at: null, created_at: ago(400), confirmed_at: read });
  o.github.queue.read_at = ago(40); o.running = [job(9002, o.github.queue.read_at), job(9003, ago(100)), job(9004, ago(100), "pending")];
};
const mixed = await overview("queuepending", reads);
for (const id of [9002, 9003, 9004]) console.log("mixed: " + / at (\d+ \w+, )?\d\d:\d\d/.test(scopeText(mixed, "job:" + id)));
// While the whole sync is outdated the panel says so, and no row does (#773).
const outdated = await overview("queuepending", o => { reads(o); o.github.stale = true; });
console.log("outdated: " + / at (\d+ \w+, )?\d\d:\d\d/.test(scopeText(outdated, "job:9003")) + " " + /\d+m \d\ds/.test(scopeText(outdated, "job:9003")));
const { queueCell } = await import("./js/ui.js");
const wait = c => queueCell({ status: "requested", created_at: ago(400), confirmed_at: c });
console.log("cell: " + wait(ago(100)).textContent + " | " + wait(ago(100)).attrs.title.replace(/\d+/g, "N") + " | " + wait(undefined).attrs.title);
// A job an approval let go after days waits since then (#686).
console.log("let go: " + queueCell({ status: "queued", created_at: ago(500000), released_at: ago(400), confirmed_at: ago(100) }).textContent);
console.log("only: " + scopeText(await overview("queuepending", o => { o.live.waiting = o.live.queued = 0; o.live.oldest_created_at = null; o.waiting.groups = []; }), "pending"));
// The full sync's own mark comes first; a server without the queue read says nothing of it.
console.log("sync: " + scopeText(await overview("queuestale", o => { o.github.stale = true; }), "tile:Waiting for a runner").includes("queue read"));
say(await overview("backlog"));
// Runs the read did not get to, and a wait it did not see: the job may have
// started, so it is counted without a wait and without a warning (#633).
for (const edit of [() => {}, q => { q.runs_unread = 1; }, q => { q.list_capped = true; }, q => { q.runs_unread = 0; q.list_capped = true; }])
  console.log("unread: " + scopeText(await overview("queueunread", o => edit(o.github.queue)), "unread"));
console.log("never: " + scopeText(await overview("queueunread", o => Object.assign(o.github.queue, { display_stale: true, never_synced: true })), "stale"));
// The queue read fails and a full sync has just succeeded (#662): the marks
// name it, and nothing else on the cards says why some lists are old.
const failing = await overview("queueunread", o => { Object.assign(o.github.queue, { read_at: ago(5), failed: true, last_error: "acme/web: HTTP 502", display_stale: true, list_capped: true, runs_unread: 0 }); });
console.log("failing: " + scopeText(failing, "stale") + "; unread: " + scopeText(failing, "unread"));
const unseen = o => { o.live.longest_wait_s = null; for (const x of [...o.waiting.groups, ...o.capability]) x.longest_wait_s = null; };
for (const edit of [() => {}, unseen]) {
  const main = await overview("queueunread", edit);
  let rows = 0; walk(main, n => { if (n.attrs && /waiting-plain/.test(n.attrs["data-scope"] || "")) rows++; });
  console.log("waits: " + rows + " warnings, " + /Oldest|long wait|far too long/.test(scopeText(main, "tile:Waiting for a runner")));
}
// The full sync is held back for the queue read, which goes on: outdated, but
// the open jobs are as of that read, and the reason is not a lack of requests.
const held = await overview("queuepending", o => Object.assign(o.github, { source: "app_token", stale: true, slowed_by: "github_reserve", last_success_at: ago(17 * 60), next_sync_at: ago(-290) }));
console.log("held: " + scopeText(held, "tile:Waiting for a runner").match(/As of.*?min\./)[0]);
let head = ""; walk(held, n => { if (n.classList && n.classList.contains("sync")) head = squash(n); });
console.log(head);
process.exit(0);`)
	const as = `As of (?:\d+ \w+, )?\d\d:\d\d \S+, 4m ago; `
	const never = `As of [^\n|]*; no full sync has succeeded yet with this GitHub connection\.`
	twice := func(why string) string { return as + why + ` \| ` + as + why + ` \| ` + as + why } // on both cards and the Live jobs panel
	want := regexp.MustCompile(`^queue-read: queue read 4m ago
stale: ` + twice(`the last queue read failed\.`) + `
pending: 
tile:Waiting for a runner: .*218 ` + as + `the last queue read failed\. Oldest [^\n]*
running: .*` + as + `the last queue read failed\.[^\n]*
why: ` + twice(`the queue read is late\.`) + `
why: ` + twice(`queue reads paused until (?:\d+ \w+, )?\d\d:\d\d \S+: few GitHub requests are left\.`) + `
why: 
queue-read: queue read \d\ds ago
stale: 
pending: 12 waiting their turn
tile:Waiting for a runner: .*206 Oldest [^\n]* 12 waiting their turn GitHub read \d\ds ago
read: Oldest 5m 0\ds
row: 5m 0\ds
row: 5m 4\ds
mixed: false
mixed: true
mixed: true
outdated: false true
cell: (?:5m 0\ds|4m 5\ds) \| Waited when GitHub was last read for this job, [^\n|]* \| Waiting so far
let go: (?:5m 0\ds|4m 5\ds)
only: 12 waiting their turn
sync: false
queue-read: 
stale: 
pending: 
tile:Waiting for a runner: .*218 Oldest [^\n]*
unread: 3 runs not read yet \| 3 runs not read yet
unread: 1 run not read yet \| 1 run not read yet
unread: 3\+ runs not read yet \| 3\+ runs not read yet
unread: not all runs read yet \| not all runs read yet
never: ` + never + ` \| ` + never + ` \| ` + never + `
failing: As of [^\n|]*; the last queue read failed\. \| As of [^\n|]*; the last queue read failed\. \| As of [^\n|]*; the last queue read failed\.; unread: 
waits: [1-9]\d* warnings, true
waits: 0 warnings, false
held: As of (?:\d+ \w+, )?\d\d:\d\d \S+, \d\ds ago; sync slowed to save GitHub requests: next in 5 min\.
GitHub synced 17m ago: outdated queue read \d\ds ago Sync slowed to save GitHub requests: next in 5 min .*Slowed The GitHub App's requests are shared: the queue read comes first[^\n]*$`)
	if !want.MatchString(got) {
		t.Fatalf("got\n%s", got)
	}
}
