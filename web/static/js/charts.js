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

function tickLabel(t, spanMs) {
  const d = new Date(t);
  if (spanMs <= 36 * 3600 * 1000) {
    return d.toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit', hour12: false });
  }
  return d.toLocaleDateString('en-GB', { month: 'short', day: '2-digit' });
}

function xTicks(points, width, left) {
  const n = points.length;
  if (n < 2) return [];
  const t0 = Date.parse(points[0].t);
  const t1 = Date.parse(points[n - 1].t);
  const count = Math.max(2, Math.min(8, Math.floor(width / 120)));
  const out = [];
  for (let i = 0; i < count; i++) {
    const idx = Math.round((i / (count - 1)) * (n - 1));
    out.push({ idx, label: tickLabel(points[idx].t, t1 - t0) });
  }
  return out;
}

function frame(width, height) {
  return s('svg', { class: 'chart', width, height, viewBox: `0 0 ${width} ${height}`, role: 'img' });
}

function yAxis(svg, max, left, top, plotH, width, fmt) {
  for (let i = 0; i <= 4; i++) {
    const v = (max * i) / 4;
    const y = top + plotH - (plotH * i) / 4;
    svg.appendChild(s('line', { class: 'grid', x1: left, x2: width, y1: y.toFixed(1), y2: y.toFixed(1) }));
    svg.appendChild(s('text', { x: left - 6, y: (y + 3).toFixed(1), 'text-anchor': 'end' }, fmt(v)));
  }
}

// Stacked bars: busy runners drawn inside online runners per bucket.
// points: [{t, online_runners, busy_runners}]
export function utilBars(container, points, { height = 180, onHover } = {}) {
  const width = Math.max(320, container.clientWidth || 800);
  const left = 34, right = 4, top = 8, bottom = 20;
  const plotW = width - left - right;
  const plotH = height - top - bottom;
  const svg = frame(width, height);
  const maxV = niceMax(Math.max(1, ...points.map(p => Math.max(p.online_runners || 0, p.busy_runners || 0))));
  yAxis(svg, maxV, left, top, plotH, width, v => (Number.isInteger(v) ? String(v) : v.toFixed(1)));
  const n = points.length;
  if (n === 0) return svg;
  const bw = plotW / n;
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
      hit.addEventListener('mouseenter', () => onHover(p));
    }
    g.appendChild(hit);
    svg.appendChild(g);
  });
  for (const tk of xTicks(points, plotW, left)) {
    const x = left + tk.idx * bw + bw / 2;
    svg.appendChild(s('text', { x: x.toFixed(1), y: height - 5, 'text-anchor': tk.idx === 0 ? 'start' : tk.idx === n - 1 ? 'end' : 'middle' }, tk.label));
  }
  return svg;
}

// Line chart for one series, positioned by time. points: [{t, v}], v may be
// null. The line breaks where samples are missing (a gap of more than 2.5
// buckets), so an offline machine shows a gap, not a zero.
export function lineChart(container, points, { height = 140, max, fmt = v => v.toFixed(0), area = true, onHover, from, to } = {}) {
  const width = Math.max(260, container.clientWidth || 400);
  const left = 34, right = 6, top = 8, bottom = 20;
  const plotW = width - left - right;
  const plotH = height - top - bottom;
  const svg = frame(width, height);
  const vals = points.map(p => p.v).filter(isNum);
  const maxV = isNum(max) ? Math.max(max, ...vals) : niceMax(Math.max(0.001, ...vals));
  yAxis(svg, maxV, left, top, plotH, width, fmt);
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
    points.forEach((p, i) => {
      const hit = s('rect', { x: (xAt(ts[i]) - w / 2).toFixed(1), y: top, width: w.toFixed(1), height: plotH, fill: 'transparent' });
      hit.addEventListener('mouseenter', () => onHover(p));
      svg.appendChild(hit);
    });
  }
  const count = Math.max(2, Math.min(7, Math.floor(plotW / 120)));
  for (let i = 0; i < count; i++) {
    const t = t0 + (span * i) / (count - 1);
    svg.appendChild(s('text', { x: xAt(t).toFixed(1), y: height - 5, 'text-anchor': i === 0 ? 'start' : i === count - 1 ? 'end' : 'middle' }, tickLabel(t, span)));
  }
  return svg;
}

// Tiny sparkline (no axes). values: numbers or nulls, oldest first.
export function sparkline(values, { width = 84, height = 20, max = 100 } = {}) {
  const svg = s('svg', { class: 'spark', width, height, viewBox: `0 0 ${width} ${height}`, 'aria-hidden': 'true' });
  const n = (values || []).length;
  if (n < 2) return svg;
  let d = '';
  values.forEach((v, i) => {
    if (!isNum(v)) return;
    const x = (i / (n - 1)) * (width - 2) + 1;
    const y = height - 1 - (Math.min(v, max) / max) * (height - 2);
    d += `${d && isNum(values[i - 1]) ? 'L' : 'M'}${x.toFixed(1)} ${y.toFixed(1)} `;
  });
  svg.appendChild(s('path', { class: 'line', d: d.trim() }));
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
