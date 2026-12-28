// Queue time uses the Runners chart's x scale and hit targets. Its wider
// buckets count waits by end time. A null percentile breaks only that line.
import { s, isNum, fmtDur } from './dom.js';
import { timeSlot } from './clock.js';

const series = [
  { key: 'p95_s', cls: 'p95', name: 'p95' },
  { key: 'p50_s', cls: 'p50', name: 'Median' },
];

const ticks = [0, 1, 10, 60, 600, 3600, 36000, 86400, 172800, 604800, 1209600, 2592000, 7776000];

function axisDur(sec) {
  if (sec < 60) return `${sec}s`;
  if (sec < 3600) return `${sec / 60}m`;
  if (sec < 86400) return `${sec / 3600}h`;
  return `${sec / 86400}d`;
}

export function queueTimeLane(svg, times, { left, right, top, height, x, end }) {
  const g = s('g', { class: 'queue-time-lane' });
  svg.appendChild(g);
  g.appendChild(s('text', { class: 'axis-label', x: left, y: top - 10 }, 'Queue time'));
  series.forEach(({ name, cls }, i) => {
    const pos = right - (i ? 106 : 40);
    g.appendChild(s('line', { class: `trend-line ${cls}`, x1: pos, x2: pos + 14, y1: top - 13, y2: top - 13 }));
    g.appendChild(s('text', { class: 'lane-key', x: pos + 18, y: top - 10 }, name));
  });

  // log(1 + seconds) keeps measured zero and short waits distinct, even
  // when the longest waits are hours. Reserve the top tick before spacing.
  const values = times.flatMap(q => [q.p50_s, q.p95_s]).filter(isNum);
  const peak = Math.max(10, ...values);
  const max = ticks.find(v => v >= peak) || Math.ceil(peak / 86400) * 86400;
  const y = v => top + height * (1 - Math.log1p(v) / Math.log1p(max));
  let last = -Infinity;
  for (const v of [max, ...ticks.filter(t => t < max).reverse()]) {
    const py = y(v);
    if (v && (py - last < 14 || top + height - py < 14)) continue;
    g.appendChild(s('line', { class: 'grid', x1: left, x2: right, y1: py, y2: py }));
    g.appendChild(s('text', { x: left - 6, y: py + 3, 'text-anchor': 'end' }, axisDur(v)));
    last = py;
  }
  if (!values.length) {
    g.appendChild(s('text', { class: 'lane-key', x: (left + right) / 2, y: top + height / 2, 'text-anchor': 'middle' },
      times.some(q => q.n) ? 'Too few jobs' : 'No recorded waits'));
    return;
  }
  const center = i => (x(Date.parse(times[i].t)) + x(times[i + 1] ? Date.parse(times[i + 1].t) : end)) / 2;
  for (const { key, cls } of series) {
    let path = '';
    times.forEach((q, i) => {
      if (!isNum(q[key])) return;
      const cx = center(i).toFixed(2), cy = y(q[key]).toFixed(2);
      const prev = isNum(times[i - 1]?.[key]);
      path += `${prev ? 'L' : 'M'}${cx} ${cy} `;
      if (!prev && !isNum(times[i + 1]?.[key])) {
        g.appendChild(s('circle', { class: `trend-dot ${cls}`, cx, cy, r: 2.5 }));
      }
    });
    if (path) g.appendChild(s('path', { class: `trend-line ${cls}`, d: path.trim() }));
  }
}

// Give queue time its own bounds so the tooltip never implies finer resolution.
export function queueTimeTip(times, t, end) {
  const i = times.findLastIndex(q => Date.parse(q.t) <= t);
  if (i < 0) return [];
  const q = times[i];
  const slot = timeSlot(q.t, times[i + 1]?.t ?? end);
  const stats = series.slice().reverse().filter(k => isNum(q[k.key])).map(k => `${k.name} ${fmtDur(q[k.key])}`);
  const label = `Queue time · ${slot}`;
  if (!stats.length) return [label, q.n ? 'Too few jobs' : 'No recorded waits'];
  return [label, `${stats.join(' · ')} · ${q.n} jobs`];
}
