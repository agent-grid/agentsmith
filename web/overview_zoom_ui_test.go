package web

import "testing"

// Drive the real chart handlers, including hit testing under SVG scaling.
func TestRunnerZoom(t *testing.T) {
	t.Parallel()
	runJS(t, cardHarness+`
import assert from 'node:assert/strict';
const ch = await import('./js/charts.js');
const events = new EventTarget();
globalThis.addEventListener = events.addEventListener.bind(events);
Node.prototype.removeChild = n => n.remove();
globalThis.DOMPoint = class {
  constructor(x, y) { this.x = x; this.y = y; }
  matrixTransform(scale) { return new DOMPoint(this.x * scale, this.y * scale); }
};
const start = Date.parse('2026-11-01T08:59:40Z'), end = start + 35000;
const pts = [0, 1, 2, 3].map(i => ({ t: new Date(start + i * 10000).toISOString(), busy_runners: 1, online_runners: 2, waiting_jobs: 2 }));
const ranges = [];
const svg = ch.runnerStates({ clientWidth: 390 }, pts, {
  queueTimes: [{ t: pts[0].t, n: 24, p50_s: 3, p95_s: 26 }, { t: pts[2].t, n: 1 }],
  stepMs: 10000, endMs: end, waiting: true, height: 218, tip: () => ['Bucket'], label: 'Runners', onSelect: r => ranges.push(r),
});
svg.getScreenCTM = () => ({ inverse: () => 2 });
svg.getBoundingClientRect = () => ({ left: 0, top: 0, width: 195, height: 109 });
let capture;
svg.setPointerCapture = id => capture = id;
svg.releasePointerCapture = () => capture = null;
svg.hasPointerCapture = id => capture === id;
const fire = (name, e) => { for (const f of svg.listeners[name]) f(e); };
const pointer = (type, x, y = 60) => fire(type, { clientX: x, clientY: y, pointerId: 1, button: 0, isPrimary: true });
const key = (key, shiftKey = false) => fire('keydown', { key, shiftKey, preventDefault() { this.defaultPrevented = true; } });
const band = svg.kids.find(n => n.attrs?.class === 'chart-selection');
const tip = () => document.body.kids.at(-1).textContent;
pointer('pointerdown', 30); pointer('pointerup', 32);
assert.match(tip(), /Bucket.*Queue time.*Median 3s.*p95 26s/);
// Same drag from the third lane under SVG scaling as from the other two.
pointer('pointerdown', 186, 139); pointer('pointermove', 80, 139); pointer('pointerup', 80, 139);
assert.deepEqual(ranges.pop(), { from: start + 10000, to: end });
for (const event of ['Escape', 'pointercancel', 'lostpointercapture', 'blur', 'resize', 'hashchange']) {
  pointer('pointerdown', 25); pointer('pointermove', 138);
  assert.equal(+band.attrs.width, 300);
  assert.match(tip(), /00:00:10|01:00:10/);
  assert.match(tip(), /UTC.*7.*to.*UTC.*8/);
  if (event === 'Escape') key(event);
  else if (event === 'resize' || event === 'hashchange') events.dispatchEvent(new Event(event));
  else pointer(event, 138);
  pointer('pointerup', 138);
  assert.equal(+band.attrs.width, 0);
  assert.equal(capture, null);
}
pointer('pointerdown', 70); pointer('pointermove', 72, 135); pointer('pointercancel', 72, 135);
assert.equal(ranges.length, 0);
pointer('pointerdown', 186, 93); pointer('pointermove', 80, 93); pointer('pointerup', 80, 93);
assert.deepEqual(ranges.pop(), { from: start + 10000, to: end });
pointer('pointerdown', 90); pointer('pointerup', -10);
assert.deepEqual(ranges.pop(), { from: start, to: start + 20000 });
key('Home'); key('ArrowRight'); assert.equal(svg.cursorIndex, 1);
key('ArrowRight', true); key('Escape'); key('Enter'); assert.equal(ranges.length, 0);
key('ArrowRight', true); key('Enter');
assert.deepEqual(ranges.pop(), { from: start + 10000, to: start + 30000 });
// A short tail alone cannot satisfy the ten-second API minimum.
key('End'); key('ArrowRight', true);
assert.equal(+band.attrs.width, 100);
key('Enter');
assert.deepEqual(ranges.pop(), { from: end - 10000, to: end });
pointer('pointerdown', 172); pointer('pointermove', 190);
assert.equal(+band.attrs.width, 100);
pointer('pointerup', 190);
assert.deepEqual(ranges.pop(), { from: end - 10000, to: end });
const gaps = pts.map(p => ({ t: p.t }));
assert.equal(ch.runnerSummary(gaps, 10, end).noDataS, 35);
assert.equal(ch.waitingSummary(gaps, 10, end).noDataS, 35);
assert.ok(!svg.textContent.includes('waiting now'));
// A clipped first bucket and finer queue times inside an archived hour.
const old = ch.runnerStates({ clientWidth: 390 }, [{ t: pts[0].t }, { t: pts[1].t }], {
  stepMs: 25000, endMs: end, queueTimes: pts.map(({ t }) => ({ t, n: 0 })),
  onSelect: r => ranges.push(r),
});
old.getScreenCTM = svg.getScreenCTM;
old.cursorIndex = 1;
for (const key of ['ArrowRight','Enter']) {
  for (const f of old.listeners.keydown) f({ key, shiftKey: key==='ArrowRight', preventDefault() { this.defaultPrevented = true; } });
}
assert.deepEqual(ranges.pop(), { from: start + 10000, to: start + 30000 });
assert.equal(ch.runnerSummary(pts.slice(0,2).map(p => ({t:p.t})),25,end).noDataS,35);
// Callers can omit the minimum or ask for more than a single bucket.
const { selectTime } = await import('./js/chartselect.js');
for (const minSpan of [undefined, 15000]) {
  const plot = new Node('svg'); plot.cursorIndex = 0;
  selectTime(plot, { left: 0, top: 0, width: 350, height: 50, start, end, step: 10000,
    minSpan, preview() {}, reset() {}, select: r => ranges.push(r) });
  for (const key of ['Home', 'Enter']) {
    for (const f of plot.listeners.keydown) f({ key, shiftKey: key === 'Home', preventDefault() {} });
  }
  assert.deepEqual(ranges.pop(), { from: start, to: start + (minSpan || 10000) });
}
process.exit(0);`)
}

