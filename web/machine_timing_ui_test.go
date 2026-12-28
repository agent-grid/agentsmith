package web

import "testing"

func TestMachineTimingUI(t *testing.T) {
	t.Parallel()
	runJS(t, cardHarness+`
import assert from "node:assert/strict";
const { api, mockMode } = await import("./js/api.js");
const machine = await import("./js/pages/machine.js");
location.search = "?mock=timing";
assert.equal(mockMode(), "timing");
const ctx = { query: new URLSearchParams("window=24h"), reload() {} };
const all = (root, cls) => {
  const hits = [];
  walk(root, n => { if (n.classList.contains(cls)) hits.push(n); });
  return hits;
};
const text = n => n.textContent.replace(/\s+/g, " ").trim();
function renderTiming(page, data) {
  ctx.main = new Node("main");
  page.view(ctx, data);
  return all(ctx.main, "timing")[0];
}
const data = await ov.load(ctx);
const [starts, stops] = all(renderTiming(ov, data), "timing-row").map(text);
assert.match(starts, /Starts Sent → first runner seen online 1m 15s p50 1m 30s p95 .* measured 1 failed 1 slow 2 retried 1 unknown 1 pending/);
assert.match(stops, /Stops Sent → deallocated 20s p50 30s p95/);
assert.equal(renderTiming(ov, {...data, ov: {...data.ov, machine_timing: undefined}}), undefined);

ctx.params = { id: data.machines.find(m => m.display_name === "box-1").id };
const detail = await machine.load(ctx);
const recent = renderTiming(machine, detail);
const [start, stop, slow, failed, , unknown] = all(recent, "fold-toggle");
const [body, stopBody, slowBody] = all(recent, "fold-body");
assert.match(text(start), /Start .* scaler Standard_X4_v2 1m 15s Job wait 3m 43s/);
assert.equal(body.hidden, true);
start.listeners.click[0]();
assert.equal(body.hidden, false);
assert.match(text(body), /Azure running .*First runner seen online .*\+1m 15s .*Matching runner seen online .*First job on this machine/);
assert.match(text(stop), /Stop .* scaler Standard_X4_v2 20s/);
assert.match(text(stopBody), /Stop due .*Azure deallocated .*\+20s/);
assert.match(text(slow), /slow 2 tries/);
assert.match(text(slowBody), /Last retry check .*\+1m 02s/);
assert.match(text(failed), /failed 2 tries/);
assert.match(text(unknown), /Send unknown .*unknown Job wait .*not available/);
assert.match(text(all(recent, "fold-body")[5]), /First attempt .*First sent Unknown .*Azure running Unknown/);
assert.equal(all(renderTiming(machine, detail), "fold-body")[0].hidden, false);
assert.equal(renderTiming(machine, {...detail, machine_timing: []}), undefined);

// Count a retry with the first send, even across range boundaries.
const sent = Date.parse(detail.machine_timing[2].sent_at);
const iso = ms => new Date(ms).toISOString().replace(/\.\d+Z$/, "Z");
const range = (a, b) => api.overview(null, ["acme/web"], [], [], { from: iso(a), to: iso(b) });
const single = await range(sent, sent + 10000);
assert.equal(single.machine_timing.starts.retried, 1);
assert.equal(single.machine_timing.stops.p50_s, undefined);
assert.equal((await range(sent + 10000, sent + 90000)).machine_timing, undefined);
// One slow start among a few is not a p95.
const few = n => text(all(renderTiming(ov, {...data, ov: {...data.ov, machine_timing: {...data.ov.machine_timing,
  starts: {...data.ov.machine_timing.starts, measured: n}}}}), "timing-row")[0]);
assert.match(few(19), /1m 15s p50 – needs 20 measured starts p95/);
assert.match(few(20), /1m 15s p50 1m 30s p95/);
const empty = all(renderTiming(ov, {...data, ov: single}), "timing-row")[1];
assert.match(text(empty), /not available p50 .*not available p95 0 of 0 measured/);
const pending = {...detail.machine_timing[0], duration_s: undefined, outcome: "pending", wait_s: 0, ready_at: undefined};
const missing = renderTiming(machine, {...detail, machine_timing: [pending]});
assert.match(text(missing), /not available pending Job wait 0s .*First runner seen online Unknown/);
// A different label on the next poll must not move keyboard focus.
const refreshed = all(missing, "fold-toggle")[0];
assert.ok(refreshed.dataset.key);
assert.equal(refreshed.dataset.key, start.dataset.key);
assert.notEqual(refreshed.dataset.key, stop.dataset.key);
// A clock correction can leave more than one action without a reliable
// decision time. Inserting a new row must not expand the wrong action.
const reset = id => ({ id, action: "start", source: "scaler", outcome: "unknown", tries: 1 });
const before = renderTiming(machine, {...detail, machine_timing: [reset(81), reset(80)]});
all(before, "fold-toggle")[1].listeners.click[0]();
const after = renderTiming(machine, {...detail, machine_timing: [reset(82), reset(81), reset(80)]});
assert.deepEqual(all(after, "fold-body").map(e => e.hidden), [true, true, false]);
assert.equal(all(after, "fold-toggle")[2].dataset.key, all(before, "fold-toggle")[1].dataset.key);
const cancelled = {...pending, wait_s: 70, cancelled_waiting: true};
assert.match(text(renderTiming(machine, {...detail, machine_timing: [cancelled]})), /Cancelled after 1m 10s/);
process.exit(0);`)
}
