// Capacity → Demand (issue #302, SPEC §6 job demand): how many fleet jobs
// arrive and how long each holds a runner. Fleet-wide, like the forecast.
// Every chart has a summary line with its numbers, a keyboard/hover tip and
// a "View data" table, so no number depends on colour alone.
import { h, fmtDur, fmtNum, isNum } from '../dom.js';
import { barChart, heatmap, legend, chartSlot, dataToggle } from '../charts.js';
import * as ui from '../ui.js';
import * as kit from '../kit/index.js';

const DAYS = ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun'];
const HOURS = Array.from({ length: 24 }, (_, i) => String(i).padStart(2, '0'));
// One number format for the whole section: rounded to one decimal, shown
// without it when whole (8, 8.5, 10).
const n1 = v => {
  if (!isNum(v)) return '–';
  const r = Math.round(v * 10) / 10;
  return fmtNum(r, Number.isInteger(r) ? 0 : 1);
};
const dur = v => (isNum(v) ? fmtDur(v) : '–');
const pctOf = (v, total) => (total > 0 ? (100 * v) / total : 0);
const mins = s => `${s / 60}m`;
const hourOf = iso => {
  const d = new Date(iso);
  return `${DAYS[(d.getUTCDay() + 6) % 7]} ${d.toISOString().slice(5, 10)} ${HOURS[d.getUTCHours()]}:00 UTC`;
};

const DEFINITIONS = [
  'Size is runner time per job (completed − started): Agent Smith records no per-job CPU or memory.',
  'Fleet jobs only. Jobs no runner picked up are left out: GitHub stamps a start time on jobs cancelled while queued.',
  'Jobs started in the window count in jobs/hour, duration and per day. Jobs running at once also counts jobs that started earlier and were still running.',
  'A running job counts toward jobs running at once and runner-hours used, not toward duration; one GitHub has not confirmed counts until it last confirmed it. Hours and weekdays are UTC.',
];

function summary(parts) {
  return h('div', { class: 'chart-summary' }, parts.flatMap((p, i) => [i ? h('span', { class: 'sep' }, '·') : null, p]));
}
const fact = (label, value) => h('span', null, `${label} `, h('span', { class: 'mono' }, value));

// One chart card: summary, chart, tip line and data table. panel.draw()
// renders the chart once the card is in the page, so it measures the card's
// real width (as Overview's charts do); a resize redraws it (chartSlot).
function chartCard(title, { summaryLine, legendItems, extraRight, rows, cols, render, tipFor }) {
  const box = h('div');
  const tip = h('div', { class: 'chart-tip', 'aria-live': 'polite' }, ' ');
  const data = dataToggle(rows, cols, { name: title, key: `demand:${title}` });
  const panel = ui.panel(title, [summaryLine, box, tip, data.box], { right: [legendItems ? legend(legendItems) : null, extraRight || null, data.button] });
  panel.draw = () => chartSlot(box, b => b.appendChild(render(b, (...args) => { tip.textContent = tipFor(...args); })));
  return panel;
}

// A tile value: the section's format, or null (the tile's dash).
const tileNum = v => (isNum(v) ? n1(v) : null);

function statRow(d, win, right) {
  const ph = d.per_hour;
  const used = d.days.reduce((a, x) => a + x.runner_hours, 0);
  // No full hour in the window: no per-hour numbers, and the tile says why.
  const noHour = !isNum(ph.max) ? 'Needs a full hour' : null;
  return kit.statRow({
    title: `Demand · ${win}`, right, info: DEFINITIONS,
    tiles: [
      kit.statTile({ label: 'Jobs/hour, median', value: tileNum(ph.p50), sub: noHour, info: 'Fleet jobs started per full UTC hour, empty hours included.' }),
      kit.statTile({ label: 'Jobs/hour, p90', value: tileNum(ph.p90), sub: noHour, info: '9 hours in 10 start this many fleet jobs or fewer.' }),
      kit.statTile({ label: 'Peak jobs/hour', value: tileNum(ph.max), sub: ph.max_at ? h('span', { class: 'mono' }, hourOf(ph.max_at)) : noHour }),
      kit.statTile({
        label: 'Fleet jobs', value: fmtNum(d.jobs),
        sub: [h('span', { class: 'mono' }, n1(used)), ' runner-hours used'],
        info: 'Fleet jobs a runner picked up and started in the window.',
      }),
    ],
  });
}

// The heatmap's key, so neither the theme nor colour alone carries the
// reading: 0 is the grey track a 0-job cell uses, then the one hue rising
// to the busiest cell, with numbers; and the dashed no-full-hour cell.
function heatKey(maxV) {
  const steps = [0.15, 0.36, 0.58, 0.79, 1].map(o => h('i', { class: 'heat-step', style: `opacity:${o}` }));
  return h('span', { class: 'legend heat-key' },
    maxV > 0 ? h('span', null, h('span', { class: 'mono' }, '0'), h('span', { class: 'heat-scale', 'aria-hidden': 'true' }, h('i', { class: 'heat-zero' }), steps),
      h('span', { class: 'mono' }, n1(maxV)), ' jobs') : null,
    h('span', null, h('i', { class: 'swatch nodata-cell' }), 'no full hour'));
}

