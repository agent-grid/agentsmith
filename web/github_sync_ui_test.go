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
	t.Parallel()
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
	t.Parallel()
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
assert.match(text(), /GitHub sync paused until 02:07 PT .*70 requests left this hour.*shared with every other tool/);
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
	t.Parallel()
	runCardWithAPI(t, "token", syncCardJS+`
let status = { ...paused, pause_reason: "budget" };
api.githubSync = async () => status;
api.retryGitHubSync = async full => {
  assert.equal(full, true, "Retry sync asks for the full sync");
  if (++posts === 1) throw Object.assign(new Error("Wait a minute."), { status: 429 });
};
`, `
await settle();
assert.match(text(), /AgentSmith used its own hourly GitHub request budget/);
assert.doesNotMatch(text(), /dedicated GitHub account/);
click("Retry sync");
await settle();
assert.match(text(), /paused until 02:07 PT.*Wait a minute/);
status = { ...paused, pause_reason: "github_retry" };
click("Retry sync");
await settle();
assert.match(text(), /GitHub asked AgentSmith to wait/);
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	runCardWithAPI(t, "connected", syncCardJS+`
let status = { ...paused, next_retry_at: new Date(Date.now() + 5000).toISOString() };
// Every scheduled recheck that was not cleared: two at once would both fire.
const timers = new Map();
let ids = 0;
api.githubSync = async () => status;
let finish;
api.githubRepos = async () => ++lists === 1 ? { items: [], error: "rate_limited" } : new Promise(resolve => { finish = resolve; });
globalThis.setTimeout = (fn, ms) => { timers.set(++ids, { fn, ms }); return ids; };
globalThis.clearTimeout = id => { timers.delete(id); };
`, `
await settle();
assert.match(text(), /GitHub sync paused until.*rate limit blocked the repository list/);
assert.equal(timers.size, 1);
const [[id, { fn: check, ms: delay }]] = timers;
assert.ok(delay > 0 && delay <= 6000);
status = healthy;
timers.delete(id);
check();
await settle();
// The sync line is current while the list is still loading.
assert.equal(lists, 2);
assert.match(text(), /Synced/);
assert.doesNotMatch(text(), /paused|Retry/);
finish({ items: [{ full_name: "acme/web" }] });
await settle();
assert.equal(posts, 0);
assert.equal(timers.size, 0);
assert.match(text(), /Synced .*acme\/web/);
assert.doesNotMatch(text(), /paused|Retry|rate limit/);
`)
}

func TestGitHubSyncRetryFailed(t *testing.T) {
	t.Parallel()
	runCardWithAPI(t, "token", syncCardJS+`
let status = paused;
api.githubSync = async () => status;
let refuse = Object.assign(new Error("bad gateway"), { status: 502 });
api.retryGitHubSync = async () => { posts++; if (refuse) throw refuse; };
`, `
await settle();
click("Retry sync");
await settle();
// The pause stays explained and the server's wording is not shown.
assert.match(text(), /paused until 02:07 PT.*70 requests left.*Could not retry GitHub sync\./);
assert.doesNotMatch(text(), /bad gateway/);
assert.ok(!button("Retry sync").disabled);
// A refusal the server words for the operator is shown as it is.
refuse = Object.assign(new Error("Connect GitHub before retrying sync."), { status: 409 });
click("Retry sync");
await settle();
assert.match(text(), /paused until 02:07 PT.*Connect GitHub before retrying sync\./);
assert.doesNotMatch(text(), /Could not retry/);
refuse = Object.assign(new Error("GitHub polling is disabled in development mode."), { status: 403 });
click("Retry sync");
await settle();
assert.match(text(), /paused until 02:07 PT.*GitHub polling is disabled in development mode\./);
assert.doesNotMatch(text(), /Could not retry|Connect GitHub before/);
refuse = null;
status = healthy;
click("Retry sync");
await settle();
assert.equal(posts, 4);
assert.match(text(), /Synced/);
assert.doesNotMatch(text(), /Could not retry|Retry/);
`)
}

// A rate-limited repository list is not a sync problem: the sync line stays
// quiet and the list's own Retry reloads the list without posting a retry.
func TestGitHubSyncListLimitedWhileSynced(t *testing.T) {
	t.Parallel()
	for _, items := range []string{`[{ full_name: "acme/web" }]`, `[]`} {
		runCardWithAPI(t, "connected", syncCardJS+`
const cached = `+items+`;
api.githubSync = async () => healthy;
api.githubRepos = async () => ++lists < 3 ? { items: cached, error: "rate_limited" } : { items: [{ full_name: "acme/web" }] };
`, `
const notice = cached.length ? /Showing cached repositories\./ : /GitHub’s rate limit blocked the repository list\./;
const sync = () => all(card).find(n => n.attrs["data-scope"] === "gh-sync");
for (const loads of [1, 2]) {
  await settle();
  assert.match(text(), /Synced/);
  assert.match(text(), notice);
  assert.doesNotMatch(text(), /Retry sync|paused|Not syncing/);
  assert.ok(!sync().classList.contains("gh-sync-alert"));
  assert.equal(buttons().filter(b => /Retry/.test(b.textContent)).length, 1);
  assert.equal(!!all(card).find(n => n.value === "acme/web"), cached.length > 0);
  assert.equal(lists, loads);
  click("Retry"); // Still limited the first time.
}
await settle();
assert.equal(lists, 3);
assert.equal(posts, 0);
assert.match(text(), /Synced .*acme\/web/);
assert.doesNotMatch(text(), /Retry|cached|rate limit/);
`)
	}
}

// While the sync itself needs a retry, Retry sync is the one retry on the
// card, for every pause reason and a failed sync, cached list or not.
func TestGitHubSyncOneRetryWhilePaused(t *testing.T) {
	t.Parallel()
	for _, status := range []string{
		`{ ...paused, pause_reason: "github_reserve" }`,
		`{ ...paused, pause_reason: "budget" }`,
		`{ ...paused, pause_reason: "github_retry" }`,
		`{ ...healthy, last_error: "failed" }`,
	} {
		for _, items := range []string{`[{ full_name: "acme/web" }]`, `[]`} {
			runCardWithAPI(t, "connected", syncCardJS+`
api.githubSync = async () => (`+status+`);
api.githubRepos = async () => { lists++; return { items: `+items+`, error: "rate_limited" }; };
globalThis.setTimeout = () => {};
`, `
await settle();
assert.match(text(), /paused until 02:07 PT|Not syncing since/);
assert.match(text(), /Showing cached repositories|rate limit blocked the repository list/);
assert.deepEqual(buttons().filter(b => /Retry/.test(b.textContent)).map(b => b.textContent.trim()), ["Retry sync"]);
click("Retry sync");
await settle();
assert.equal(posts, 1);
assert.equal(lists, 2); // Retry sync reloads the limited list too.
assert.deepEqual(buttons().filter(b => /Retry/.test(b.textContent)).map(b => b.textContent.trim()), ["Retry sync"]);
`)
		}
	}
}

// Pending, then still paused: the same button and the same words stay in
// place while the card polls, and Retry sync comes back with the new reason.
func TestGitHubSyncPendingStillPaused(t *testing.T) {
	t.Parallel()
	runCardWithAPI(t, "token", syncCardJS+`
let poll, reads = 0, status = paused;
api.githubSync = async () => { reads++; return status; };
globalThis.setTimeout = fn => { poll = fn; };
`, `
await settle();
const retry = button("Retry sync");
const sync = all(card).find(n => n.attrs["data-scope"] === "gh-sync");
const words = sync.kids[0];
assert.equal(words.attrs.role, "status");
assert.ok(!sync.attrs.role && !all(words).includes(retry)); // The button is outside the live region.
const said = words.kids[0];
status = { ...paused, retry_pending: true };
// A browser moves focus to the body when the focused button is disabled.
let focused = 0;
retry.focus = () => { focused++; };
document.activeElement = retry;
click("Retry sync");
document.activeElement = document.body;
await settle();
for (let i = 0; i < 3; i++) {
  assert.equal(button("Retrying…"), retry); // The same node, not a rebuilt one.
  assert.equal(focused, 0);
  assert.ok(retry.disabled);
  assert.equal(words.kids[0], said); // Unchanged words are not rewritten.
  assert.equal(sync.kids.filter(k => k === retry).length, 1);
  poll();
  await settle();
}
status = { ...paused, pause_reason: "github_retry", retry_pending: false };
poll();
await settle();
assert.equal(posts, 1);
assert.equal(reads, 6);
assert.equal(button("Retry sync"), retry);
assert.ok(!retry.disabled);
assert.equal(focused, 1); // Focus goes back to the button when the retry ends.
assert.match(text(), /paused until 02:07 PT.*GitHub asked AgentSmith to wait/);
assert.doesNotMatch(text(), /70 requests/);
`)
}

// A retry that never finishes stops being polled two minutes after the
// card started waiting, however long each read takes.
func TestGitHubSyncPendingPollIsBounded(t *testing.T) {
	t.Parallel()
	runCardWithAPI(t, "token", syncCardJS+`
let poll, reads = 0, status = { ...paused, retry_pending: true };
const start = Date.now();
let now = start;
Date.now = () => now;
api.githubSync = async () => { reads++; now += 500; return status; }; // Each read takes half a second.
globalThis.setTimeout = fn => { poll = fn; };
`, `
for (let i = 0; i < 200; i++) {
  await settle();
  const next = poll;
  poll = null;
  if (!next) break;
  assert.ok(now - start < 120000 && button("Retrying…").disabled);
  now += 1000;
  next();
}
assert.equal(reads, 81); // 80 polls of 1.5 s, not 120 reads.
assert.ok(now - start >= 120000 && now - start < 122000);
assert.equal(posts, 0);
assert.match(text(), /paused until 02:07 PT.*The retry is taking longer than expected\./);
status = healthy;
click("Check status");
await settle();
assert.equal(posts, 0);
assert.match(text(), /Synced/);
assert.doesNotMatch(text(), /Retry|Check status|longer/);
`)
}

// The first repository list can answer after the retry has finished. A
// limited one is still refreshed once, without a second click.
func TestGitHubSyncLateLimitedListAfterRetry(t *testing.T) {
	t.Parallel()
	runCardWithAPI(t, "connected", syncCardJS+`
let first, status = paused;
api.githubSync = async () => status;
api.githubRepos = async () => ++lists === 1 ? new Promise(resolve => { first = resolve; }) : { items: [{ full_name: "acme/docs" }] };
globalThis.setTimeout = () => {};
`, `
await settle();
status = healthy;
click("Retry sync");
await settle();
assert.equal(posts, 1);
assert.equal(lists, 1);
assert.match(text(), /Synced/);
first({ items: [{ full_name: "acme/web" }], error: "rate_limited" });
await settle();
assert.equal(lists, 2); // The deferred refresh, once.
assert.equal(posts, 1);
assert.match(text(), /Synced .*acme\/docs/);
assert.doesNotMatch(text(), /Retry|cached|rate limit/);
`)
}

// A list that answers after a refused retry does not erase the refusal.
func TestGitHubSyncLateListKeepsRefusal(t *testing.T) {
	t.Parallel()
	runCardWithAPI(t, "connected", syncCardJS+`
let first;
api.githubSync = async () => paused;
api.githubRepos = async () => { lists++; return new Promise(resolve => { first = resolve; }); };
api.retryGitHubSync = async () => { posts++; throw Object.assign(new Error("Try again in 8 seconds."), { status: 429 }); };
globalThis.setTimeout = () => {};
`, `
await settle();
click("Retry sync");
await settle();
assert.match(text(), /paused until 02:07 PT.*Try again in 8 seconds\./);
first({ items: [{ full_name: "acme/web" }], error: "rate_limited" });
await settle();
assert.match(text(), /paused until 02:07 PT.*Try again in 8 seconds\..*Showing cached repositories/);
assert.equal(posts, 1);
assert.equal(lists, 1);
assert.ok(!button("Retry sync").disabled);
`)
}

// A repo whose visibility changed keeps its checkbox and its pending save.
func TestGitHubSyncVisibilityChangeKeepsTick(t *testing.T) {
	t.Parallel()
	runCardWithAPI(t, "connected", syncCardJS+`
st.watched_repos = [];
let save;
store.watch = name => new Promise(resolve => { save = () => { st.watched_repos = [name]; resolve(); }; });
api.githubSync = async () => healthy;
api.githubRepos = async () => ++lists === 1 ? { items: [{ full_name: "acme/web", private: false }], error: "rate_limited" }
  : { items: [{ full_name: "acme/web", private: true }] };
`, `
await settle();
const box = () => all(card).find(n => n.value === "acme/web");
const first = box();
assert.doesNotMatch(text(), /private/);
first.checked = true;
const saving = first.listeners.change[0]();
click("Retry");
await settle();
assert.equal(box(), first);
assert.match(text(), /acme\/web private/);
save();
await saving;
assert.ok(box().checked);
assert.match(text(), /1 of 1 watched/);
`)
}
