package web

import "testing"

// Drive the card's actual buttons and control when requests and polls finish.
const syncCardJS = `
const { default: assert } = await import("node:assert/strict");
const settle = () => new Promise(resolve => setImmediate(resolve));
const all = n => [n, ...n.kids.flatMap(all)];
const text = () => card.textContent.replace(/\s+/g, " ").trim();
const buttons = () => all(card).filter(n => n.tag === "button");
const button = label => buttons().find(n => n.textContent.trim() === label);
const click = label => button(label).listeners.click[0]();
const healthy = { configured: true, last_success_at: new Date().toISOString() };
const paused = { configured: true, pause_reason: "github_reserve", rate_remaining: 70,
  next_retry_at: new Date(2026, 0, 2, 2, 7).toISOString() };
let posts = 0, lists = 0;
api.retryGitHubSync = async () => { posts++; };
api.githubRepos = async () => { lists++; return { items: [] }; };
`

func TestGitHubSyncAccountHint(t *testing.T) {
	for _, state := range []string{"connect", "not_configured"} {
		runCardWithAPI(t, state, syncCardJS, `
assert.match(text(), /dedicated GitHub account.*share its hourly request limit/);
if (st.github_app.state === "not_configured") {
  // Said once, before authorization. The steps that follow do not repeat it.
  click("Connect GitHub");
  assert.match(text(), /Create app on GitHub/);
  assert.doesNotMatch(text(), /dedicated GitHub account/);
}`)
	}
}

func TestGitHubSyncDiscoveryAndRetry(t *testing.T) {
	runCardWithAPI(t, "connected", syncCardJS+`
st.watched_repos = [];
let initial, finish, poll, save, reads = 0;
store.watch = (name, want) => new Promise(resolve => {
  assert.ok(want);
  save = () => { st.watched_repos = [name]; resolve(); };
});
const cached = { full_name: "acme/web" };
api.githubRepos = async () => ++lists === 1 ? { items: [cached], error: "rate_limited" }
  : new Promise(resolve => { finish = resolve; });
api.githubSync = async () => {
  if (++reads === 1) return new Promise(resolve => { initial = resolve; });
  if (!posts) return paused;
  return reads === 3 ? { ...paused, retry_pending: true } : healthy;
};
globalThis.setTimeout = fn => { poll = fn; };
`, `
await settle();
initial(healthy); // The pre-discovery read arrives late.
await settle();
assert.match(text(), /GitHub sync paused until 02:07 .*70 requests left this hour.*share its limit/);
assert.doesNotMatch(text(), /Not syncing|retry later/i);
assert.equal(buttons().filter(b => /Retry/.test(b.textContent)).length, 1);
const box = () => all(card).find(n => n.value === "acme/web");
const cachedBox = box();
assert.ok(cachedBox);
const retry = button("Retry sync");
click("Retry sync");
retry.listeners.click[0](); // A repeated event cannot queue another poll.
await settle();
assert.equal(posts, 1);
assert.equal(lists, 1);
assert.ok(button("Retrying…").disabled);
poll();
await settle();
assert.equal(lists, 2);
assert.equal(box(), cachedBox);
assert.ok(!box().disabled);
box().checked = true;
const saving = box().listeners.change[0]();
await settle();
finish({ items: [cached, { full_name: "acme/docs" }] });
await settle();
assert.equal(reads, 5); // Check again after rediscovery.
assert.match(text(), /Synced .*acme\/docs/);
assert.doesNotMatch(text(), /cached repositories|Retry|paused/);
assert.equal(box(), cachedBox);
save();
await saving;
assert.ok(box().checked);
assert.match(text(), /1 of 2 watched/);
`)
}

func TestGitHubSyncTokenRetry(t *testing.T) {
	runCardWithAPI(t, "token", syncCardJS+`
let status = { ...paused, pause_reason: "budget" };
api.githubSync = async () => status;
api.retryGitHubSync = async () => {
  if (++posts === 1) throw Object.assign(new Error("Wait a minute."), { status: 429 });
};
`, `
await settle();
assert.match(text(), /Agent Smith used its own hourly GitHub request budget/);
assert.doesNotMatch(text(), /dedicated GitHub account/);
click("Retry sync");
await settle();
assert.match(text(), /paused until 02:07.*Wait a minute/);
status = { ...paused, pause_reason: "github_retry" };
click("Retry sync");
await settle();
assert.match(text(), /GitHub asked Agent Smith to wait/);
assert.doesNotMatch(text(), /Wait a minute|own hourly/);
status = { ...healthy, last_error: "failed" };
click("Retry sync");
await settle();
assert.match(text(), /Not syncing since/);
status = healthy;
click("Retry sync");
await settle();
assert.match(text(), /Synced/);
assert.doesNotMatch(text(), /Retry/);
assert.equal(posts, 4);
assert.equal(lists, 0);
`)
}

