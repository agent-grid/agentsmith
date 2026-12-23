// The Overview's daily queue time (SPEC.md §7, Overview.queue_trend): for
// windows of 14 days and more, one point per UTC day for the median, 95th
// and 99th percentile queue time, and that day's job count in a lane below.
// A day without jobs is a gap, never 0; days before job history starts are
// shaded "no job history".
//
//   trendSummary(days, jobs) → the line above the chart (whole-window
//                              median, 95th and 99th, the count, the
//                              slowest day)
//   trendChart(container, days, { historyStart, height }) → <svg>
//   trendData(days)          → { button, box }: the same numbers as a table
import { h, s, isNum, fmtDur, fmtNum } from './dom.js';
import { pctl } from './pctl.js';
import { dataToggle } from './charts.js';

export const TREND_SERIES = [
  { key: 'p99_s', cls: 'p99', label: 'p99' },
  { key: 'p95_s', cls: 'p95', label: 'p95' },
  { key: 'p50_s', cls: 'p50', label: 'Median' },
];

// "24 Nov" from "2026-11-24" (a UTC date, shown as that date everywhere).
export function dayWords(day) {
  const d = new Date(`${day}T00:00:00Z`);
  return d.toLocaleDateString('en-GB', { day: 'numeric', month: 'short', timeZone: 'UTC' });
}

// One tooltip line per day: "24 Nov (UTC) · 312 jobs · median 12s · p95
// 1m 40s · p99 4m 02s", or "no jobs" for a gap.
export function dayText(d) {
  const head = `${dayWords(d.day)} (UTC)${d.partial ? ', part of the day' : ''}`;
  if (!d.n) return `${head} · no jobs`;
  return `${head} · ${fmtNum(d.n)} job${d.n === 1 ? '' : 's'} · median ${fmtDur(d.p50_s)} · p95 ${fmtDur(d.p95_s)} · p99 ${fmtDur(d.p99_s)}`;
}

// The slowest day by its 95th percentile, among whole days with at least
// SLOWEST_MIN_JOBS jobs: today (still partial) or a day with a handful of
// jobs can't be it, since one long wait would make its 95th. null when no
// day qualifies.
export const SLOWEST_MIN_JOBS = 20;
export function slowestDay(days) {
  let best = null;
  for (const d of days) {
    if (d.partial || !(d.n >= SLOWEST_MIN_JOBS) || !isNum(d.p95_s)) continue;
    if (!best || d.p95_s > best.p95_s) best = d;
  }
  return best;
}

export function trendSummary(days, jobs) {
  const n = days.reduce((a, d) => a + (d.n || 0), 0);
  const slow = slowestDay(days);
  const sep = () => h('span', { class: 'sep', 'aria-hidden': 'true' }, '·');
  if (!n) return h('div', { class: 'chart-summary', 'data-scope': 'trend-summary' }, h('span', null, 'No fleet job started in this window.'));
  return h('div', { class: 'chart-summary', 'data-scope': 'trend-summary' },
    h('span', null, 'Median ', h('span', { class: 'mono' }, fmtDur(jobs && jobs.queue_p50_s))),
    sep(),
    h('span', null, pctl(95), ' ', h('span', { class: 'mono' }, fmtDur(jobs && jobs.queue_p95_s))),
    sep(),
    h('span', null, pctl(99), ' ', h('span', { class: 'mono' }, fmtDur(jobs && jobs.queue_p99_s))),
    sep(),
    h('span', null, 'over ', h('span', { class: 'mono' }, fmtNum(n)), ` started fleet job${n === 1 ? '' : 's'}`),
    slow ? [sep(), h('span', null, 'slowest day ', h('span', { class: 'mono' }, dayWords(slow.day)),
      ' (p95 ', h('span', { class: 'mono' }, fmtDur(slow.p95_s)), ')')] : null);
}

// The y axis is logarithmic: queue times span seconds (the median) to tens
// of minutes (the 99th), and a linear axis flattens the median onto zero.
// Ticks at 1s, 10s, 1m, 10m, 1h, 10h and 1d, then whole days (2d, 3d, 7d,
// 14d, 30d, 90d) as far as the data reaches: the top is never below the
// largest value, so no wait is clipped. A value under 1s sits on 1s.
export const LOG_TICKS = [1, 10, 60, 600, 3600, 36000, 86400, 2 * 86400, 3 * 86400, 7 * 86400, 14 * 86400, 30 * 86400, 90 * 86400];
export function logTop(v) {
  for (const x of LOG_TICKS) if (v <= x) return Math.max(x, 60);
  return Math.ceil(v / 86400) * 86400;
}

// "30s", "2m", "10h", "2d": axis labels, shorter than fmtDur's.
export function axisDur(sec) {
  if (sec < 60) return `${Math.round(sec)}s`;
  if (sec < 3600) return `${Math.round(sec / 60)}m`;
  if (sec < 86400) return `${Math.round(sec / 3600)}h`;
  return `${Math.round(sec / 86400)}d`;
}

