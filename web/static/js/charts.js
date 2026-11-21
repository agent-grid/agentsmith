// Inline SVG charts built with DOM APIs. Sizes come from the container width at
// render time; the app re-renders on resize.
import { h, s, isNum } from './dom.js';

function niceMax(v) {
  if (!isNum(v) || v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  const n = v / p;
  const m = n <= 1 ? 1 : n <= 2 ? 2 : n <= 2.5 ? 2.5 : n <= 5 ? 5 : 10;
  return m * p;
}

// Short spans show clock times; the first tick and the first tick of each new
// day also carry the date, so an overnight range is never ambiguous.
function tickLabel(t, spanMs, prevT) {
  const d = new Date(t);
  if (spanMs <= 36 * 3600 * 1000) {
    const time = d.toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit', hour12: false });
    const newDay = prevT === undefined || new Date(prevT).toDateString() !== d.toDateString();
    return newDay ? `${d.toLocaleDateString('en-GB', { day: '2-digit', month: 'short' })} ${time}` : time;
  }
  return d.toLocaleDateString('en-GB', { month: 'short', day: '2-digit' });
}

function xTicks(points, width) {
  const n = points.length;
  if (n < 2) return [];
  const t0 = Date.parse(points[0].t);
  const t1 = Date.parse(points[n - 1].t);
  const count = Math.max(2, Math.min(8, Math.floor(width / 120)));
  const out = [];
  let prev;
  for (let i = 0; i < count; i++) {
    const idx = Math.round((i / (count - 1)) * (n - 1));
    out.push({ idx, label: tickLabel(points[idx].t, t1 - t0, prev) });
    prev = points[idx].t;
  }
  return out;
}

// Keyboard access for a chart (audit D65): the SVG takes focus, arrow keys
// step through points (Home/End jump), and onPoint gets the point so the
// page can show its values in an aria-live line. A cursor rect marks it.
// label names the chart (and keys it for kit/preserve.js, so a refresh
// keeps focus and the cursor position).
function keyNav(svg, n, { label, onPoint, cursorAt }) {
  if (!onPoint || !n) return;
  svg.setAttribute('tabindex', '0');
  svg.setAttribute('role', 'img');
  svg.setAttribute('aria-label', `${label || 'Chart'}. Arrow keys step through the points.`);
  svg.setAttribute('data-chart-key', label || 'chart');
  let i = -1;
  const cursor = s('rect', { class: 'cursor', x: 0, y: 0, width: 0, height: 0 });
  svg.appendChild(cursor);
  const show = j => {
    i = Math.max(0, Math.min(n - 1, j));
    svg.cursorIndex = i;
    const [x, y, w, hgt] = cursorAt(i);
    cursor.setAttribute('x', x.toFixed(1)); cursor.setAttribute('y', y.toFixed(1));
    cursor.setAttribute('width', Math.max(1, w).toFixed(1)); cursor.setAttribute('height', hgt.toFixed(1));
    onPoint(i);
  };
  svg.addEventListener('keydown', e => {
    const step = { ArrowRight: 1, ArrowUp: 1, ArrowLeft: -1, ArrowDown: -1 }[e.key];
    if (step) show(i < 0 ? (step > 0 ? 0 : n - 1) : i + step);
    else if (e.key === 'Home') show(0);
    else if (e.key === 'End') show(n - 1);
    else return;
    e.preventDefault();
  });
  svg.addEventListener('focus', () => { if (i < 0) show(n - 1); });
  svg.showPoint = show;
  return show;
}

function frame(width, height) {
  return s('svg', { class: 'chart', width, height, viewBox: `0 0 ${width} ${height}`, role: 'img' });
}

function yAxis(svg, max, left, top, plotH, width, fmt, steps = 4) {
  for (let i = 0; i <= steps; i++) {
    const v = (max * i) / steps;
    const y = top + plotH - (plotH * i) / steps;
    svg.appendChild(s('line', { class: 'grid', x1: left, x2: width, y1: y.toFixed(1), y2: y.toFixed(1) }));
    svg.appendChild(s('text', { x: left - 6, y: (y + 3).toFixed(1), 'text-anchor': 'end' }, fmt(v)));
  }
}

// Stacked bars: busy runners drawn inside online runners per bucket.
// points: [{t, online_runners, busy_runners}]
// yLabel names the measure above the y axis ('Average runners'); label is
// the accessible name. Arrow keys step through buckets (see keyNav).
export function utilBars(container, points, { height = 180, onHover, yLabel, label } = {}) {
  const width = Math.max(320, container.clientWidth || 800);
  const left = 34, right = 4, top = yLabel ? 20 : 8, bottom = 20;
  const plotW = width - left - right;
  const plotH = height - top - bottom;
  const svg = frame(width, height);
  const maxV = niceMax(Math.max(1, ...points.map(p => Math.max(p.online_runners || 0, p.busy_runners || 0))));
  yAxis(svg, maxV, left, top, plotH, width, v => (Number.isInteger(v) ? String(v) : v.toFixed(1)));
  if (yLabel) svg.appendChild(s('text', { class: 'axis-label', x: 0, y: 10 }, yLabel));
  const n = points.length;
  if (n === 0) return svg;
  const bw = plotW / n;
  const show = keyNav(svg, n, {
    label, onPoint: i => onHover && onHover(points[i]),
    cursorAt: i => [left + i * bw, top, bw, plotH],
  });
  const gap = bw > 4 ? Math.min(2, bw * 0.2) : 0;
  points.forEach((p, i) => {
    const x = left + i * bw;
    const on = Math.max(0, p.online_runners || 0);
    const busy = Math.max(0, Math.min(on || Infinity, p.busy_runners || 0));
    const hOn = (on / maxV) * plotH;
    const hBusy = (busy / maxV) * plotH;
    const g = s('g', null);
    g.appendChild(s('rect', { class: 'online', x: x.toFixed(2), y: (top + plotH - hOn).toFixed(2), width: Math.max(0.6, bw - gap).toFixed(2), height: hOn.toFixed(2) }));
    if (hBusy > 0) {
      g.appendChild(s('rect', { class: 'busy', x: x.toFixed(2), y: (top + plotH - hBusy).toFixed(2), width: Math.max(0.6, bw - gap).toFixed(2), height: hBusy.toFixed(2) }));
    }
    // hit area
    const hit = s('rect', { x: x.toFixed(2), y: top, width: Math.max(1, bw).toFixed(2), height: plotH, fill: 'transparent' });
    if (onHover) {
      hit.addEventListener('mouseenter', () => (show ? show(i) : onHover(p)));
    }
    g.appendChild(hit);
    svg.appendChild(g);
  });
  const cur = svg.querySelector('.cursor');
  if (cur) svg.appendChild(cur);
  for (const tk of xTicks(points, plotW)) {
    const x = left + tk.idx * bw + bw / 2;
    svg.appendChild(s('text', { x: x.toFixed(1), y: height - 5, 'text-anchor': tk.idx === 0 ? 'start' : tk.idx === n - 1 ? 'end' : 'middle' }, tk.label));
  }
  return svg;
}

// Line chart for one series, positioned by time. points: [{t, v}], v may be
// null. The line breaks where samples are missing (a gap of more than 2.5
// buckets), so an offline machine shows a gap, not a zero.
// integer: true for counts (busy runners): whole-number ticks only.
export function lineChart(container, points, { height = 140, max, fmt = v => v.toFixed(0), area = true, onHover, from, to, label, integer = false } = {}) {
  const width = Math.max(260, container.clientWidth || 400);
  const left = 34, right = 6, top = 8, bottom = 20;
  const plotW = width - left - right;
  const plotH = height - top - bottom;
  const svg = frame(width, height);
  const vals = points.map(p => p.v).filter(isNum);
  let maxV = isNum(max) ? Math.max(max, ...vals) : niceMax(Math.max(0.001, ...vals));
  let yTicks = 4;
  if (integer) {
    maxV = Math.max(1, Math.ceil(maxV));
    if (maxV <= 4) yTicks = maxV; else maxV = Math.ceil(maxV / 4) * 4;
  }
  yAxis(svg, maxV, left, top, plotH, width, integer ? v => String(Math.round(v)) : fmt, yTicks);
  const n = points.length;
  if (n === 0) return svg;
  const ts = points.map(p => Date.parse(p.t));
  const t0 = isNum(from) ? from : ts[0];
  const t1 = isNum(to) ? to : ts[n - 1];
  const span = Math.max(1, t1 - t0);
  const xAt = t => left + Math.max(0, Math.min(1, (t - t0) / span)) * plotW;
  const yAt = v => top + plotH - (Math.min(v, maxV) / maxV) * plotH;
  const steps = [];
  for (let i = 1; i < n; i++) steps.push(ts[i] - ts[i - 1]);
  steps.sort((a, b) => a - b);
  const step = steps.length ? steps[Math.floor(steps.length / 2)] : span;
  const segs = [];
  let cur = [];
  points.forEach((p, i) => {
    const gap = i > 0 && ts[i] - ts[i - 1] > step * 2.5;
    if (!isNum(p.v) || gap) { if (cur.length) segs.push(cur); cur = []; }
    if (isNum(p.v)) cur.push([xAt(ts[i]), yAt(p.v)]);
  });
  if (cur.length) segs.push(cur);
  const base = top + plotH;
  for (const a of segs) {
    if (area && a.length > 1) {
      const ad = `M${a[0][0].toFixed(1)} ${base} ` + a.map(([x, y]) => `L${x.toFixed(1)} ${y.toFixed(1)}`).join(' ') + ` L${a[a.length - 1][0].toFixed(1)} ${base} Z`;
      svg.appendChild(s('path', { class: 'area', d: ad }));
    }
    if (a.length === 1) {
      svg.appendChild(s('circle', { class: 'dot', cx: a[0][0].toFixed(1), cy: a[0][1].toFixed(1), r: 1.5 }));
    } else {
      svg.appendChild(s('path', { class: 'line', d: a.map(([x, y], i) => `${i ? 'L' : 'M'}${x.toFixed(1)} ${y.toFixed(1)}`).join(' ') }));
    }
  }
  if (onHover) {
    const w = Math.max(1, (step / span) * plotW);
    const show = keyNav(svg, n, {
      label, onPoint: i => onHover(points[i]),
      cursorAt: i => [xAt(ts[i]) - w / 2, top, w, plotH],
    });
    points.forEach((p, i) => {
      const hit = s('rect', { x: (xAt(ts[i]) - w / 2).toFixed(1), y: top, width: w.toFixed(1), height: plotH, fill: 'transparent' });
      hit.addEventListener('mouseenter', () => show(i));
      svg.appendChild(hit);
    });
  }
  const count = Math.max(2, Math.min(7, Math.floor(plotW / 120)));
  let prevT;
  for (let i = 0; i < count; i++) {
    const t = t0 + (span * i) / (count - 1);
    svg.appendChild(s('text', { x: xAt(t).toFixed(1), y: height - 5, 'text-anchor': i === 0 ? 'start' : i === count - 1 ? 'end' : 'middle' }, tickLabel(t, span, prevT)));
    prevT = t;
  }
  return svg;
}

// Trend sparkline for a table cell (issue #69): a fixed 0..max scale so rows
// compare, positioned by time over [from, to], with a baseline that stays
// drawn when there is no data. Gaps between points (hours without samples)
// break the line. Hover or keyboard focus (arrow keys, via keyNav) shows the
// point's value and time in one shared floating tip (role=status).
//   points  [{t, v}] oldest first, t an ISO time, v a number.
//   label   'CPU': names the measure in the tip and the accessible name.
//   fmt     v → text (default "42%"). step: bucket length in ms (1 h).
//   muted   draw the line in the offline grey (last-known data).
let sparkTip = null, sparkOwner = null;
function hideSparkTip() {
  if (sparkTip) sparkTip.hidden = true;
  sparkOwner = null;
}
function showSparkTip(owner, x, y, lines) {
  if (!sparkTip) {
    sparkTip = h('div', { class: 'spark-tip', role: 'status', hidden: true });
    document.body.appendChild(sparkTip);
    window.addEventListener('hashchange', hideSparkTip);
    window.addEventListener('scroll', hideSparkTip, true);
  }
  sparkOwner = owner;
  while (sparkTip.firstChild) sparkTip.removeChild(sparkTip.firstChild);
  lines.forEach((l, i) => sparkTip.appendChild(h('div', { class: i ? 'spark-tip-sub' : null }, l)));
  sparkTip.hidden = false;
  const vw = document.documentElement.clientWidth;
  const w = sparkTip.offsetWidth, ht = sparkTip.offsetHeight;
  sparkTip.style.left = `${Math.max(8, Math.min(vw - w - 8, x - w / 2))}px`;
  sparkTip.style.top = `${Math.max(8, y - ht - 8)}px`;
}

// key: a stable data-key (e.g. spark:<machine>:cpu) so kit/preserve.js
// keeps focus and the cursor across a background refresh.
export function sparkTrend(points, { width = 84, height = 22, max = 100, from, to, step = 3600 * 1000, label = '', fmt = v => `${Math.round(v)}%`, muted = false, key } = {}) {
  if (sparkOwner && !sparkOwner.isConnected) hideSparkTip();
  const svg = s('svg', { class: ['spark', 'trend', muted ? 'muted' : ''].join(' ').trim(), width, height, viewBox: `0 0 ${width} ${height}`, 'data-key': key });
  const base = height - 1.5;
  svg.appendChild(s('line', { class: 'base', x1: 0, x2: width, y1: base, y2: base }));
  const pts = (points || []).filter(p => isNum(p.v) && p.t);
  const t1 = isNum(to) ? to : Date.now();
  const t0 = isNum(from) ? from : t1 - 24 * 3600 * 1000;
  const span = Math.max(1, t1 - t0);
  if (!pts.length) {
    svg.setAttribute('role', 'img');
    svg.setAttribute('aria-label', `${label}: no samples in the last 24 hours`);
    return svg;
  }
  const ts = pts.map(p => Date.parse(p.t));
  // Each value covers [t, t + step); draw it at the bucket's middle.
  const xAt = t => 1 + Math.max(0, Math.min(1, (t + step / 2 - t0) / span)) * (width - 2);
  const yAt = v => base - (Math.max(0, Math.min(v, max)) / max) * (height - 3);
  let d = '';
  pts.forEach((p, i) => {
    const joined = i > 0 && ts[i] - ts[i - 1] <= step * 1.5;
    d += `${joined ? 'L' : 'M'}${xAt(ts[i]).toFixed(1)} ${yAt(p.v).toFixed(1)} `;
  });
  svg.appendChild(s('path', { class: 'line', d: d.trim() }));
  // Lone points (no neighbour within a bucket) get a dot so they show.
  pts.forEach((p, i) => {
    const prev = i > 0 && ts[i] - ts[i - 1] <= step * 1.5;
    const next = i < pts.length - 1 && ts[i + 1] - ts[i] <= step * 1.5;
    if (!prev && !next) svg.appendChild(s('circle', { class: 'dot', cx: xAt(ts[i]).toFixed(1), cy: yAt(p.v).toFixed(1), r: 1.3 }));
  });
  const vals = pts.map(p => p.v);
  const timeOf = t => new Date(t).toLocaleString('en-GB', { weekday: 'short', hour: '2-digit', minute: '2-digit', hour12: false });
  const tipAt = i => {
    const r = svg.getBoundingClientRect();
    showSparkTip(svg, r.left + (xAt(ts[i]) / width) * r.width, r.top, [`${label} ${fmt(pts[i].v)}`, `${timeOf(ts[i])}–${timeOf(ts[i] + step).slice(-5)} avg`]);
  };
  const cw = Math.max(2, (step / span) * (width - 2));
  const show = keyNav(svg, pts.length, {
    label: `${label}, last 24 hours: low ${fmt(Math.min(...vals))}, high ${fmt(Math.max(...vals))}`,
    onPoint: tipAt,
    cursorAt: i => [xAt(ts[i]) - 0.5, 0, 1, height],
  });
  pts.forEach((p, i) => {
    const hit = s('rect', { x: (xAt(ts[i]) - cw / 2).toFixed(1), y: 0, width: cw.toFixed(1), height, fill: 'transparent' });
    hit.addEventListener('mouseenter', () => show(i));
    svg.appendChild(hit);
  });
  const cur = svg.querySelector('.cursor');
  if (cur) svg.appendChild(cur);
  const reset = () => { if (cur) cur.setAttribute('width', 0); hideSparkTip(); };
  svg.addEventListener('mouseleave', () => { if (document.activeElement !== svg) reset(); });
  svg.addEventListener('blur', reset);
  svg.addEventListener('focus', () => { if (sparkOwner !== svg) show(pts.length - 1); });
  return svg;
}

// Charts register here so a window resize redraws only the charts, never the
// page. render(box) appends one SVG sized to the box.
const slots = new Set();
export function chartSlot(box, render) {
  // Prune charts from earlier renders (the page re-renders every 10-30 s and
  // a tab can stay open for days).
  for (const old of slots) if (!old.box.isConnected) slots.delete(old);
  const slot = { box, render };
  slots.add(slot);
  render(box);
  return box;
}
// Live chart count, for checking that old renders are pruned.
export function chartSlotCount() {
  return slots.size;
}

export function redrawCharts() {
  for (const slot of [...slots]) {
    if (!slot.box.isConnected) { slots.delete(slot); continue; }
    while (slot.box.firstChild) slot.box.removeChild(slot.box.firstChild);
    slot.render(slot.box);
  }
}

export function legend(items) {
  return h('span', { class: 'legend' }, items.map(([cls, label]) => h('span', null, h('i', { class: ['swatch', cls] }), label)));
}

// "View data" disclosure for a chart (audit D65): a button that shows or
// hides a scrollable table of the plotted values. cols: [{label, num, cell:
// row => text|Node}]. name is the chart's name: the table region is labelled
// "<name> data" and is in the tab order, so arrow keys scroll it. key (default
// name) lets kit/preserve.js keep it open and scrolled across refreshes.
// Returns { button, box }; put the box under the chart.
export function dataToggle(rows, cols, { label = 'View data', name = 'Chart', key } = {}) {
  const k = key || name;
  const box = h('div', {
    class: 'chart-data', hidden: true, 'data-disclosure-key': k,
    tabindex: '0', role: 'region', 'aria-label': `${name} data`,
  });
  const button = h('button', { type: 'button', class: 'btn small', 'aria-expanded': 'false', 'data-key': `${k}:toggle` }, label);
  const set = open => {
    if (open && !box.firstChild) {
      box.appendChild(h('table', { class: 't' },
        h('thead', null, h('tr', null, cols.map(c => h('th', { class: c.num ? 'num' : null, scope: 'col' }, c.label)))),
        h('tbody', null, rows.map(r => h('tr', null, cols.map(c => h('td', { class: c.num ? 'num' : null }, c.cell(r))))))));
    }
    box.hidden = !open;
    button.setAttribute('aria-expanded', String(open));
    button.textContent = open ? 'Hide data' : label;
  };
  button.addEventListener('click', () => set(box.hidden));
  box.show = () => set(true);
  return { button, box };
}