func TestGitHubSyncListingOnlyRetry(t *testing.T) {
	runCardWithAPI(t, "connected", syncCardJS+`
api.githubSync = async () => healthy;
api.githubRepos = async () => {
  if (++lists === 1) return { error: "no_installations", install_url: "https://github.com/apps/example/installations/new" };
  return lists === 2 ? { error: "forbidden" } : { items: [{ full_name: "acme/docs" }] };
};
`, `
await settle();
assert.match(text(), /Install on your repos/);
click("Retry");
await settle();
assert.match(text(), /GitHub refused the listing/);
click("Retry");
await settle();
assert.match(text(), /acme\/docs/);
assert.equal(lists, 3);
assert.equal(posts, 0);
`)
}

func TestGitHubSyncReadFailure(t *testing.T) {
	runCardWithAPI(t, "connected", syncCardJS+`
let offline = true;
api.githubSync = async () => {
  if (!posts) return paused;
  if (offline) throw new Error("offline");
  return healthy;
};
api.githubRepos = async () => {
  if (++lists === 1) return { error: "rate_limited", items: [{ full_name: "acme/web" }] };
  throw new Error("offline");
};
`, `
await settle();
click("Retry sync");
await settle();
assert.match(text(), /Could not check GitHub sync/);
offline = false;
click("Check status");
await settle();
assert.equal(posts, 1);
assert.equal(lists, 2);
assert.match(text(), /Synced .*acme\/web.*Couldn't load repositories/);
assert.ok(button("Retry"));
`)
}

func TestGitHubSyncPendingOnOpen(t *testing.T) {
	runCardWithAPI(t, "token", syncCardJS+`
let poll, reads = 0;
api.githubSync = async () => { reads++; return { ...paused, retry_pending: true }; };
globalThis.setTimeout = fn => { poll = fn; };
`, `
await settle();
assert.ok(button("Retrying…").disabled);
const sync = all(card).find(n => n.attrs["data-scope"] === "gh-sync");
Object.defineProperty(sync, "isConnected", { value: false });
poll();
await settle();
assert.equal(reads, 1);
assert.equal(posts, 0);
`)
}

func TestGitHubSyncResumesWhileOpen(t *testing.T) {
	runCardWithAPI(t, "connected", syncCardJS+`
let check, delay, status = { ...paused, next_retry_at: new Date(Date.now() + 5000).toISOString() };
api.githubSync = async () => status;
api.githubRepos = async () => ++lists === 1 ? { items: [], error: "rate_limited" } : { items: [{ full_name: "acme/web" }] };
globalThis.setTimeout = (fn, ms) => { check = fn; delay = ms; };
`, `
await settle();
assert.match(text(), /GitHub sync paused until/);
assert.ok(delay > 0 && delay <= 6000);
status = healthy;
check();
await settle();
assert.equal(posts, 0);
assert.equal(lists, 2);
assert.match(text(), /Synced .*acme\/web/);
assert.doesNotMatch(text(), /paused|Retry sync/);
`)
}

func TestGitHubSyncRetryFailed(t *testing.T) {
	runCardWithAPI(t, "token", syncCardJS+`
let status = paused;
api.githubSync = async () => status;
api.retryGitHubSync = async () => {
  if (++posts === 1) throw Object.assign(new Error("bad gateway"), { status: 502 });
};
`, `
await settle();
click("Retry sync");
await settle();
// The pause stays explained and the server's wording is not shown.
assert.match(text(), /paused until 02:07.*70 requests left.*Could not retry GitHub sync\./);
assert.doesNotMatch(text(), /bad gateway/);
assert.ok(!button("Retry sync").disabled);
status = healthy;
click("Retry sync");
await settle();
assert.equal(posts, 2);
assert.match(text(), /Synced/);
assert.doesNotMatch(text(), /Could not retry|Retry sync/);
`)
}