// Follow the Overview load path and operate the picker and SVG as a reader.
func TestOverviewFixedRange(t *testing.T) {
	t.Parallel()
	runJS(t, `globalThis.GH_STATE = 'connected';`+cardHarness+`
import assert from 'node:assert/strict';
globalThis.addEventListener = () => {};
Node.prototype.removeChild = n => n.remove();
const main = new Node('main'), query = new URLSearchParams('window=7d&runner_labels=linux');
const change = next => { for (const [k,v] of Object.entries(next)) if (v) query.set(k,v); else query.delete(k); };
const ctx = { main, query, setQuery: change, setFilter(next, state) { change(next); history.state = state; } };
function find(test) { let hit; walk(main, n => { if (!hit && test(n)) hit = n; }); assert.ok(hit); return hit; }
function click(text) { find(n => n.tag === 'button' && n.textContent.trim() === text).listeners.click[0](); }
async function draw() {
  const d = await ov.load(ctx);
  main.replaceChildren();
  ov.view(ctx, d);
  return d.ov;
}
function zoom(whole = false) {
  const chart = find(n => n.classList?.contains('runner-states'));
  chart.getBoundingClientRect = () => ({ left: 0, top: 0, width: 800, height: 218 });
  chart.getScreenCTM = () => ({});
  globalThis.DOMPoint = class { matrixTransform() { return { x: 100, y: 100 }; } };
  for (const [index, key] of ['Home', whole ? 'Home' : 'ArrowRight', whole ? 'End' : 'ArrowRight', 'Enter'].entries()) {
    for (const f of chart.listeners.keydown) f({ key, shiftKey: index === 2, preventDefault() { this.defaultPrevented = true; } });
  }
}
await draw();
find(n => n.classList?.contains('queue-time-lane'));
assert.doesNotMatch(main.textContent, /Queue time per day/);
const tables = find(n => n.attrs['data-disclosure-key'] === 'runners-chart');
tables.hidden = 'hidden' in tables.attrs; // The fake DOM doesn't reflect the attribute.
assert.ok(tables.hidden);
assert.equal(tables.firstChild, null);
click('View data');
assert.equal(tables.hidden, false);
assert.equal(tables.kids.filter(n => n.tag === 'table').length, 2);
assert.match(tables.textContent, /Queue time.*Interval.*Waits.*Median.*p95.*p99.*Fleet jobs started.*Runners chart/);
click('Hide data');
assert.equal(tables.hidden, true);
zoom();
const first = await draw();
assert.equal(first.window, 'custom');
assert.equal(first.range.step_s, 60);
assert.equal(Date.parse(first.range.to) - Date.parse(first.range.from), 7200000);
assert.match(main.textContent, /Custom · .* to .* (P[TSD]+|UTC)/);
assert.equal(query.get('runner_labels'), 'linux');
const original = query.toString();
const initialState = history.state;
zoom(true);
assert.equal(history.state, initialState);
assert.equal(query.toString(), original);
assert.deepEqual((await draw()).range.to, first.range.to);
zoom();
const inner = await draw();
assert.equal(inner.range.step_s, 10);
assert.equal(Date.parse(inner.range.to) - Date.parse(inner.range.from), 120000);
click('Zoom out');
assert.equal(query.toString(), original);
await draw(); click('Back to 7d'); assert.equal(query.has('from'), false);
assert.equal((await draw()).window, '7d');
const { handle } = await import("./js/mock.js");
for (const mode of ['paused', 'queuestale']) {
  const d = await ov.load(ctx);
  d.ov = await handle("GET", "/api/ui/overview?window=7d", null, mode);
  main.replaceChildren();
  ov.view(ctx, d);
  assert.doesNotMatch(find(n => n.classList?.contains('waiting-lane')).textContent, /waiting now/);
  assert.doesNotMatch(find(n => n.attrs['data-scope'] === 'tile:Utilization').textContent, /waiting now/);
  d.ov = await handle("GET", "/api/ui/overview?from=" + first.range.from + "&to=" + first.range.to, null, mode);
  main.replaceChildren();
  ov.view(ctx, d);
  const panel = find(n => n.classList?.contains('capability-panel'));
  assert.match(panel.textContent, /Waiting, last known/);
  assert.doesNotMatch(panel.textContent, /waiting counts are current/);
}
const daysAgo = n => new Date(Math.floor(Date.now()/1000)*1000 - n * 86400e3).toISOString().replace('.000Z', 'Z');
change({ from: daysAgo(9), to: daysAgo(6) });
await draw(); assert.match(main.textContent, /Earlier samples have expired/);
change({ to: daysAgo(8) });
await draw(); assert.match(main.textContent, /Samples expired/); assert.match(main.textContent, /samples for this range have expired/);
find(n => n.classList?.contains('queue-time-lane'));
find(n => n.classList?.contains('waiting-lane'));
assert.doesNotMatch(main.textContent, /Busy in/);
click('1h'); assert.equal(query.has('to'), false); assert.equal(query.has('from'), false);
assert.equal((await draw()).window, '1h');
query.append('to', daysAgo(1)); await assert.rejects(ov.load(ctx), /start and one end/);
process.exit(0);`)
}