// Jobs started in each UTC hour over (at most) one week: each cell is one
// hour's count, never an average (SPEC §6).
function heatCard(d) {
  const g = d.hour_of_week;
  const vals = g.flat().filter(isNum);
  const maxV = Math.max(0, ...vals);
  const what = 'Jobs started in each UTC hour (one week)';
  return chartCard('Jobs started by hour and weekday', {
    summaryLine: summary([h('span', null, what), h('span', { class: 'muted' }, 'each cell is one hour\'s count, not an average'),
      vals.length ? null : h('span', { class: 'muted' }, 'needs a full hour')].filter(Boolean)),
    extraRight: heatKey(maxV),
    rows: DAYS.map((day, i) => ({ day, v: g[i] })),
    cols: [{ label: 'Day', cell: r => r.day }, ...HOURS.map((hr, j) => ({ label: hr, num: true, cell: r => (isNum(r.v[j]) ? n1(r.v[j]) : kit.dash()) }))],
    render: (b, tip) => heatmap(b, g, { rows: DAYS, cols: HOURS, label: `${what}, by weekday`, onHover: tip }),
    tipFor: (i, j) => `${DAYS[i]} ${HOURS[j]}:00–${HOURS[(j + 1) % 24]}:00 UTC  ${isNum(g[i][j]) ? `${n1(g[i][j])} jobs started` : 'no full hour in the window'}`,
  });
}

function concurrencyCard(d, online) {
  const c = d.concurrency;
  const minutes = [...(c.minutes_at || [])];
  const cap = minutes.length - 1 === 64;
  // Levels run up to the runners online too, so the reference line fits.
  while (!cap && isNum(online) && minutes.length - 1 < Math.min(64, Math.ceil(online))) minutes.push(0);
  const total = minutes.reduce((a, v) => a + v, 0);
  const pcts = minutes.map(v => pctOf(v, total));
  const cats = minutes.map((_, i) => (cap && i === 64 ? '64+' : String(i)));
  const ref = isNum(online) && online > 0 ? { at: online, text: `${n1(online)} runners online (avg)` } : null;
  return chartCard('Jobs running at once', {
    summaryLine: summary([fact('median', n1(c.p50)), fact('p90', n1(c.p90)), fact('p99', n1(c.p99)), fact('max', n1(c.max))]),
    legendItems: ref ? [['busy', '% of minutes'], ['ref', 'Runners online (avg)']] : null,
    rows: cats.map((cat, i) => ({ cat, m: minutes[i], p: pcts[i] })),
    cols: [{ label: 'Running', num: true, cell: r => r.cat }, { label: 'Minutes', num: true, cell: r => fmtNum(r.m) }, { label: '% of minutes', num: true, cell: r => `${n1(r.p)}%` }],
    render: (b, tip) => barChart(b, cats, [{ cls: 'busy', values: pcts }], { yFmt: v => `${Math.round(v)}%`, label: 'Share of minutes by jobs running at once', refX: ref, onHover: tip }),
    tipFor: i => `${cats[i]} running  ${n1(pcts[i])}% of minutes (${fmtNum(minutes[i])} min)`,
  });
}

function durationCard(d) {
  const b = d.duration.buckets;
  const jobs = b.reduce((a, x) => a + x.jobs, 0), secs = b.reduce((a, x) => a + x.runner_s, 0);
  const cats = b.map((x, i) => (x.le_s === null ? `>${mins(b[i - 1].le_s)}` : i === 0 ? `≤${mins(x.le_s)}` : `${b[i - 1].le_s / 60}–${mins(x.le_s)}`));
  const pj = b.map(x => pctOf(x.jobs, jobs)), pt = b.map(x => pctOf(x.runner_s, secs));
  return chartCard('Job duration', {
    summaryLine: summary([fact('median', dur(d.duration.p50_s)), fact('p90', dur(d.duration.p90_s)), fact('p99', dur(d.duration.p99_s)), h('span', { class: 'muted' }, 'completed jobs')]),
    legendItems: [['muted', '% of jobs'], ['busy', '% of runner time']],
    rows: cats.map((cat, i) => ({ cat, i })),
    cols: [{ label: 'Duration', cell: r => r.cat }, { label: 'Jobs', num: true, cell: r => fmtNum(b[r.i].jobs) }, { label: '% of jobs', num: true, cell: r => `${n1(pj[r.i])}%` },
      { label: 'Runner-hours', num: true, cell: r => n1(b[r.i].runner_s / 3600) }, { label: '% of runner time', num: true, cell: r => `${n1(pt[r.i])}%` }],
    render: (box, tip) => (jobs ? barChart(box, cats, [{ cls: 'muted', values: pj }, { cls: 'busy', values: pt }], { yFmt: v => `${Math.round(v)}%`, label: 'Share of jobs and of runner time by duration', onHover: tip })
      : kit.emptyState({ text: 'No job that started in this window has completed yet.', inline: true })),
    tipFor: i => `${cats[i]}  ${n1(pj[i])}% of jobs · ${n1(pt[i])}% of runner time`,
  });
}

