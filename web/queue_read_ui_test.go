package web

import (
	"regexp"
	"testing"
)

// #648: the Overview says how old the queue read is, marks the Waiting card
// alone when the server calls it outdated (display_stale, not stale, which is
// for what acts), and shows jobs held by their concurrency group apart.
func TestQueueReadOnTheOverview(t *testing.T) {
	t.Parallel()
	got := runJS(t, `globalThis.GH_STATE = "connected";`+cardHarness+staleHarness+`
const say = main => console.log(["queue-read", "stale", "pending", "tile:Waiting for a runner"].map(k => k + ": " + scopeText(main, k)).join("\n"));
const ago = s => new Date(Date.now() - s * 1000).toISOString();
say(await overview("queuestale"));
for (const edit of [
  q => { q.failed = false; },
  q => { q.failed = false; q.pause_reason = "github_reserve"; q.paused_until = ago(-600); },
  q => { q.display_stale = false; },
]) console.log("why: " + scopeText(await overview("queuestale", o => edit(o.github.queue)), "stale"));
say(await overview("queuepending"));
// A wait is measured to the read, and pending jobs show beside no waiting ones.
console.log("read: " + scopeText(await overview("queuepending", o => { o.live.oldest_created_at = ago(340); o.github.queue.read_at = ago(40); }), "tile:Waiting for a runner").match(/Oldest \S+ \S+/)[0]);
console.log("only: " + scopeText(await overview("queuepending", o => { o.live.waiting = o.live.queued = 0; o.live.oldest_created_at = null; o.waiting.groups = []; }), "pending"));
// The full sync's own mark comes first; a server without the queue read says nothing of it.
console.log("sync: " + scopeText(await overview("queuestale", o => { o.github.stale = true; }), "tile:Waiting for a runner").includes("queue read"));
say(await overview("backlog"));
// The full sync is held back for the queue read, which goes on: outdated, but
// the open jobs are as of that read, and the reason is not a lack of requests.
const held = await overview("queuepending", o => Object.assign(o.github, { source: "app_token", stale: true, slowed_by: "github_reserve", last_success_at: ago(17 * 60), next_sync_at: ago(-290) }));
console.log("held: " + scopeText(held, "tile:Waiting for a runner").match(/As of.*?min\./)[0]);
let head = ""; walk(held, n => { if (n.classList && n.classList.contains("sync")) head = squash(n); });
console.log(head);
process.exit(0);`)
	const as = `As of (?:\d+ \w+, )?\d\d:\d\d \S+, 4m ago; `
	want := regexp.MustCompile(`^queue-read: queue read 4m ago
stale: ` + as + `the last queue read failed\.
pending: 
tile:Waiting for a runner: .*218 ` + as + `the last queue read failed\. Oldest [^\n]*
why: ` + as + `the queue read is late\.
why: ` + as + `queue reads paused until (?:\d+ \w+, )?\d\d:\d\d \S+: few GitHub requests are left\.
why: 
queue-read: queue read \d\ds ago
stale: 
pending: 12 waiting their turn
tile:Waiting for a runner: .*206 Oldest [^\n]* 12 waiting their turn
read: Oldest 5m 0\ds
only: 12 waiting their turn
sync: false
queue-read: 
stale: 
pending: 
tile:Waiting for a runner: .*218 Oldest [^\n]*
held: As of (?:\d+ \w+, )?\d\d:\d\d \S+, \d\ds ago; sync slowed to save GitHub requests: next in 5 min\.
GitHub synced 17m ago: outdated queue read \d\ds ago Sync slowed to save GitHub requests: next in 5 min .*Slowed The GitHub App's requests are shared: the queue read comes first[^\n]*$`)
	if !want.MatchString(got) {
		t.Fatalf("got\n%s", got)
	}
}