export function trendChart(container, days, { historyStart = null, height = 236 } = {}) {
  const width = Math.max(280, container.clientWidth || 640);
  const left = 44, right = 8, top = 10, laneH = 30, gap = 22, bottom = 20;
  const plotW = width - left - right;
  const plotH = height - top - laneH - gap - bottom;
  const svg = s('svg', { class: 'chart queue-trend', width, height, viewBox: `0 0 ${width} ${height}`, role: 'img',
    'aria-label': `Queue time per UTC day on a log scale: median, p95 and p99, and fleet jobs per day, ${days.length} days` });
  const n = days.length;
  if (!n) return svg;
  const colW = plotW / n;
  const xAt = i => left + colW * (i + 0.5);
  const vals = days.flatMap(d => TREND_SERIES.map(sr => d[sr.key])).filter(isNum);
  const maxV = logTop(Math.max(1, ...vals));
  const lmax = Math.log10(maxV);
  // maxV is at least the largest value: nothing is clipped at the top.
  const yAt = v => top + plotH - (Math.log10(Math.max(v, 1)) / lmax) * plotH;

  // Days before job history starts: shaded, labelled once.
  if (historyStart) {
    const startDay = String(historyStart).slice(0, 10);
    const k = days.findIndex(d => d.day >= startDay);
    const before = k < 0 ? n : k;
    if (before > 0) {
      const w = colW * before;
      svg.appendChild(s('rect', { class: 'nohist', x: left.toFixed(1), y: top, width: w.toFixed(1), height: plotH + gap + laneH }));
      if (w > 90) {
        svg.appendChild(s('text', { class: 'nohist-label', x: (left + w / 2).toFixed(1), y: (top + plotH / 2).toFixed(1), 'text-anchor': 'middle' }, 'no job history'));
      }
    }
  }

  // Grid and y axis (durations, log scale), the top always labelled.
  const ticks = LOG_TICKS.filter(t => t <= maxV);
  if (ticks[ticks.length - 1] !== maxV) ticks.push(maxV);
  for (const v of ticks) {
    const y = yAt(v);
    svg.appendChild(s('line', { class: 'grid', x1: left, x2: width - right, y1: y.toFixed(1), y2: y.toFixed(1) }));
    svg.appendChild(s('text', { x: left - 6, y: (y + 3).toFixed(1), 'text-anchor': 'end' }, axisDur(v)));
  }

  // Lines, broken at every day without jobs (a gap, never 0), with a dot on
  // each day so a lone day between gaps still shows.
  for (const sr of TREND_SERIES) {
    let seg = [];
    const flush = () => {
      if (seg.length > 1) svg.appendChild(s('path', { class: `trend-line ${sr.cls}`, d: seg.map(([x, y], i) => `${i ? 'L' : 'M'}${x.toFixed(1)} ${y.toFixed(1)}`).join(' ') }));
      seg = [];
    };
    days.forEach((d, i) => {
      const v = d[sr.key];
      if (!isNum(v)) { flush(); return; }
      seg.push([xAt(i), yAt(v)]);
      svg.appendChild(s('circle', { class: `trend-dot ${sr.cls}`, cx: xAt(i).toFixed(1), cy: yAt(v).toFixed(1), r: sr.cls === 'p50' ? 2.5 : 2 }));
    });
    flush();
  }

  // Jobs per day: bars in the lane below, their own scale.
  const laneTop = top + plotH + gap;
  const maxN = Math.max(1, ...days.map(d => d.n || 0));
  svg.appendChild(s('text', { x: left - 6, y: (laneTop + 8).toFixed(1), 'text-anchor': 'end' }, fmtNum(maxN)));
  svg.appendChild(s('text', { class: 'lane-label', x: left + 2, y: (laneTop - 4).toFixed(1) }, 'fleet jobs per day · days in UTC'));
  svg.appendChild(s('line', { class: 'grid', x1: left, x2: width - right, y1: (laneTop + laneH).toFixed(1), y2: (laneTop + laneH).toFixed(1) }));
  days.forEach((d, i) => {
    if (!d.n) return;
    const bh = Math.max(1.5, (d.n / maxN) * laneH);
    const bw = Math.max(2, colW * 0.6);
    svg.appendChild(s('rect', { class: d.partial ? 'trend-n partial' : 'trend-n', x: (xAt(i) - bw / 2).toFixed(1), y: (laneTop + laneH - bh).toFixed(1), width: bw.toFixed(1), height: bh.toFixed(1) }));
  });

  // Date labels: at most one per 64 px, the last day always.
  const every = Math.max(1, Math.ceil(64 / colW));
  days.forEach((d, i) => {
    if ((n - 1 - i) % every !== 0) return;
    svg.appendChild(s('text', { x: xAt(i).toFixed(1), y: height - 5, 'text-anchor': i === n - 1 ? 'end' : 'middle' }, dayWords(d.day)));
  });

  // One hover target per day, its numbers in the tooltip.
  days.forEach((d, i) => {
    const hit = s('rect', { class: 'trend-hit', x: (left + colW * i).toFixed(1), y: top, width: colW.toFixed(1), height: plotH + gap + laneH, fill: 'transparent' });
    hit.appendChild(s('title', null, dayText(d)));
    svg.appendChild(hit);
  });
  return svg;
}

export function trendData(days) {
  return dataToggle(days.slice().reverse(), [
    { label: 'Day (UTC)', cell: d => `${dayWords(d.day)}${d.partial ? ' (part)' : ''}` },
    { label: 'Fleet jobs (n)', num: true, cell: d => fmtNum(d.n) },
    { label: 'Median', num: true, cell: d => (isNum(d.p50_s) ? fmtDur(d.p50_s) : '—') },
    { label: 'p95', num: true, cell: d => (isNum(d.p95_s) ? fmtDur(d.p95_s) : '—') },
    { label: 'p99', num: true, cell: d => (isNum(d.p99_s) ? fmtDur(d.p99_s) : '—') },
    { label: 'Fleet jobs started', num: true, cell: d => fmtNum(d.jobs_started) },
  ], { name: 'Queue time per day', key: 'queue-trend' });
}

// Days in the window before job history starts.
export function daysBeforeHistory(days, historyStart) {
  if (!historyStart) return 0;
  const startDay = String(historyStart).slice(0, 10);
  return days.filter(d => d.day < startDay).length;
}
