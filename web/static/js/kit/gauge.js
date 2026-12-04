// Gauge and stacked bar: proportions with an optional threshold marker.
//
//   gauge({ value, max, threshold, label, format, tone, scale })
//                                          → <div class="gauge" role="meter">
//     value      number or null (null draws an empty track without the
//                meter role and reads "<label>: not available").
//     max        default 100.
//     threshold  optional, e.g. 70: a tick on the track; a value above it
//                turns the fill warn (unless tone is given). Its meaning goes
//                in the owning tile's InfoTip, not on the bar.
//     label      accessible name, e.g. 'Fleet utilization'.
//     format     v → text for aria-valuetext and the tooltip (default "55%").
//     tone       'busy' (default), 'warn', 'fail' or 'muted'.
//     scale      true shows "0 · threshold · max" under the bar.
//
//   stackBar({ segments, label, format, legend, minPct })
//                                          → <div class="stackbar">
//     segments   [{ label, value, tone }] in display order; tone is one of
//                'strong', 'mid', 'weak' (neutral shades; categories, not
//                statuses). Zero and null segments draw nothing but stay in
//                the legend with a dash.
//     label      accessible name; the summary lists every segment.
//     format     v → text (default: rounded number).
//     legend     false hides the per-segment legend line.
//
// Widths are set through the CSSOM (CSP-safe).
import { h, isNum, fmtNum } from '../dom.js';
import { dash } from './states.js';

const pctText = v => `${fmtNum(v, 0)}%`;

export function gauge({ value, max = 100, threshold, label, format = pctText, tone, scale = false } = {}) {
  const ok = isNum(value);
  const over = ok && isNum(threshold) && value > threshold;
  const fill = h('i', { class: ['gauge-fill', tone || (over ? 'warn' : 'busy')] });
  fill.style.width = ok ? `${Math.max(0, Math.min(100, (value / max) * 100)).toFixed(1)}%` : '0%';
  const track = h('span', { class: 'gauge-track' }, fill);
  if (isNum(threshold)) {
    const mark = h('i', { class: 'gauge-mark', title: `Threshold ${format(threshold)}` });
    mark.style.left = `${Math.max(0, Math.min(100, (threshold / max) * 100)).toFixed(1)}%`;
    track.appendChild(mark);
  }
  // A missing value is not a meter reading: no meter role, just the track
  // (hidden) and "<label>: not available" for screen readers. A real zero
  // keeps role=meter with aria-valuenow=0.
  const el = ok
    ? h('div', {
      class: 'gauge', role: 'meter', 'aria-label': label || null,
      'aria-valuemin': 0, 'aria-valuemax': max, 'aria-valuenow': value,
      'aria-valuetext': `${format(value)}${isNum(threshold) ? `, threshold ${format(threshold)}` : ''}`,
      title: format(value),
    }, track)
    : h('div', { class: 'gauge na', title: 'Not available' },
      h('span', { 'aria-hidden': 'true' }, track),
      h('span', { class: 'sr' }, `${label ? label + ': ' : ''}not available`));
  if (scale) {
    const sc = h('div', { class: 'gauge-scale', 'aria-hidden': 'true' }, h('span', null, format(0)));
    if (isNum(threshold)) {
      const t = h('span', { class: 'gauge-scale-mark' }, format(threshold));
      t.style.left = `${((threshold / max) * 100).toFixed(1)}%`;
      sc.appendChild(t);
    }
    sc.appendChild(h('span', { class: 'gauge-scale-end' }, format(max)));
    el.appendChild(sc);
  }
  return el;
}

// segWidths is each value's share of the total in percent. With minPct,
// a nonzero share below it is drawn at minPct (a visible sliver), and that
// room comes from the larger segments in proportion to their size.
export function segWidths(values, minPct = 0) {
  const pos = values.map(v => (isNum(v) && v > 0 ? v : 0));
  const total = pos.reduce((a, v) => a + v, 0);
  if (!total) return pos.map(() => 0);
  const raw = pos.map(v => (v / total) * 100);
  if (!minPct) return raw;
  const small = raw.map(w => w > 0 && w < minPct);
  const need = raw.reduce((a, w, i) => a + (small[i] ? minPct - w : 0), 0);
  const big = raw.reduce((a, w, i) => a + (!small[i] ? w : 0), 0);
  if (!need || big <= need) return raw;
  return raw.map((w, i) => (w <= 0 ? 0 : small[i] ? minPct : w - need * (w / big)));
}

// minPct: the narrowest a nonzero segment is drawn, in percent (default 0).
// A segment's title, when set, replaces its "label: value" hover.
export function stackBar({ segments = [], label, format = v => fmtNum(v, 0), legend = true, minPct = 0 } = {}) {
  const widths = segWidths(segments.map(s => s.value), minPct);
  const track = h('span', { class: 'stack-track' });
  segments.forEach((sg, i) => {
    if (!(widths[i] > 0)) return;
    const seg = h('i', { class: ['stack-seg', sg.tone || 'mid'], title: sg.title || `${sg.label}: ${format(sg.value)}` });
    seg.style.width = `${widths[i].toFixed(2)}%`;
    track.appendChild(seg);
  });
  const summary = segments.map(sg => `${sg.label} ${isNum(sg.value) ? format(sg.value) : 'not available'}`).join(', ');
  return h('div', { class: 'stackbar' },
    h('div', { role: 'img', 'aria-label': `${label ? label + ': ' : ''}${summary}` }, track),
    legend ? h('div', { class: 'stack-legend', 'aria-hidden': 'true' }, segments.map(sg =>
      h('span', null, h('i', { class: ['swatch', 'stack-seg', sg.tone || 'mid'] }), `${sg.label} `,
        h('span', { class: 'mono' }, isNum(sg.value) ? format(sg.value) : dash())))) : null);
}
