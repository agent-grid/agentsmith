// Inline SVG charts built with DOM APIs. Sizes come from the container width at
// render time; the app re-renders on resize.
import { h, s, isNum } from './dom.js';
import { bareTime, clockRange, timeSlot } from './clock.js';
import { selectTime } from './chartselect.js';
import { queueTimeLane, queueTimeTip } from './queuetrend.js';

function niceMax(v) {
  if (!isNum(v) || v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  const n = v / p;
  const m = n <= 1 ? 1 : n <= 2 ? 2 : n <= 2.5 ? 2.5 : n <= 5 ? 5 : 10;
  return m * p;
}

// Short spans show clock times; the first tick and the first tick of each new
// day also carry the date, so an overnight range is never ambiguous. Bare
// local times: the page says the zone once by the axis (clock.js zoneCaption).
function tickLabel(t, spanMs, prevT, spacing = spanMs) {
  const d = new Date(t);
  if (spanMs <= 36 * 3600 * 1000 || spacing < 86400e3) {
    const time = bareTime(t, spanMs < 10 * 60e3);
    const newDay = prevT === undefined || new Date(prevT).toDateString() !== d.toDateString();
    return newDay ? `${d.toLocaleDateString('en-GB', { day: '2-digit', month: 'short' })} ${time}` : time;
  }
  return d.toLocaleDateString('en-GB', { month: 'short', day: '2-digit' });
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
    if (e.defaultPrevented || svg.getAttribute('data-selecting') != null) return;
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

// Whole-runner y ticks from 0 to max (max ≥ 1): every runner up to 6, then
// at most 6 ticks on a round step, preferring one that divides max. max is
// always the top tick; a multiple too close to it to label apart is dropped.
export function wholeTicks(max) {
  const top = Math.max(1, Math.ceil(max));
  let step = 1;
  if (top > 6) {
    const fits = [2, 3, 4, 5, 6, 8, 10, 20, 25, 50, 100, 200, 250, 500].filter(k => top / k <= 5);
    const least = fits[0] || Math.ceil(top / 5);
    step = fits.find(k => k <= least * 2 && top % k === 0) || least;
  }
  const out = [];
  for (let v = 0; v < top; v += step) if (v === 0 || top - v >= step * 0.75) out.push(v);
  out.push(top);
  return out;
}

// Runner-series facts for the Overview summary line. points: OverviewPt[]
// where online_runners and busy_runners are null for buckets without data.
//   busyPct  share of buckets with data in which a runner was busy (null
//            when no bucket has data); buckets without data are left out
//   peak     highest busy average rounded up: a lower bound on runners busy
//            at once (an average above k means k + 1 were busy at some time)
//   noDataS  seconds of the window without data; stepS: the bucket length
//   rebuiltS seconds known only from job records (from_jobs), in none of
//            the above
export function runnerSummary(points, stepS, end) {
  const has = (points || []).filter(p => isNum(p.busy_runners));
  const busy = has.filter(p => p.busy_runners > 0).length;
  const maxBusy = has.reduce((a, p) => Math.max(a, p.busy_runners), 0);
  return {
    buckets: has.length,
    busyPct: has.length ? (100 * busy) / has.length : null,
    peak: Math.max(0, Math.ceil(maxBusy - 1e-6)),
    maxOnline: has.reduce((a, p) => Math.max(a, isNum(p.online_runners) ? p.online_runners : 0), 0),
    noDataS: secondsOf(points, p => !isNum(p.busy_runners) && !isNum(rebuilt(p, 'busy_runners')), stepS, end),
    rebuiltS: secondsOf(points, p => isNum(rebuilt(p, 'busy_runners')), stepS, end),
  };
}

// A count worked out from job records, in a bucket from before the kept
// measurements (OverviewPt.from_jobs): an estimate, never drawn as a reading.
export const rebuilt = (p, key) => (p.from_jobs ? p.from_jobs[key] : null);

// Both ends can be clipped on clock-aligned buckets.
function secondsOf(points, counts, stepS, end) {
  return (points || []).reduce((sum, p, i) => {
    if (!counts(p)) return sum;
    const to = end && points[i + 1] ? Date.parse(points[i + 1].t) : end;
    return sum + (isNum(to) ? (to - Date.parse(p.t)) / 1000 : stepS);
  }, 0);
}

// Waiting-job facts for the Overview summary line, from queue samples.
// points: OverviewPt[] where waiting_jobs is null for buckets no queue
// sample covers (before recording began: never filled in).
//   buckets   buckets with queue data
//   waitedPct share of those in which a job waited (null without any)
//   longestS  the longest wait seen (null without any)
//   peak      most jobs waiting at once
//   noDataS   seconds of the window without queue data
export function waitingSummary(points, stepS, end) {
  const has = (points || []).filter(p => isNum(p.waiting_jobs));
  const waited = has.filter(p => p.waiting_jobs > 0);
  return {
    buckets: has.length,
    waitedPct: has.length ? (100 * waited.length) / has.length : null,
    longestS: waited.length ? waited.reduce((a, p) => Math.max(a, isNum(p.waiting_oldest_s) ? p.waiting_oldest_s : 0), 0) : null,
    peak: has.reduce((a, p) => Math.max(a, p.waiting_jobs), 0),
    noDataS: secondsOf(points, p => !isNum(p.waiting_jobs) && !isNum(rebuilt(p, 'waiting_jobs')), stepS, end),
    rebuiltS: secondsOf(points, p => isNum(rebuilt(p, 'waiting_jobs')), stepS, end),
  };
}

// Whether the Runners chart has anything to draw: fleet runner or CPU
// samples, or jobs running outside the fleet. A dashboard whose only jobs
// ran on a provider (no machines yet) still gets the chart.
export function runnerChartHasData(points) {
  return (points || []).some(p => isNum(p.online_runners) || isNum(p.cpu_pct) || p.outside_busy_runners > 0 || isNum(p.waiting_jobs) || !!p.from_jobs);
}

let hatchSeq = 0;

// Runner states over time (Overview), one bucket per point:
//   no data  online_runners/busy_runners null: a hatched band, labelled
//            "No data" where it is wide enough; never drawn as zero
//   rebuilt  no reading, but from_jobs.busy_runners: a pale busy area with
//            a dashed top and no online area, labelled "From job records"
//   idle     sampled, none busy: the baseline is drawn
//   busy     the busy-runner area over the online-runner area
//   outside  outside_busy_runners, jobs running outside the fleet, as a
//            separate dashed line wherever it is a number
//   waiting  with waiting: true, a lane under the plot on the same time
//            axis: one bar per bucket in which jobs waited, its height the
//            most jobs waiting at once (own scale, its top labelled);
//            hatched where no queue sample covers the bucket, never 0;
//            pale where from_jobs.waiting_jobs stands in for the samples
// points: OverviewPt[] oldest first; stepMs: the bucket length; max: the
// fleet's runner count (the y axis tops out at it, in whole runners).
// tip(p) → [line, sub] for the hover and keyboard tip; label names the chart.
export function runnerStates(container, points, { height = 170, stepMs, max = 1, tip, label, yLabel, waiting = false, waitingNow = null, filtered = false, endMs, queueTimes, live = !endMs, onSelect } = {}) {
  if (sparkOwner && !sparkOwner.isConnected) hideSparkTip();
  const width = Math.max(320, container.clientWidth || 800);
  const left = 34, right = 6, top = yLabel ? 20 : 8, bottom = 20;
  const laneH = waiting ? 36 : 0, laneGap = waiting ? 22 : 0;
  const plotW = width - left - right;
  const timeH = queueTimes ? 84 : 0, timeGap = queueTimes ? 30 : 0;
  const plotH = height - top - bottom - laneH - laneGap;
  height += timeH + timeGap;
  const svg = frame(width, height);
  svg.classList.add('runner-states');
  const ticks = wholeTicks(max);
  const maxV = ticks[ticks.length - 1];
  const base = top + plotH;
  const yAt = v => base - (Math.max(0, Math.min(v, maxV)) / maxV) * plotH;
  for (const v of ticks) {
    const y = yAt(v);
    svg.appendChild(s('line', { class: 'grid', x1: left, x2: width - right, y1: y.toFixed(1), y2: y.toFixed(1) }));
    svg.appendChild(s('text', { x: left - 6, y: (y + 3).toFixed(1), 'text-anchor': 'end' }, String(v)));
  }
  if (yLabel) svg.appendChild(s('text', { class: 'axis-label', x: 0, y: 10 }, yLabel));
  const n = points.length;
  if (n === 0) return svg;
  const edges = points.map(p => Math.floor(Date.parse(p.t) / 1000) * 1000);
  const t0 = edges[0], end = endMs || t0 + n * stepMs;
  edges.push(end);
  const span = end - t0;
  const x = t => left + plotW * (t - t0) / span;
  const xAt = i => x(edges[i]);
  const widthAt = i => xAt(i + 1) - xAt(i);
  const kind = p => (isNum(p.online_runners) && isNum(p.busy_runners) ? 'known' : isNum(rebuilt(p, 'busy_runners')) ? 'rebuilt' : 'none');

  // Runs of consecutive buckets with, without and with rebuilt data.
  const runs = [];
  points.forEach((p, i) => {
    const k = kind(p);
    const last = runs[runs.length - 1];
    if (last && last.kind === k) last.end = i + 1;
    else runs.push({ kind: k, start: i, end: i + 1 });
  });

  const id = `hatch-${++hatchSeq}`;
  const pat = s('pattern', { id, class: 'hatch', patternUnits: 'userSpaceOnUse', width: 6, height: 6, patternTransform: 'rotate(45)' });
  pat.appendChild(s('line', { x1: 0, y1: 0, x2: 0, y2: 6 }));
  // Idle runners that can't take the waiting jobs: hatched in the queued
  // colour over the online band, so it no longer reads as spare capacity.
  const cantId = `cant-${hatchSeq}`;
  const cantPat = s('pattern', { id: cantId, class: 'cant-hatch', patternUnits: 'userSpaceOnUse', width: 5, height: 5, patternTransform: 'rotate(-45)' });
  cantPat.appendChild(s('line', { x1: 0, y1: 0, x2: 0, y2: 5 }));
  svg.appendChild(s('defs', null, pat, cantPat));

  const stepPath = (run, val) => {
    let d = `M${xAt(run.start).toFixed(1)} ${base}`;
    for (let i = run.start; i < run.end; i++) {
      const y = yAt(val(points[i])).toFixed(1);
      d += ` L${xAt(i).toFixed(1)} ${y} L${xAt(i + 1).toFixed(1)} ${y}`;
    }
    return `${d} L${xAt(run.end).toFixed(1)} ${base} Z`;
  };
  let labelEnd = 0;
  for (const run of runs) {
    const x0 = xAt(run.start), x1 = xAt(run.end);
    if (run.kind === 'rebuilt') {
      const g = s('g', { class: 'rebuilt-run' });
      g.appendChild(s('path', { class: 'busy rebuilt', d: stepPath(run, p => p.from_jobs.busy_runners) }));
      g.appendChild(s('line', { class: 'baseline', x1: x0.toFixed(1), x2: x1.toFixed(1), y1: base - 0.75, y2: base - 0.75 }));
      if (x1 - x0 >= 100) g.appendChild(s('text', { class: 'nodata-label', x: ((x0 + x1) / 2).toFixed(1), y: top + 12, 'text-anchor': 'middle' }, 'From job records'));
      svg.appendChild(g);
      continue;
    }
    if (run.kind === 'none') {
      const g = s('g', { class: 'nodata' });
      g.appendChild(s('rect', { class: 'nodata-fill', x: x0.toFixed(1), y: top, width: (x1 - x0).toFixed(1), height: plotH }));
      g.appendChild(s('rect', { x: x0.toFixed(1), y: top, width: (x1 - x0).toFixed(1), height: plotH, fill: `url(#${id})` }));
      // Label inside a wide band; above a narrow one, in the top margin,
      // unless it would run into the y label or an earlier label.
      const mid = (x0 + x1) / 2;
      if (x1 - x0 >= 52) {
        g.appendChild(s('text', { class: 'nodata-label', x: mid.toFixed(1), y: (top + plotH / 2 + 3).toFixed(1), 'text-anchor': 'middle' }, 'No data'));
      } else if (top >= 16 && mid - 22 > Math.max(left + 40, labelEnd) && mid + 22 < width - right) {
        g.appendChild(s('text', { class: 'nodata-label above', x: mid.toFixed(1), y: top - 5, 'text-anchor': 'middle' }, 'No data'));
        labelEnd = mid + 26;
      }
      svg.appendChild(g);
      continue;
    }
    svg.appendChild(s('path', { class: 'online', d: stepPath(run, p => p.online_runners) }));
    svg.appendChild(s('path', { class: 'busy', d: stepPath(run, p => Math.min(p.busy_runners, p.online_runners || p.busy_runners)) }));
    if (waiting) {
      for (let i = run.start; i < run.end; i++) {
        const p = points[i];
        // A runner band, fleet-wide under a project filter: idle_cant_take
        // is > 0 only while some self-hosted job waits. Filtered, it is drawn
        // only where the filter's lane shows waits, so another repo's queue
        // never hatches the band above an empty lane.
        if (!(p.idle_cant_take > 0) || (filtered && !(p.waiting_jobs > 0))) continue;
        const lo = Math.min(p.busy_runners, p.online_runners), hi = Math.min(lo + p.idle_cant_take, p.online_runners);
        if (hi <= lo) continue;
        svg.appendChild(s('rect', { class: 'cant', x: xAt(i).toFixed(2), y: yAt(hi).toFixed(1), width: widthAt(i).toFixed(2), height: (yAt(lo) - yAt(hi)).toFixed(1), fill: `url(#${cantId})` }));
      }
    }
    // Idle reads as a visible baseline wherever there is data.
    svg.appendChild(s('line', { class: 'baseline', x1: x0.toFixed(1), x2: x1.toFixed(1), y1: base - 0.75, y2: base - 0.75 }));
  }

  // Outside-fleet busy runners: a dashed step line, independent of fleet data.
  let od = '';
  points.forEach((p, i) => {
    if (!isNum(p.outside_busy_runners)) { od += ' '; return; }
    const y = yAt(p.outside_busy_runners).toFixed(1);
    const moveTo = i === 0 || !isNum(points[i - 1].outside_busy_runners);
    od += `${moveTo ? 'M' : 'L'}${xAt(i).toFixed(1)} ${y} L${xAt(i + 1).toFixed(1)} ${y} `;
  });
  if (od.trim()) svg.appendChild(s('path', { class: 'outside', d: od.trim().replace(/\s+/g, ' ') }));

  if (waiting) waitingLane(svg, points, { xAt, widthAt, left, right, width, laneTop: base + laneGap, laneH, hatch: id, waitingNow, live });
  if (queueTimes) queueTimeLane(svg, queueTimes, { left, right: width - right, top: height - bottom - timeH, height: timeH, x, end });

  // A short zoom into archived hours can have finer queue times than
  // runner data. Every visible interval must be reachable from any lane.
  const bounds = queueTimes ? [...new Set([...edges, ...queueTimes.map(q => Date.parse(q.t))])].sort((a, b) => a - b) : edges;
  const countX = bounds.length - 1;
  const hitX = i => x(bounds[i]);
  const hitWidth = i => hitX(i + 1) - hitX(i);
  const tipAt = i => {
    if (!tip) return;
    const r = svg.getBoundingClientRect();
    const j = edges.findLastIndex(t => t <= bounds[i]);
    const [line, sub] = tip(points[j]);
    const times = timeSlot(edges[j], edges[j + 1]);
    const queue = queueTimes ? queueTimeTip(queueTimes, bounds[i], end) : [];
    showSparkTip(svg, r.left + ((hitX(i) + hitWidth(i) / 2) / width) * r.width, r.top + (top / height) * r.height,
      [line, times, ...(sub ? [sub] : []), ...queue]);
  };
  const hitH = height - top - bottom;
  let cur;
  const reset = () => { if (cur) cur.setAttribute('width', 0); hideSparkTip(); };
  if (onSelect && countX > 1) {
    label += '. Shift plus Left or Right selects a range. Enter zooms. Escape cancels';
    svg.setAttribute('data-key', 'runners-chart');
    selectTime(svg, {
      left, top, width: plotW, height: hitH, start: t0, end, edges: bounds, minSpan: 10000, select: onSelect, reset,
      preview(x, text) {
        if (cur) cur.setAttribute('width', 0);
        const p = new DOMPoint(x, top).matrixTransform(svg.getScreenCTM());
        showSparkTip(svg, p.x, p.y, [text]);
      },
    });
  }
  const show = keyNav(svg, countX, { label, onPoint: tipAt, cursorAt: i => [hitX(i), top, hitWidth(i), hitH] });
  for (let i = 0; i < countX; i++) {
    const hit = s('rect', { x: hitX(i).toFixed(2), y: top, width: hitWidth(i).toFixed(2), height: hitH, fill: 'transparent' });
    hit.addEventListener('mouseenter', () => { if (svg.getAttribute('data-selecting') == null) show(i); });
    svg.appendChild(hit);
  }
  cur = svg.querySelector('.cursor');
  if (cur) svg.appendChild(cur);
  svg.addEventListener('mouseleave', () => { if (document.activeElement !== svg) reset(); });
  svg.addEventListener('blur', reset);

  const count = Math.max(2, Math.min(8, Math.floor(plotW / 120)));
  let prevT;
  for (let k = 0; k < count; k++) {
    const t = t0 + (span * k) / (count - 1);
    const x = left + (plotW * k) / (count - 1);
    svg.appendChild(s('text', { x: x.toFixed(1), y: height - 5, 'text-anchor': k === 0 ? 'start' : k === count - 1 ? 'end' : 'middle' }, tickLabel(t, span, prevT, span / (count - 1))));
    prevT = t;
  }
  return svg;
}

// The waiting lane of runnerStates: its own 0..peak scale, bars where jobs
// waited, a baseline where none did, hatching where there is no data.
// waitingNow: the live waiting count (the Waiting card's), never a bucket's
// peak: the last bucket may hold 6 at its start and 0 now.
function waitingLane(svg, points, { xAt, widthAt, left, right, width, laneTop, laneH, hatch, waitingNow, live }) {
  const laneBase = laneTop + laneH;
  const count = p => (isNum(p.waiting_jobs) ? p.waiting_jobs : rebuilt(p, 'waiting_jobs'));
  const peak = Math.max(1, ...points.map(p => count(p) || 0));
  const g = s('g', { class: 'waiting-lane' });
  g.appendChild(s('text', { x: left - 6, y: (laneTop + 7).toFixed(1), 'text-anchor': 'end' }, points.some(p => p.waiting_jobs === peak) || !points.some(p => rebuilt(p, 'waiting_jobs') === peak) ? String(peak) : `≈ ${peak}`));
  g.appendChild(s('text', { x: left - 6, y: (laneBase + 3).toFixed(1), 'text-anchor': 'end' }, '0'));
  // Its own axis, named so 0–peak is not read as runners.
  g.appendChild(s('text', { class: 'axis-label', x: left, y: (laneTop - 4).toFixed(1) }, 'Waiting jobs'));
  if (waitingNow) {
    g.appendChild(s('text', { class: 'lane-now', x: width - right, y: (laneTop - 4).toFixed(1), 'text-anchor': 'end' }, `${waitingNow} waiting now`));
  }
  // Runs without data are hatched like the plot's, labelled where wide.
  let start = -1;
  const flush = end => {
    if (start < 0) return;
    const x0 = xAt(start), x1 = xAt(end);
    g.appendChild(s('rect', { class: 'nodata-fill', x: x0.toFixed(1), y: laneTop, width: (x1 - x0).toFixed(1), height: laneH }));
    g.appendChild(s('rect', { x: x0.toFixed(1), y: laneTop, width: (x1 - x0).toFixed(1), height: laneH, fill: `url(#${hatch})` }));
    if (x1 - x0 >= 52) g.appendChild(s('text', { class: 'nodata-label', x: ((x0 + x1) / 2).toFixed(1), y: (laneTop + laneH / 2 + 3).toFixed(1), 'text-anchor': 'middle' }, 'No data'));
    start = -1;
  };
  points.forEach((p, i) => {
    const n = count(p), pale = isNum(p.waiting_jobs) ? '' : ' rebuilt';
    if (!isNum(n)) { if (start < 0) start = i; return; }
    flush(i);
    g.appendChild(s('line', { class: 'baseline', x1: xAt(i).toFixed(1), x2: xAt(i + 1).toFixed(1), y1: laneBase - 0.75, y2: laneBase - 0.75 }));
    if (n > 0) {
      const hgt = Math.max(3, (laneH * n) / peak);
      const bw = widthAt(i), pad = bw > 4 ? 0.5 : 0;
      // The last bucket is now: at least 4 px wide, against the right edge.
      const now = live && i === points.length - 1;
      const w = now ? Math.max(4, bw - 2 * pad) : Math.max(1, bw - 2 * pad);
      const x = now ? xAt(i + 1) - pad - w : xAt(i) + pad;
      g.appendChild(s('rect', { class: now ? 'waiting now' : `waiting${pale}`, x: x.toFixed(2), y: (laneBase - hgt).toFixed(1), width: w.toFixed(2), height: hgt.toFixed(1) }));
    }
  });
  flush(points.length);
  g.appendChild(s('line', { class: 'grid', x1: left, x2: width - right, y1: laneTop, y2: laneTop }));
  svg.appendChild(g);
}

// Line chart for one series, positioned by time. points: [{t, v}], v may be
// null. The line breaks where samples are missing (a gap of more than 2.5
// buckets), so an offline machine shows a gap, not a zero.
// integer: true for counts (busy runners): whole-number ticks only.
// peak: true also draws each point's max above v: a max line, and the gap
// between the two shaded (instead of the area under v). Where max equals v
// the line covers it and nothing else shows.
// more: further series as plain lines on the same scale, [{key, cls}]: the
// point's field and the line's class. Each breaks at its own missing values.
export function lineChart(container, points, { height = 140, max, fmt = v => v.toFixed(0), area = true, onHover, from, to, label, integer = false, peak = false, more = [] } = {}) {
  const width = Math.max(260, container.clientWidth || 400);
  const left = 34, right = 6, top = 8, bottom = 20;
  const plotW = width - left - right;
  const plotH = height - top - bottom;
  const svg = frame(width, height);
  const vals = points.flatMap(p => (peak ? [p.v, p.max] : [p.v, ...more.map(m => p[m.key])])).filter(isNum);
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
  // The runs of points that have the field, without a gap in time.
  const runs = key => {
    const segs = [];
    let cur = [];
    points.forEach((p, i) => {
      const v = p[key], gap = i > 0 && ts[i] - ts[i - 1] > step * 2.5;
      if (!isNum(v) || gap) { if (cur.length) segs.push(cur); cur = []; }
      if (isNum(v)) cur.push([xAt(ts[i]), yAt(v), peak && isNum(p.max) ? yAt(Math.max(v, p.max)) : yAt(v)]);
    });
    if (cur.length) segs.push(cur);
    return segs;
  };
  const segs = runs('v');
  const base = top + plotH;
  const path = (a, k) => a.map((pt, i) => `${i ? 'L' : 'M'}${pt[0].toFixed(1)} ${pt[k].toFixed(1)}`).join(' ');
  for (const a of segs) {
    if (peak) {
      if (a.length === 1) {
        svg.appendChild(s('circle', { class: 'peak-dot', cx: a[0][0].toFixed(1), cy: a[0][2].toFixed(1), r: 1.5 }));
      } else {
        const back = a.slice().reverse().map(([x, y]) => `L${x.toFixed(1)} ${y.toFixed(1)}`).join(' ');
        svg.appendChild(s('path', { class: 'peak-band', d: `${path(a, 2)} ${back} Z` }));
        svg.appendChild(s('path', { class: 'peak-line', d: path(a, 2) }));
      }
    } else if (area && a.length > 1) {
      const ad = `M${a[0][0].toFixed(1)} ${base} ` + a.map(([x, y]) => `L${x.toFixed(1)} ${y.toFixed(1)}`).join(' ') + ` L${a[a.length - 1][0].toFixed(1)} ${base} Z`;
      svg.appendChild(s('path', { class: 'area', d: ad }));
    }
    if (a.length === 1) {
      svg.appendChild(s('circle', { class: 'dot', cx: a[0][0].toFixed(1), cy: a[0][1].toFixed(1), r: 1.5 }));
    } else {
      svg.appendChild(s('path', { class: 'line', d: a.map(([x, y], i) => `${i ? 'L' : 'M'}${x.toFixed(1)} ${y.toFixed(1)}`).join(' ') }));
    }
  }
  for (const m of more) {
    for (const a of runs(m.key)) {
      svg.appendChild(a.length === 1
        ? s('circle', { class: `${m.cls} lone`, cx: a[0][0].toFixed(1), cy: a[0][1].toFixed(1), r: 1.5 })
        : s('path', { class: m.cls, d: path(a, 1) }));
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
export function hideSparkTip() {
  if (sparkTip) sparkTip.hidden = true;
  sparkOwner = null;
}
function showSparkTip(owner, x, y, lines) {
  if (owner.closest?.('main[aria-busy]')) return;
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
  const dayOf = t => new Date(t).toLocaleDateString('en-GB', { weekday: 'short' });
  const tipAt = i => {
    const r = svg.getBoundingClientRect();
    showSparkTip(svg, r.left + (xAt(ts[i]) / width) * r.width, r.top, [`${label} ${fmt(pts[i].v)}`, `${dayOf(ts[i])} ${clockRange(ts[i], ts[i] + step)} avg`]);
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
export function dataToggle(rows, cols, { label = 'View data', name = 'Chart', key, before } = {}) {
  const k = key || name;
  const box = h('div', {
    class: 'chart-data', hidden: true, 'data-disclosure-key': k,
    tabindex: '0', role: 'region', 'aria-label': `${name} data`,
  });
  const button = h('button', { type: 'button', class: 'btn small', 'aria-expanded': 'false', 'data-key': `${k}:toggle` }, label);
  // Lanes with different bucket widths need separate rows. Keep them
  // together behind the same button, and build the tables only on demand.
  const table = (items, columns, caption) => h('table', { class: 't' },
    caption ? h('caption', null, caption) : null,
    h('thead', null, h('tr', null, columns.map(c => h('th', { class: c.num ? 'num' : null, scope: 'col' }, c.label)))),
    h('tbody', null, items.map(r => h('tr', null, columns.map(c => h('td', { class: c.num ? 'num' : null }, c.cell(r)))))));
  const set = open => {
    if (open && !box.firstChild) {
      if (before) box.appendChild(table(before.rows, before.cols, before.name));
      box.appendChild(table(rows, cols, before ? name : null));
    }
    box.hidden = !open;
    button.setAttribute('aria-expanded', String(open));
    button.textContent = open ? 'Hide data' : label;
  };
  button.addEventListener('click', () => set(box.hidden));
  box.show = () => set(true);
  return { button, box };
}

// A bar with a rounded top, squared on the baseline.
function barPath(x, y, w, hgt) {
  const r = Math.min(2, w / 2, hgt);
  return `M${x.toFixed(1)} ${(y + hgt).toFixed(1)}V${(y + r).toFixed(1)}Q${x.toFixed(1)} ${y.toFixed(1)} ${(x + r).toFixed(1)} ${y.toFixed(1)}`
    + `H${(x + w - r).toFixed(1)}Q${(x + w).toFixed(1)} ${y.toFixed(1)} ${(x + w).toFixed(1)} ${(y + r).toFixed(1)}V${(y + hgt).toFixed(1)}Z`;
}

// Grouped bars over categories on one y scale (issue #302). cats: x labels;
// series: [{cls, values}] (a value may be null: no bar). refX: {at, text},
// a dashed reference line at a fractional category position (category i is
// centred on i), labelled. faded[i]: draw category i's bars faded (a
// partial period; the caller marks it in words too). onHover(i) gets the
// category for the tip line.
export function barChart(container, cats, series, { height = 150, yFmt = v => String(Math.round(v)), label, onHover, refX, faded = [] } = {}) {
  const width = Math.max(260, container.clientWidth || 400);
  const left = 34, right = 6, top = refX ? 18 : 8, bottom = 20;
  const plotW = width - left - right, plotH = height - top - bottom;
  const svg = frame(width, height);
  const vals = series.flatMap(sr => sr.values).filter(isNum);
  const maxV = niceMax(Math.max(0.001, ...vals));
  // Round ticks: a top of 2 × 10^k splits in four, any other (1, 2.5, 5)
  // in five (10 → 2s, 250 → 50s).
  const m = Math.round(maxV / Math.pow(10, Math.floor(Math.log10(maxV))) * 10) / 10;
  yAxis(svg, maxV, left, top, plotH, width, yFmt, m === 2 ? 4 : 5);
  const n = cats.length;
  if (!n) return svg;
  const bw = plotW / n;
  const gap = bw >= 6 ? 2 : 0;
  const inner = Math.max(1, (bw - gap * (series.length + 1)) / series.length);
  const base = top + plotH;
  series.forEach((sr, k) => sr.values.forEach((v, i) => {
    if (!isNum(v) || v <= 0) return;
    const hgt = Math.max(1, (Math.min(v, maxV) / maxV) * plotH);
    svg.appendChild(s('path', { class: `bar ${sr.cls}${faded[i] ? ' faded' : ''}`, d: barPath(left + i * bw + gap + k * (inner + gap), base - hgt, inner, hgt) }));
  }));
  // x labels: as many as fit without touching.
  const longest = Math.max(...cats.map(c => String(c).length));
  const every = Math.max(1, Math.ceil((longest * 6 + 8) / bw));
  cats.forEach((c, i) => {
    if (i % every) return;
    svg.appendChild(s('text', { x: (left + (i + 0.5) * bw).toFixed(1), y: height - 5, 'text-anchor': 'middle' }, String(c)));
  });
  if (refX && isNum(refX.at)) {
    const x = left + (Math.max(0, Math.min(n - 1, refX.at)) + 0.5) * bw;
    svg.appendChild(s('line', { class: 'ref', x1: x.toFixed(1), x2: x.toFixed(1), y1: top - 4, y2: base }));
    const anchor = x > left + plotW * 0.7 ? 'end' : 'start';
    svg.appendChild(s('text', { class: 'ref-label', x: (x + (anchor === 'end' ? -4 : 4)).toFixed(1), y: top - 6, 'text-anchor': anchor }, refX.text));
  }
  if (onHover) {
    const show = keyNav(svg, n, { label, onPoint: onHover, cursorAt: i => [left + i * bw, top, bw, plotH] });
    cats.forEach((c, i) => {
      const hit = s('rect', { x: (left + i * bw).toFixed(1), y: top, width: bw.toFixed(1), height: plotH, fill: 'transparent' });
      hit.addEventListener('mouseenter', () => show(i));
      svg.appendChild(hit);
    });
  }
  return svg;
}

// Heatmap of rows × cols on one sequential hue (issue #302): a cell's
// opacity rises with its value from a faint floor; 0 shows the empty track;
// null (no data) is a dashed outline with no fill.
// The columns fill the container's width; rows are as tall as a column is
// wide (14–22 px), so cells stay near square.
// rows/cols: labels; grid[r][c]: numbers. onHover(r, c) for the tip line.
export function heatmap(container, grid, { rows, cols, label, onHover, colEvery = 3 } = {}) {
  const width = Math.max(260, container.clientWidth || 400);
  const left = 34, right = 6, top = 4, bottom = 18;
  const plotW = width - left - right;
  const cw = plotW / cols.length;
  const cellH = Math.max(14, Math.min(22, cw));
  const height = top + rows.length * cellH + bottom;
  const svg = frame(width, height);
  const maxV = Math.max(0, ...grid.flat().filter(isNum));
  rows.forEach((r, i) => svg.appendChild(s('text', { x: left - 6, y: (top + i * cellH + cellH / 2 + 3).toFixed(1), 'text-anchor': 'end' }, r)));
  cols.forEach((c, j) => {
    if (j % colEvery) return;
    svg.appendChild(s('text', { x: (left + j * cw).toFixed(1), y: height - 5, 'text-anchor': 'start' }, c));
  });
  grid.forEach((row, i) => row.forEach((v, j) => {
    const on = isNum(v) && v > 0 && maxV > 0;
    svg.appendChild(s('rect', {
      class: on ? 'heat' : isNum(v) ? 'heat-empty' : 'heat-none', x: (left + j * cw + 1).toFixed(1), y: top + i * cellH + 1,
      width: Math.max(1, cw - 2).toFixed(1), height: cellH - 2, rx: 2,
      'fill-opacity': on ? (0.15 + 0.85 * (v / maxV)).toFixed(2) : null,
    }));
  }));
  if (onHover) {
    const n = rows.length * cols.length;
    const show = keyNav(svg, n, {
      label, onPoint: k => onHover(Math.floor(k / cols.length), k % cols.length),
      cursorAt: k => [left + (k % cols.length) * cw, top + Math.floor(k / cols.length) * cellH, cw, cellH],
    });
    grid.forEach((row, i) => row.forEach((v, j) => {
      const hit = s('rect', { x: (left + j * cw).toFixed(1), y: top + i * cellH, width: cw.toFixed(1), height: cellH, fill: 'transparent' });
      hit.addEventListener('mouseenter', () => show(i * cols.length + j));
      svg.appendChild(hit);
    }));
  }
  return svg;
}
