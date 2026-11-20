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

// Line chart for one series. points: [{t, v}], v may be null.
export function lineChart(container, points, { height = 140, max, fmt = v => v.toFixed(0), area = true, onHover } = {}) {
  const width = Math.max(260, container.clientWidth || 400);
  const left = 34, right = 6, top = 8, bottom = 20;
  const plotW = width - left - right;
  const plotH = height - top - bottom;
  const svg = frame(width, height);
  const vals = points.map(p => p.v).filter(isNum);
  const maxV = isNum(max) ? max : niceMax(Math.max(0.001, ...vals));
  yAxis(svg, maxV, left, top, plotH, width, fmt);
  const n = points.length;
  if (n === 0) return svg;
  const xAt = i => left + (n === 1 ? plotW / 2 : (i / (n - 1)) * plotW);
  const yAt = v => top + plotH - (Math.min(v, maxV) / maxV) * plotH;
  let d = '';
  let segStart = -1;
  const areas = [];
  let cur = [];
  points.forEach((p, i) => {
    if (isNum(p.v)) {
      d += `${segStart === -1 || !isNum(points[i - 1]?.v) ? 'M' : 'L'}${xAt(i).toFixed(1)} ${yAt(p.v).toFixed(1)} `;
      if (segStart === -1) segStart = i;
      cur.push([xAt(i), yAt(p.v)]);
    } else if (cur.length) {
      areas.push(cur); cur = [];
    }
  });
  if (cur.length) areas.push(cur);
  if (area) {
    for (const a of areas) {
      if (a.length < 2) continue;
      const base = top + plotH;
      const ad = `M${a[0][0].toFixed(1)} ${base} ` + a.map(([x, y]) => `L${x.toFixed(1)} ${y.toFixed(1)}`).join(' ') + ` L${a[a.length - 1][0].toFixed(1)} ${base} Z`;
      svg.appendChild(s('path', { class: 'area', d: ad }));
    }
  }
  svg.appendChild(s('path', { class: 'line', d: d.trim() }));
  if (onHover) {
    const step = n > 1 ? plotW / (n - 1) : plotW;
    points.forEach((p, i) => {
      const hit = s('rect', { x: (xAt(i) - step / 2).toFixed(1), y: top, width: Math.max(1, step).toFixed(1), height: plotH, fill: 'transparent' });
      hit.addEventListener('mouseenter', () => onHover(p));
      svg.appendChild(hit);
    });
  }
  for (const tk of xTicks(points, plotW, left)) {
    svg.appendChild(s('text', { x: xAt(tk.idx).toFixed(1), y: height - 5, 'text-anchor': tk.idx === 0 ? 'start' : tk.idx === n - 1 ? 'end' : 'middle' }, tk.label));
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

export function legend(items) {
  return h('span', { class: 'legend' }, items.map(([cls, label]) => h('span', null, h('i', { class: ['swatch', cls] }), label)));
}