function daysCard(d) {
  const days = d.days;
  // A partial day (the window's first and last) is marked with * in the
  // axis, its bars faded, and "partial" in the tip and the table.
  const cats = days.map(x => `${x.date.slice(5)}${x.partial ? '*' : ''}`);
  const used = days.reduce((a, x) => a + x.runner_hours, 0);
  const sampled = days.filter(x => isNum(x.slot_hours));
  const slot = sampled.reduce((a, x) => a + x.slot_hours, 0);
  const online = !sampled.length ? h('span', { class: 'muted' }, 'no runner samples')
    : [fact('online', `${n1(slot)} h`), slot > 0 ? fact('used ÷ online', `${n1(pctOf(used, slot))}%`) : null];
  return chartCard('Runner-hours per day', {
    summaryLine: summary([fact('used', `${n1(used)} h`), online, days.some(x => x.partial) ? h('span', { class: 'muted' }, '* partial day') : null].flat().filter(Boolean)),
    legendItems: [['muted', 'Online runner-hours'], ['busy', 'Used by jobs']],
    rows: days,
    cols: [{ label: 'Date (UTC)', cell: x => (x.partial ? `${x.date} (partial)` : x.date) }, { label: 'Jobs', num: true, cell: x => fmtNum(x.jobs) },
      { label: 'Used', num: true, cell: x => n1(x.runner_hours) }, { label: 'Online', num: true, cell: x => (isNum(x.slot_hours) ? n1(x.slot_hours) : 'no samples') }],
    render: (b, tip) => barChart(b, cats, [{ cls: 'muted', values: days.map(x => x.slot_hours) }, { cls: 'busy', values: days.map(x => x.runner_hours) }],
      { yFmt: v => `${Math.round(v)}h`, label: 'Runner-hours used and online per day', onHover: tip, faded: days.map(x => !!x.partial) }),
    tipFor: i => `${days[i].date}${days[i].partial ? ' (partial)' : ''}  ${n1(days[i].runner_hours)} h used · ${isNum(days[i].slot_hours) ? `${n1(days[i].slot_hours)} h online` : 'no runner samples'} · ${fmtNum(days[i].jobs)} jobs`,
  });
}

function workflowsTable(d) {
  const num = v => h('span', { class: 'mono' }, v);
  return ui.panel('Top workflows by runner time', ui.table([
    { label: 'Workflow', cell: w => h('span', null, h('span', { class: 'muted' }, `${w.repo} · `), w.workflow) },
    { label: 'Jobs', num: true, cell: w => num(fmtNum(w.jobs)) },
    { label: 'Runner-h/day', num: true, cell: w => num(n1(w.runner_hours_per_day)) },
    { label: 'Median', num: true, cell: w => num(dur(w.p50_s)) },
    { label: 'p90', num: true, cell: w => num(dur(w.p90_s)) },
    { label: 'p99', num: true, cell: w => num(dur(w.p99_s)) },
  ], d.workflows), { flush: true });
}

// Appends the section to main, then draws its charts at their real width.
// With no fleet job in the window, an empty state like the page's others.
// win is the window key, words its name ("last 7 days").
export function appendDemand(main, c, { win, words, right, onWider }) {
  const d = c.demand;
  if (!d) {
    const act = win !== '7d' && onWider ? { label: 'View 7 days', onClick: onWider, small: true } : null;
    main.appendChild(ui.panel(`Demand · ${words}`, kit.emptyState({ text: `No fleet jobs in the ${words}.`, action: act, inline: true }), { right }));
    return;
  }
  const cards = [heatCard(d), concurrencyCard(d, c.fleet && c.fleet.runners_online_avg), durationCard(d), daysCard(d)];
  main.append(
    statRow(d, words, right),
    h('p', { class: 'demand-note' }, 'Size is runner time per job; no per-job CPU or memory is recorded. Jobs no runner picked up are left out.'),
    h('div', { class: 'grid-even' }, cards[0], cards[1]),
    h('div', { class: 'grid-even' }, cards[2], cards[3]));
  if (d.workflows.length) main.appendChild(workflowsTable(d));
  for (const card of cards) card.draw();
}
