package web

import "testing"

func TestRunnerGroupFilterStateAndEvidence(t *testing.T) {
	t.Parallel()
	runJS(t, fakeDOM+`
const assert = (await import("node:assert/strict")).default;
const local = new Map([["agentsmith.runnerGroups", "acme:12"]]);
let entry = { hash: "#/overview?runner_groups=ACME:0011,acme:11,acme:999,acme:0&runner_labels=linux", state: { runnerGroups: "acme:12" } };
sessionStorage = { getItem: () => null };
Object.defineProperty(location, "hash", { get() { return entry.hash; } });
globalThis.history = { get state() { return entry.state; }, replaceState(state, _, hash) { entry = { state, hash }; } };
globalThis.localStorage = { getItem: key => local.get(key), setItem: (key, value) => local.set(key, value), removeItem: key => local.delete(key) };
const requests = [];
globalThis.fetch = (url, { signal }) => {
  const query = new URL(url, "http://example.com").searchParams;
  return new Promise(resolve => requests.push({
    query, signal,
    reply: body => resolve({ ok: true, status: 200, text: async () => JSON.stringify(body) }),
  }));
};
const filters = await import("./js/runnerlabels.js");
const { nextNavigation } = await import("./js/navstate.js");
let paints = 0;
const context = () => ({
  nav: nextNavigation(), query: new URLSearchParams(location.hash.split("?")[1]), repaint() { paints++; },
});
const flush = () => new Promise(resolve => setTimeout(resolve, 0));
const status = (ctx, sel) => filters.status(ctx, sel)?.textContent || "";
const snapshot = (groups_status, total, name = "self-hosted-ci") => ({
  options: ["linux", "macos", "self-hosted-ci"], groups_status,
  group_options: [{ owner: "Acme", id: 11, key: "Acme:11", name }],
  matching: { total, online: total, busy: 0, reserved: 0 }, by_machine: {},
});
const noJobs = { groups: [{ labels: ["self-hosted-ci"], jobs: 3 }] };
let ctx = context();
const sel = filters.selection(ctx, ["acme/web"]);
assert.deepEqual(sel.groups, ["acme:11", "acme:999"]);
assert.equal(local.get("agentsmith.runnerGroups"), "acme:11,acme:999");
assert.equal(history.state.runnerLabels, "linux");
assert.equal(history.state.runnerGroups, "acme:11,acme:999");
assert.equal(requests[0].query.get("repos"), "acme/web");
assert.equal(requests[0].query.get("runner_labels"), "linux");
assert.equal(requests[0].query.get("runner_groups"), "acme:11,acme:999");
assert.ok(requests[0].signal instanceof AbortSignal);
requests[0].reply(snapshot("partial", 0));
await flush();
assert.match(status(ctx, sel), /inventory is incomplete/);
assert.match(filters.summary(sel, noJobs).textContent, /counts unavailable.*0 waiting jobs/);
assert.match(filters.chips(ctx, null, sel).textContent, /self-hosted-ci, acme:999.*Unverified groups/);
assert.deepEqual(sel.options, ["linux", "macos", "self-hosted-ci"]);

sel.refresh();
requests[1].reply(snapshot("stale", 1));
await flush();
assert.match(status(ctx, sel), /inventory is stale/);
assert.match(filters.summary(sel).textContent, /1 runner in these groups with this label/);
assert.equal(filters.complete(sel), false);

sel.refresh();
requests[2].reply(snapshot("unavailable", 0));
await flush();
assert.match(status(ctx, sel), /inventory is unavailable/);
assert.equal(filters.matchInventory(sel), null);
assert.match(filters.summary(sel).textContent, /counts unavailable/);

sel.refresh();
requests[3].reply(snapshot("available", 0, "Renamed CI"));
await flush();
assert.match(filters.chips(ctx, null, sel).textContent, /Renamed CI, acme:999.*Unreported groups/);
assert.match(filters.summary(sel).textContent, /No runners match the selected filters/);
assert.equal(filters.complete(sel), true);

const filtered = entry;
sel.refresh();
entry = { hash: "#/overview?runner_labels=linux", state: { runnerGroups: "", runnerLabels: "linux" } };
ctx = context();
const restored = filters.selection(ctx, ["acme/web"]);
assert.deepEqual(restored.groups, []);
assert.equal(local.has("agentsmith.runnerGroups"), false);
assert.equal(requests[5].query.has("runner_groups"), false);
requests[4].reply(snapshot("available", 9, "Late name"));
await flush();
assert.equal(paints, 4);
assert.equal(sel.matching.total, 0);
requests[5].reply(snapshot("unavailable", 2));
await flush();
assert.equal(filters.matchInventory(restored).total, 2);
assert.deepEqual(restored.selected, ["linux"]);

entry = filtered;
ctx = context();
assert.deepEqual(filters.selection(ctx, []).groups, ["acme:11", "acme:999"]);
assert.equal(local.get("agentsmith.runnerGroups"), "acme:11,acme:999");
entry = { hash: "#/capacity", state: null };
ctx = context();
assert.deepEqual(filters.selection(ctx, []).groups, ["acme:11", "acme:999"]);
`)
}

func TestRunnerGroupMockIntersectsFilters(t *testing.T) {
	t.Parallel()
	runJS(t, `
const assert = (await import("node:assert/strict")).default;
globalThis.location = { search: "" };
globalThis.sessionStorage = { getItem: () => null, setItem() {} };
const { handle } = await import("./js/mock.js");
const get = query => handle("GET", "/api/ui/runner-labels?" + query, null, "1");
const group = await get("runner_groups=acme:11");
const union = await get("runner_groups=acme:11,acme:12");
const combined = await get("runner_groups=acme:11&repos=acme/web&runner_labels=linux,linux-fleet");
const noAccess = await get("runner_groups=acme:11&repos=acme/api&runner_labels=linux");
const sameSpelling = await get("runner_groups=acme:11&runner_labels=self-hosted-ci");
const labels = await get("runner_labels=self-hosted-ci");
assert.equal(group.groups_status, "available");
assert.equal(group.group_options.find(g => g.key === "acme:11").name, "self-hosted-ci");
assert.equal(group.matching.total, 2);
assert.equal(union.matching.total, 3);
assert.equal(combined.matching.total, 2);
assert.equal(noAccess.matching.total, 0);
assert.equal(sameSpelling.matching.total, 0);
assert.equal(labels.matching.total, 1);
assert.deepEqual(sameSpelling.by_machine, {});
assert.deepEqual(combined.group_options, group.group_options);
assert.deepEqual(noAccess.options, group.options);
`)
}
