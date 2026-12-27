// Machine detail: health tiles and trends first, then runners and recent
// jobs. Rename, host details and disconnect live in the Manage menu.
import { asOf } from '../stale.js';
import { h, fmtPct, fmtBytes, fmtNum, fmtDur, isNum, ago, fmtAgo, fmtISO, osLabel } from '../dom.js';
import { api } from '../api.js';
import { confirmPassword } from '../confirmpw.js';
import { stamp, zoneCaption } from '../clock.js';
import { recentTiming } from '../machine_timing.js';
import { lineChart, chartSlot, dataToggle } from '../charts.js';
import { machinePill, stoppedPill, runnerPill, icon, pill } from '../status.js';
import * as ui from '../ui.js';
import * as kit from '../kit/index.js';
import { lucide, withIcon } from '../icons/lucide.js';
import { osIcon } from '../icons/platform.js';
import * as ag from '../agent.js';
import * as dr from '../drain.js';
import { ordersSentence, ordersHelp, poolLabels, degradedWords } from '../consent.js';
import { unknownReason } from '../waiting.js';
import { diskLevel, swapWords } from '../pressure.js';
import { hasLoad, loadLine, noLoadText, LOAD_INFO, NO_LOAD_INFO } from '../load.js';

export const refreshMs = 30000;
export const title = ctx => (ctx.data ? ctx.data.display_name : 'Machine');

export async function load(ctx) {
  const [m, release] = await Promise.all([
    api.machine(ctx.params.id, ui.windowOf(ctx, '24h', ui.SAMPLE_WINDOWS)),
    api.release().catch(() => null),
  ]);
  return { ...m, release };
}

const WIN_WORDS = { '1h': 'last hour', '24h': 'last 24 hours', '7d': 'last 7 days' };
const WIN_NEXT = { '1h': ['24h', 'View 24 hours'], '24h': ['7d', 'View 7 days'] };
// The chart bucket per window (server bucketFor): the header's latest value
// is that bucket's average, which the tiles' last sample need not match.
const WIN_BUCKET = { '1h': '1-min', '24h': '5-min', '7d': '1-hour' };

function pctOf(used, total) {
  return isNum(used) && isNum(total) && total > 0 ? (used / total) * 100 : null;
}

function lastNum(points) {
  for (let i = points.length - 1; i >= 0; i--) if (isNum(points[i].v)) return points[i];
  return null;
}

// Must match api.CPUSaturatedPct.
const SATURATED_INFO = 'Share of seconds the CPU was at least 95% busy.';

// The window's average of a field: a bucket weighs as much as the samples in
// it, so half-empty ones at the edges or beside a gap count for less.
function weighted(points, key) {
  let sum = 0, n = 0;
  for (const p of points) if (isNum(p[key])) { const w = p.n || 1; sum += p[key] * w; n += w; }
  return n ? sum / n : null;
}

// What the chart's max is: agents before 1 s readings sent 10 s averages.
function maxInfo(series) {
  const fine = series.filter(p => isNum(p.cpu_saturated_pct)).length;
  if (!fine) return 'Max of 10 s averages: shorter spikes are smoothed.';
  return fine === series.length ? 'Max: the busiest second.' : 'Max: the busiest second; a 10 s average before the agent was updated.';
}

// One chart card: its name, the latest bucket average beside it (D21), an
// aria-live line for the keyboard cursor, and #76's View data table. With
// opts.peak the chart and table add each bucket's max, the header gives the
// window's average and max instead, and opts.info explains the max.
function chartPanel(grid, label, points, opts) {
  const box = h('div');
  const tip = h('div', { class: 'chart-tip', 'aria-live': 'polite' }, ' ');
  const zone = points.length ? h('div', { class: 'chart-zone', 'data-scope': 'chart-zone' }, zoneCaption(points[0].t, points[points.length - 1].t)) : null;
  const last = lastNum(points);
  let latest = last && opts.latest ? h('span', { class: 'chart-latest', title: fmtISO(last.t) },
    h('span', { class: 'muted' }, `last ${opts.bucket} avg `), opts.latest(last.v)) : null;
  let legend = opts.legend || null;
  if (opts.peak && last) {
    const peaks = points.map(p => p.max).filter(isNum), sat = weighted(points, 'sat');
    latest = h('span', { class: 'chart-latest', 'data-scope': 'chart-window' },
      h('span', { class: 'muted' }, 'avg '), opts.latest(weighted(points, 'v')),
      h('span', { class: 'muted' }, ' · max '), peaks.length ? opts.latest(Math.max(...peaks)) : kit.dash(),
      sat === null ? null : [h('span', { class: 'muted' }, ' · saturated '), opts.latest(sat),
        kit.infoTip(SATURATED_INFO, { label: 'About saturated', key: `machine-chart:${label}:saturated` })]);
    legend = h('div', { class: 'chart-key' },
      h('span', { class: 'legend' },
        h('span', null, h('i', { class: 'swatch line' }), 'average'),
        h('span', null, h('i', { class: 'swatch peak' }), 'max')),
      kit.infoTip(opts.info, { label: `About ${label} max`, key: `machine-chart:${label}` }));
  }
  const data = dataToggle(points, [
    { label: 'Time', cell: pt => stamp(pt.t) },
    { label: opts.column || label, num: true, cell: pt => (isNum(pt.v) ? opts.cell(pt.v) : kit.dash()) },
    ...(opts.peak ? [{ label: 'Max', num: true, cell: pt => (isNum(pt.max) ? opts.cell(pt.max) : kit.dash()) }] : []),
    ...(points.some(pt => isNum(pt.sat)) ? [{ label: 'Saturated', num: true, cell: pt => (isNum(pt.sat) ? opts.cell(pt.sat) : kit.dash()) }] : []),
    ...(opts.columns || []),
  ], { name: label, key: `machine-chart:${label}` });
  grid.appendChild(ui.panel(label, [legend, box, zone, tip, data.box], { right: [latest, data.button] }));
  chartSlot(box, b => b.appendChild(lineChart(b, points, {
    height: 130,
    ...opts,
    label,
    onHover: pt => { tip.textContent = `${stamp(pt.t)}  ${opts.tip(pt)}`; },
  })));
}

// Header: breadcrumb above the H1, status beside it (D19). Offline shows one
// line with the last check-in and a Troubleshoot disclosure (D22).
function header(ctx, m, win) {
  const host = m.host || {};
  const offline = m.status === 'offline';
  const steps = h('ol', { class: 'trouble-steps', id: 'trouble-steps', hidden: true },
    h('li', null, 'Check the machine has power and network.'),
    h('li', null, 'On the machine, run ', h('code', null, 'agentsmith status'), '.'));
  let trouble = null;
  if (offline && !m.stopped && !ag.isRefused(m)) {
    trouble = h('button', { type: 'button', class: 'btn small', 'aria-expanded': 'false', 'aria-controls': 'trouble-steps' }, withIcon('terminal', 'Troubleshoot'));
    trouble.addEventListener('click', () => {
      steps.hidden = !steps.hidden;
      trouble.setAttribute('aria-expanded', String(!steps.hidden));
    });
  }
  const titleBlock = h('div', { class: 'mhead' },
    ui.crumbs([['Machines', '#/machines']]),
    h('div', { class: 'mhead-row' },
      h('h1', { 'data-crumb-current': '1' }, m.display_name),
      ag.isRefused(m) ? ag.refusedPill(m) : m.stopped ? stoppedPill(m.stopped) : machinePill(m.status),
      offline && !ag.isRefused(m) ? h('span', { class: 'muted small', title: m.last_seen_at ? fmtISO(m.last_seen_at) : null },
        m.last_seen_at ? `last seen ${fmtAgo(m.last_seen_at)}` : 'never checked in') : null,
      trouble,
      host.os ? h('span', { class: 'small muted mono machine-os' }, osIcon(host.os, { labelled: false }), `${osLabel(host.os)} ${host.arch || ''}`) : null));
  const head = ui.pageHead(ctx, titleBlock, ui.windowPicker(ctx, win, ui.SAMPLE_WINDOWS), manageMenu(ctx, m));
  return offline ? [head, steps] : [head];
}

// Agent row: version, protocol and marker. A refused machine adds the reason,
// since, the last attempt and the remedy, one line each.
function agentPanel(m) {
  const a = ag.agentOf(m);
  const r = ag.rejectionOf(m);
  const version = a.version || (m.host && m.host.agent_version);
  const rem = ag.remedyFor(m, m.release);
  const facts = h('div', { class: 'agent-row', 'data-scope': 'agent' },
    h('span', { class: 'agent-k' }, 'Agent'),
    version ? h('span', { class: 'mono' }, version) : kit.dash(),
    a.protocol_version ? h('span', { class: 'chip quiet', title: 'Agent API protocol' }, `protocol ${a.protocol_version}`) : null,
    ag.driftMarker(m));
  if (!r && !rem) return h('div', { class: 'agent-box' }, facts);
  return h('div', { class: ['agent-box', r ? 'refused' : null] }, facts,
    r ? h('div', { class: 'agent-refusal' },
      icon('fail'), h('span', null, `Upgrade required · ${ag.reasonWord(r.reason)}`),
      h('span', { class: 'seen-badge', title: fmtISO(r.since) }, `since ${fmtAgo(r.since)}`),
      h('span', { class: 'seen-badge', title: fmtISO(r.last_at) }, `last attempt ${fmtAgo(r.last_at)}`),
      m.last_seen_at ? h('span', { class: 'seen-badge', title: fmtISO(m.last_seen_at) }, `last accepted ${fmtAgo(m.last_seen_at)}`) : null) : null,
    ag.remedyNode(rem, 'machine-upgrade-command'));
}

// The drain line under the H1 (SPEC §7): the one-line state, the fixed line
// about running jobs while draining, who asked and how it ends.
function drainBox(m) {
  const d = m.drain;
  if (!d && !m.returning) return null;
  if (!d) return h('div', { class: 'drain-box', 'data-scope': 'drain', 'data-drain': 'returning' }, dr.drainChip(m));
  const req = d.requested_at ? `Requested ${dr.clock(d.requested_at)} · ${d.requested_by || 'dashboard'}` : null;
  // A rebooted drained machine wants an undrain: its box takes the warning
  // colour of its icon, not the pass colour of drained.
  const boxState = d.stale ? 'stale' : d.state === 'drained' && d.reason === 'rebooted' ? 'rebooted' : d.state;
  return h('div', { class: 'drain-box', 'data-scope': 'drain', 'data-drain': boxState },
    dr.drainChip(m),
    d.state === 'draining' ? h('span', { class: 'drain-waits' }, dr.WAITS_LINE) : null,
    h('span', { class: 'spacer' }),
    req ? h('span', { class: 'drain-meta', title: fmtISO(d.requested_at) }, req) : null,
    d.until ? h('span', { class: 'chip quiet' }, dr.untilWords(d.until)) : null);
}

// Drain panel: every runner, one line each. Managed runners that are not
// ours to stop and still hold the machine back sit under their own heading;
// runners the agent only watches never hold it back and sit last, with one
// plain line (#122).
function drainPanel(m) {
  const d = m.drain;
  if (!d) return null;
  const runners = d.runners || [];
  // Only an applied drain waits on runners: pending has no report yet, and
  // an overridden machine serves again.
  const applied = d.state !== 'pending' && d.state !== 'overridden';
  const watched = runners.filter(r => !r.managed);
  const waiting = applied ? runners.filter(r => r.managed && dr.notOurs(r) && r.state !== 'stopped') : [];
  const ours = runners.filter(r => r.managed && !waiting.includes(r));
  const groups = [];
  const fallback = d.state === 'overridden' ? 'serving' : 'not reported yet';
  if (ours.length) groups.push(h('ul', { class: 'drain-list drain-group' }, ours.map(r => dr.runnerLine(r, { fallback }))));
  if (waiting.length) {
    groups.push(h('div', { class: 'drain-group', 'data-scope': 'drain:yourself' },
      h('h3', { class: 'drain-group-head' }, 'Waiting for idle: stop these yourself'),
      h('ul', { class: 'drain-list' }, waiting.map(r => dr.runnerLine(r)))));
  }
  if (watched.length) {
    groups.push(h('div', { class: 'drain-group', 'data-scope': 'drain:watched' },
      h('p', { class: 'drain-group-head muted' }, dr.WATCHED_LINE),
      h('ul', { class: 'drain-list' }, watched.map(r => dr.runnerLine(r, { fallback })))));
  }
  const body = [
    groups.length ? groups : kit.emptyState({ text: 'No runners on this machine.', inline: true }),
    d.jobs_started_since > 0 ? h('div', { class: 'drain-started' },
      pill('warn', `${d.jobs_started_since} ${d.jobs_started_since === 1 ? 'job' : 'jobs'} started since the request`)) : null,
  ];
  return ui.panel(`Drain · ${runners.length} ${runners.length === 1 ? 'runner' : 'runners'}`, body, { flush: true });
}

// Health tiles. Online: "Now". Offline: one timestamped "Last reported"
// snapshot, muted, so old counts never read as current (D20, D23).
function tiles(m) {
  const offline = m.status === 'offline';
  const l = m.latest;
  const host = m.host || {};
  const tone = offline ? 'muted' : undefined;
  const meter = (v, label) => kit.gauge({ value: v, label, tone: tone || (ui.levelOf(v, 75, 90) ? 'warn' : undefined) });
  const cpu = l ? l.cpu_pct : null;
  const mem = l ? pctOf(l.mem_used, host.mem_total) : null;
  const swap = l ? swapWords(host, l) : null;
  const disk = l ? pctOf(l.disk_used, l.disk_total) : null;
  const known = l && isNum(l.runners_online) && isNum(l.runners_busy);
  const flagOf = v => {
    const lvl = offline ? null : ui.levelOf(v, 75, 90);
    return lvl ? ui.flag(lvl, lvl === 'fail' ? 'above 90%' : 'above 75%') : null;
  };
  const row = kit.statRow({
    title: offline ? (l ? `Last reported ${fmtAgo(l.t)}` : 'Last reported') : 'Now',
    tiles: [
      kit.statTile({ label: 'CPU', value: isNum(cpu) ? fmtNum(cpu, 0) : null, unit: '%', flag: flagOf(cpu),
        info: l && !hasLoad(l) ? NO_LOAD_INFO : LOAD_INFO,
        sub: l ? h('span', { 'data-scope': 'cpu-load' }, `${loadLine(l, host)} · ${host.cores || '?'} cores`) : null, meter: meter(cpu, 'CPU') }),
      kit.statTile({ label: 'Memory', value: isNum(mem) ? fmtNum(mem, 0) : null, unit: '%', flag: flagOf(mem),
        sub: l ? [`${fmtBytes(l.mem_used)} of ${fmtBytes(host.mem_total)}`, swap ? ` · ${swap}` : null] : null, meter: meter(mem, 'Memory') }),
      kit.statTile({ label: 'Disk', value: isNum(disk) ? fmtNum(disk, 0) : null, unit: '%', flag: flagOf(disk),
        sub: l ? `${fmtBytes(l.disk_used)} of ${fmtBytes(l.disk_total)}` : null, meter: meter(disk, 'Disk') }),
      kit.statTile({ label: 'Busy runners', value: known ? l.runners_busy : null, of: known ? `of ${l.runners_online} online` : null,
        info: l && !known ? 'Runner discovery failed at the last sample.' : null,
        sub: isNum(m.utilization_pct) ? ['24h utilization ', h('span', { class: 'mono' }, fmtPct(m.utilization_pct, 0))] : null,
        meter: kit.gauge({ value: known ? l.runners_busy : null, max: known ? Math.max(1, l.runners_online) : 1, label: 'Busy runners', tone, format: v => fmtNum(v, 0) }) }),
    ],
  });
  if (offline) row.classList.add('stale');
  return row;
}

// Every data disk by mount, flagged like disk_full (SPEC.md §6). Older agents
// report only the Disk tile's volume: no panel.
function disksPanel(m) {
  const l = m.latest, disks = (l && l.disks) || [];
  if (!disks.length) return null;
  const offline = m.status === 'offline';
  const panel = ui.panel('Disks', h('ul', { class: 'disk-list' }, disks.map(d => {
    const pct = pctOf(d.used, d.total), level = offline ? null : diskLevel(pct);
    return h('li', { 'data-scope': `disk:${d.mount}` },
      h('span', { class: 'mono disk-mount', title: d.mount }, d.mount),
      kit.gauge({ value: pct, label: `Disk ${d.mount}`, tone: offline ? 'muted' : level || undefined }),
      h('span', { class: 'disk-pct' }, fmtPct(pct, 0)),
      h('span', { class: 'muted small' }, `${fmtBytes(d.used)} of ${fmtBytes(d.total)}`),
      level ? ui.flag(level, level === 'fail' ? 'at or above 95%' : 'at or above 90%') : null);
  })), { right: h('span', { class: 'small muted' }, offline ? `Last reported ${fmtAgo(l.t)}` : 'agent-reported') });
  if (offline) panel.classList.add('stale');
  return panel;
}

// Every core of the last report: a bar for its average, a mark for its
// busiest second. Older agents send none: no panel.
function coresPanel(m) {
  const c = m.latest && m.latest.cpu, avg = (c && c.cores_avg) || [], max = (c && c.cores_max) || [];
  if (!avg.length) return null;
  const offline = m.status === 'offline';
  const top = avg.indexOf(Math.max(...avg));
  const facts = [['user', c.user_pct, '%'], ['system', c.system_pct, '%'], ['iowait', c.iowait_pct, '%'], ['steal', c.steal_pct, '%'], ['run queue', c.run_queue_max, '']]
    .filter(([, v]) => isNum(v));
  const panel = ui.panel('Cores', [
    h('div', { class: 'core-strip', role: 'img', 'aria-label': `${avg.length} cores. Busiest: core ${top}, average ${avg[top]}%, max ${max[top]}%.` },
      avg.map((v, i) => h('span', { class: 'core', title: `core ${i}: average ${v}%, max ${max[i]}%` },
        h('i', { class: 'core-avg', style: `height:${v}%` }), h('i', { class: 'core-max', style: `bottom:${max[i]}%` })))),
    h('div', { class: 'core-facts small muted', 'data-scope': 'cpu-states' },
      facts.map(([k, v, unit], i) => [i ? ' · ' : null, `${k} `, h('span', { class: 'mono' }, `${fmtNum(v, 0)}${unit}`)]),
      kit.infoTip([
        'Bar: average. Mark: busiest second.',
        isNum(c.iowait_pct) ? 'iowait: idle while waiting for a disk.' : null,
        isNum(c.steal_pct) ? 'steal: time the VM host gave to others.' : null,
        isNum(c.run_queue_max) ? 'run queue: most tasks running or waiting for a core.' : null,
      ].filter(Boolean), { label: 'About cores', key: 'machine-cores' })),
  ], { right: h('span', { class: 'small muted' }, offline ? `Last reported ${fmtAgo(m.latest.t)}` : `last ${fmtNum(c.seconds, 0)} s`) });
  if (offline) panel.classList.add('stale');
  return panel;
}

const PRESSURE_INFO = 'Share of the time in which some work waited for a CPU, for memory or for the disk.';
const MEM_LEVEL = { 1: 'normal', 2: 'high', 4: 'critical' };
const THERMAL = ['none', 'moderate', 'heavy', 'trapping', 'sleeping'];

// Pressure (SPEC.md §3.3): on Linux a chart of the three stall shares, with
// the swap rate in View data. macOS has no such shares: its levels and swap
// rate now, and over time in View data. Without either no panel, as for an older agent.
function pressurePanel(grid, m, series, span) {
  const has = key => series.some(p => isNum(p[key]));
  const rate = v => `${fmtBytes(v)}/s`, share = v => `${fmtNum(v, 1)}%`;
  const column = (label, key, fmt) => (has(key) ? [{ label, num: true, cell: p => (isNum(p[key]) ? fmt(p[key]) : kit.dash()) }] : []);
  const others = [...column('Swap in', 'swap_in_bps', rate), ...column('Swap out', 'swap_out_bps', rate),
    ...column('Memory pressure', 'mem_level', v => MEM_LEVEL[v] || kit.dash()), ...column('Thermal pressure', 'thermal', v => THERMAL[v] || kit.dash())];
  const shares = [['CPU', 'psi_cpu_pct', 'line'], ['memory', 'psi_mem_pct', 'line-mem'], ['disk', 'psi_io_pct', 'line-io']].filter(([, key]) => has(key));
  if (shares.length) {
    const top = Math.max(...series.flatMap(p => shares.map(([, key]) => p[key])).filter(isNum));
    chartPanel(grid, 'Pressure %', series.map(p => ({ ...p, v: p.psi_cpu_pct })), {
      ...span, max: [20, 40, 100].find(n => top <= n) || 100, area: false, cell: share, column: 'CPU',
      more: [{ key: 'psi_mem_pct', cls: 'line-mem' }, { key: 'psi_io_pct', cls: 'line-io' }],
      columns: [...column('Memory', 'psi_mem_pct', share), ...column('Disk', 'psi_io_pct', share), ...others],
      tip: p => shares.map(([word, key]) => `${word.toLowerCase()} ${isNum(p[key]) ? share(p[key]) : '–'}`).join('  '),
      legend: h('div', { class: 'chart-key' },
        h('span', { class: 'legend' }, shares.map(([word, , cls]) => h('span', null, h('i', { class: `swatch ${cls}` }), word))),
        kit.infoTip(PRESSURE_INFO, { label: 'About pressure', key: 'machine-chart:Pressure %' })),
    });
    return;
  }
  if (!has('mem_level') && !has('thermal')) return; // macOS only
  const now = (m.latest && m.latest.pressure) || {}, offline = m.status === 'offline';
  const facts = [['Memory pressure', MEM_LEVEL[now.mem_level]], ['Thermal pressure', THERMAL[now.thermal]],
    ['Swap in', isNum(now.swap_in_bps) ? rate(now.swap_in_bps) : null], ['Swap out', isNum(now.swap_out_bps) ? rate(now.swap_out_bps) : null]];
  const data = dataToggle(series, [{ label: 'Time', cell: p => stamp(p.t) }, ...others], { name: 'Pressure', key: 'machine-chart:Pressure' });
  const panel = ui.panel('Pressure', [
    h('dl', { class: 'kv', 'data-scope': 'pressure-now' }, facts.map(([k, v]) => [h('dt', null, k), h('dd', null, v || kit.dash())])), data.box,
  ], { right: [h('span', { class: 'small muted' }, offline ? `Last reported ${fmtAgo(m.latest.t)}` : 'now'), data.button] });
  if (offline) panel.classList.add('stale');
  grid.appendChild(panel);
}

function charts(ctx, main, m, win) {
  const series = m.series || [];
  const host = m.host || {};
  if (!series.length) {
    // One row, not four empty charts (D24).
    const next = WIN_NEXT[win];
    main.appendChild(h('div', { class: 'panel' }, kit.emptyState({
      text: `No samples in the ${WIN_WORDS[win] || 'window'}.`, inline: true,
      action: next ? { label: next[1], onClick: () => ctx.setQuery({ window: next[0] }) } : null,
    })));
    return;
  }
  const spanS = { '1h': 3600, '24h': 86400, '7d': 7 * 86400 }[win] || 86400;
  const to = Date.now(), from = to - spanS * 1000;
  const grid = h('div', { class: 'grid-even' });
  main.appendChild(grid);
  const pct = v => fmtPct(v, 0);
  const bucket = WIN_BUCKET[win] || '5-min';
  chartPanel(grid, 'CPU %', series.map(p => ({ t: p.t, v: p.cpu_pct, max: p.cpu_max_pct, sat: p.cpu_saturated_pct, n: p.samples })), {
    from, to, max: 100, fmt: v => v.toFixed(0), bucket, latest: pct, cell: pct, tip: p => `cpu ${fmtPct(p.v, 0)}  max ${fmtPct(p.max, 0)}${isNum(p.sat) ? `  saturated ${fmtPct(p.sat, 0)}` : ''}`,
    peak: true, info: maxInfo(series),
  });
  pressurePanel(grid, m, series, { from, to });
  chartPanel(grid, 'Memory %', series.map(p => ({ t: p.t, v: p.mem_pct })), {
    from, to, max: 100, fmt: v => v.toFixed(0), bucket, latest: pct, cell: pct, tip: p => `memory ${fmtPct(p.v, 0)}`,
  });
  // No load average at all (Windows): one line in its place, never a chart
  // of zeros. A gap in an otherwise loaded series stays a gap.
  if (series.some(p => isNum(p.load1))) {
    chartPanel(grid, `Load (1 min) · ${host.cores || '?'} cores`, series.map(p => ({ t: p.t, v: p.load1 })), {
      from, to, fmt: v => v.toFixed(1), bucket, latest: v => fmtNum(v, 1), cell: v => fmtNum(v, 2), tip: p => `load ${fmtNum(p.v, 2)}`,
    });
  } else {
    grid.appendChild(ui.panel(`Load · ${host.cores || '?'} cores`,
      h('div', { 'data-scope': 'no-load' }, kit.emptyState({ text: `${noLoadText(host)}. ${host.os === 'windows' ? NO_LOAD_INFO : 'This machine reported no load average.'}`, inline: true }))));
  }
  chartPanel(grid, 'Average busy runners', series.map(p => ({ t: p.t, v: p.busy_runners })), {
    from, to, max: Math.max(1, m.runners.total), integer: true, bucket, latest: v => fmtNum(v, 1), cell: v => fmtNum(v, 2), tip: p => `average busy ${fmtNum(p.v, 1)}`,
  });
}

// Runner inventory: four plain columns; scope, GitHub status, version and
// the directory id sit behind each runner's InfoTip (D25).
// Runner orders (#192): whether the dashboard may add runners here, and the
// on-machine command that allows (or undoes) it.
function ordersPanel(m) {
  const o = m.runner_orders;
  if (!o) return null;
  return ui.panel('Runner orders', h('div', { class: 'orders-body', 'data-scope': 'runner-orders' },
    h('p', null, ordersSentence(o)), degradedWords(o) ? h('p', { class: 'attention' }, degradedWords(o)) : null, ordersHelp(o, { id: 'machine-orders', lead: false, pool: poolLabels(m.host) })));
}

function runnersPanel(m) {
  const runners = m.runner_list || [];
  const machineOnline = m.status !== 'offline';
  // Where a runner is registered: GitHub's record wins over the agent's.
  const elsewhere = r => (r.github_scope
    ? `The agent reports this runner as registered to ${r.scope}; GitHub lists it as an org runner of ${r.github_scope}. Shown as GitHub lists it.` : null);
  const details = r => kit.infoTip(kit.tipFacts([
    ['Scope', r.github_scope || r.scope || kit.dash()],
    r.github_scope ? ['Agent reports', r.scope] : null,
    ['GitHub', r.github_status || kit.dash()],
    ['Version', r.version || kit.dash()],
    ['Directory ID', r.root_hash],
    r.name ? null : ['Name', 'Not readable. On the machine: agentsmith runner observe <root> --name NAME'],
  ]), { label: `Details for ${r.name || 'unnamed runner'}` });
  const cols = [
    { label: 'Runner', cls: 'nowrap', cell: r => [h('span', { class: 'runner-name' },
      r.name ? h('span', { class: 'mono' }, r.name) : h('span', { class: 'muted' }, 'Unnamed runner'), details(r)),
      elsewhere(r) ? h('div', { class: 'small muted runner-note', 'data-scope': 'runner-registration' }, elsewhere(r)) : null] },
    { label: 'Status', cell: r => runnerPill(r, machineOnline) },
    { label: 'Management', cell: r => (r.managed ? h('span', { class: 'chip' }, 'Managed') : h('span', { class: 'chip quiet' }, 'Read-only')) },
    { label: 'Labels', cell: r => {
      const tags = list => list.map(l => h('span', { class: 'tag' }, l));
      if (r.labels_unknown) {
        // What is known of them, why the rest is not, and what would fix it.
        const proven = r.proven_labels || [];
        const why = unknownReason({ scope: r.github_scope || r.scope, reason: r.labels_unknown });
        return h('div', { 'data-scope': 'runner-labels-unknown' },
          proven.length ? h('span', null, tags(proven)) : null,
          h('div', { class: 'small muted runner-note' }, proven.length ? 'From jobs it ran; it may have others. ' : 'Labels not known. ',
            `${why[0].toUpperCase()}${why.slice(1)}.`));
      }
      const labels = (r.labels && r.labels.length ? r.labels : r.github_labels) || [];
      return labels.length ? h('span', null, tags(labels)) : null;
    } },
  ];
  return ui.panel(`Runners · ${runners.length}`,
    runners.length ? ui.table(cols, runners) : kit.emptyState({ text: 'No runners on this machine.', inline: true }),
    { flush: true });
}

export function jobsPanel(m, win) {
  const jobs = m.recent_jobs || [];
  const stats = m.job_stats || {};
  const windowLabel = WIN_WORDS[win] || `last ${win}`;
  const facts = [
    ['Jobs started', fmtNum(stats.started)],
    ['Average', isNum(stats.duration_mean_s) ? fmtDur(stats.duration_mean_s) : null],
    ['Median', isNum(stats.duration_p50_s) ? fmtDur(stats.duration_p50_s) : null],
    ['p95', isNum(stats.duration_p95_s) ? fmtDur(stats.duration_p95_s) : null],
    ['p99', isNum(stats.duration_p99_s) ? fmtDur(stats.duration_p99_s) : null],
  ];
  const report = h('div', { class: 'panel-body machine-job-report' },
    h('p', { class: 'muted small' }, `Jobs attributed to this machine · ${windowLabel}`),
    stats.started ? h('dl', { class: 'machine-job-stats' }, facts.map(([label, value]) =>
      h('div', null, h('dt', { class: 'muted small' }, label), h('dd', { class: 'mono' }, value ?? kit.dash())))) : null,
    stats.started ? h('p', { class: 'muted small' },
      `Execution time from start to finish · ${fmtNum(stats.timed)} of ${fmtNum(stats.started)} jobs timed`,
      stats.started > jobs.length ? ` · Showing the latest ${jobs.length}` : null) : null);
  // The table's open jobs say what time they had, this line when (#507).
  const old = jobs.find(j => j.last_known && j.confirmed_at);
  if (old) report.appendChild(h('p', { class: 'small', 'data-scope': 'machine-jobs-stale' }, `Open jobs are last known, ${asOf(old.confirmed_at)}: GitHub sync is not current.`));
  return ui.panel('Recent jobs', [report, jobs.length ? ui.jobsTable(jobs, { machine: true }) : kit.emptyState({
    text: 'No attributed GitHub jobs with a recorded start in this window. Jobs awaiting attribution may be missing.',
    inline: true,
  })], { flush: true, right: jobs.length ? h('a', {
    href: `#/jobs?machine=${encodeURIComponent(m.id)}&window=${encodeURIComponent(win)}`,
    title: 'Jobs uses creation time and the current project filter',
    class: 'small',
  }, 'Browse in Jobs') : null });
}

export function view(ctx, m) {
  const main = ctx.main;
  const win = m.window || ui.windowOf(ctx, '24h', ui.SAMPLE_WINDOWS);
  document.title = `${m.display_name} · AgentSmith`;
  for (const el of header(ctx, m, win)) main.appendChild(el);
  const drainLine = drainBox(m);
  if (drainLine) main.appendChild(drainLine);
  const drain = drainPanel(m);
  if (drain) main.appendChild(drain);
  main.appendChild(agentPanel(m));
  main.appendChild(tiles(m));
  if (m.machine_timing?.length) main.appendChild(recentTiming(m));
  const disks = disksPanel(m);
  if (disks) main.appendChild(disks);
  const cores = coresPanel(m);
  if (cores) main.appendChild(cores);
  charts(ctx, main, m, win);
  main.appendChild(runnersPanel(m));
  const orders = ordersPanel(m);
  if (orders) main.appendChild(orders);

  main.appendChild(jobsPanel(m, win));
}

// A modal <dialog>. The page refresh waits while it is open.
function dialog(ctx, titleText, body, buttons) {
  const d = h('dialog', { class: 'dlg', 'aria-label': titleText },
    h('h2', null, titleText), body, h('div', { class: 'dlg-actions' }, buttons));
  // Closing (Cancel, Esc, Save) returns focus to the Manage button.
  d.addEventListener('close', () => {
    ctx.paused = false;
    d.remove();
    const manage = ctx.main.querySelector('[data-key="machine:manage"]');
    if (manage && location.hash.startsWith('#/machines/')) manage.focus();
  });
  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();
  return d;
}

function hostFacts(m) {
  const host = m.host || {};
  const facts = [
    ['Hostname', host.hostname],
    ['OS / arch', h('span', { class: 'machine-os' }, osIcon(host.os, { labelled: false }), `${osLabel(host.os)} ${host.arch || ''}`)],
    ['CPU', host.cpu_model ? `${host.cpu_model} · ${host.cores} cores` : host.cores ? `${host.cores} cores` : null],
    ['Memory', isNum(host.mem_total) && host.mem_total > 0 ? fmtBytes(host.mem_total) : null],
    ['Kernel', host.kernel || null],
    ['Uptime', isNum(host.uptime_s) ? fmtDur(host.uptime_s) : null],
    ['Agent', host.agent_version || null],
    ['Protocol', m.agent && m.agent.protocol_version ? String(m.agent.protocol_version) : null],
    ['Enrolled', ago(m.created_at)],
    ['Last seen', ago(m.last_seen_at)],
  ];
  return h('dl', { class: 'kv' }, facts.map(([k, v]) => [h('dt', null, k), h('dd', null, v === null || v === undefined || v === '' ? kit.dash() : v)]));
}

function renameDialog(ctx, m) {
  const msg = h('div', { class: 'msg', role: 'status' });
  const input = h('input', { type: 'text', value: m.display_name, maxlength: 64, 'aria-label': 'Display name', required: true });
  const cancel = h('button', { type: 'button', class: 'btn' }, 'Cancel');
  const save = h('button', { type: 'button', class: 'btn primary' }, withIcon('save', 'Save'));
  const form = h('form', { class: 'dlg-form' }, h('label', { class: 'flabel' }, 'Display name'), input, msg);
  const d = dialog(ctx, `Rename ${m.display_name}`, form, [cancel, save]);
  cancel.addEventListener('click', () => d.close());
  const submit = async e => {
    e.preventDefault();
    const name = input.value.trim();
    if (!name) { msg.className = 'msg err'; msg.textContent = 'Enter a name.'; return; }
    save.disabled = true;
    try {
      let saved;
      try {
        saved = await api.renameMachine(m.id, name);
      } catch (err) {
        // Its price goes by its name, and machines are started automatically.
        if (err.code !== 'wrong_password') throw err;
        const done = await confirmPassword({ ctx, opener: save, confirmLabel: 'Rename', detail: 'With this name the machine has a lower price, or its first one.',
          why: 'Asked again so a signed-in browser alone cannot raise what automatically started machines may cost.',
          action: password => api.renameMachine(m.id, name, password) });
        if (!done) { save.disabled = false; return; }
        saved = done.value;
      }
      const shown = (saved && saved.display_name) || name;
      m.display_name = shown;
      if (ctx.data) ctx.data.display_name = shown;
      const h1 = ctx.main.querySelector('[data-crumb-current]');
      if (h1) h1.textContent = shown;
      document.title = `${shown} · AgentSmith`;
      d.close();
    } catch (err) {
      msg.className = 'msg err'; msg.textContent = err.message;
      save.disabled = false;
    }
  };
  form.addEventListener('submit', submit);
  save.addEventListener('click', submit);
  input.select();
}

// Disconnect (revoke) confirmation: what happens in two status rows, and an
// explicit Cancel that has focus by default (D27). Enabled when the machine
// is drained by the one rule; otherwise it shows the drain state and needs
// "Disconnect without draining", which sends force (SPEC §3.4).
function disconnectState(m) {
  const d = m.drain;
  if (!d) return m.returning ? 'Returning: waiting for agent' : 'Serving: runners still take jobs';
  if (d.state === 'drained' && d.stale) return `Last known: drained ${dr.clock(d.drained_at || d.reported_at)}`.trim();
  return dr.lineOf(d);
}

function disconnectDialog(ctx, m) {
  const msg = h('div', { class: 'msg', role: 'status' });
  const cancel = h('button', { type: 'button', class: 'btn', autofocus: true }, 'Cancel');
  const go = h('button', { type: 'button', class: 'btn danger-solid' }, withIcon('ban', 'Disconnect'));
  const safe = dr.safeToReboot(m.drain);
  let force = null;
  if (!safe) {
    force = h('input', { type: 'checkbox', 'data-key': 'disconnect:force' });
    go.disabled = true;
    force.addEventListener('change', () => { go.disabled = !force.checked; });
  }
  const body = h('div', null,
    safe ? null : h('p', { class: 'dlg-state', 'data-scope': 'disconnect:state' },
      m.drain && m.drain.state === 'drained' && m.drain.stale ? pill('offline', disconnectState(m)) : dr.drainChip(m) || pill('neutral', disconnectState(m))),
    h('ul', { class: 'dlg-facts' },
      h('li', null, icon('offline'), h('span', null, 'Monitoring stops')),
      h('li', null, icon('pass'), h('span', null, 'Runners keep running'))),
    force ? h('label', { class: 'dlg-check' }, force, h('span', null, 'Disconnect without draining')) : null,
    msg);
  const d = dialog(ctx, `Disconnect ${m.display_name}?`, body, [cancel, go]);
  cancel.focus();
  cancel.addEventListener('click', () => d.close());
  go.addEventListener('click', async () => {
    go.disabled = true; cancel.disabled = true;
    try {
      await api.revokeMachine(m.id, !!(force && force.checked));
      d.close();
      location.hash = '#/machines';
    } catch (err) {
      msg.className = 'msg err'; msg.textContent = err.message;
      go.disabled = !!force && !force.checked; cancel.disabled = false;
    }
  });
}

// Drain dialog (SPEC §7): two choices, neither preselected; the fixed line
// above the button; Drain stays disabled until a choice is picked. With a
// current drain it changes how the drain ends (the current choice is shown
// and Save waits for the other one).
function drainDialog(ctx, m, current) {
  const msg = h('div', { class: 'msg', role: 'status' });
  const cancel = h('button', { type: 'button', class: 'btn' }, 'Cancel');
  const go = h('button', { type: 'button', class: 'btn primary', disabled: true },
    withIcon('circle-pause', current ? 'Save' : 'Drain'));
  const choice = (value, label) => {
    const input = h('input', { type: 'radio', name: 'drain-until', value, checked: value === current, 'data-key': `drain:until:${value}` });
    input.addEventListener('change', () => { go.disabled = !input.checked || value === current; });
    return h('label', null, input, h('span', null, label));
  };
  const body = h('form', { class: 'dlg-form' },
    h('fieldset', { class: 'dlg-choices' }, h('legend', null, 'Drain ends'),
      choice('reboot', dr.untilWords('reboot')), choice('undrain', dr.untilWords('undrain'))),
    h('p', { class: 'dlg-line' }, dr.WAITS_LINE),
    msg);
  const d = dialog(ctx, current ? `Change how ${m.display_name}'s drain ends` : `Drain ${m.display_name}?`, body, [cancel, go]);
  cancel.focus();
  cancel.addEventListener('click', () => d.close());
  const submit = async e => {
    e.preventDefault();
    const picked = body.querySelector('input[name="drain-until"]:checked');
    if (!picked || picked.value === current) return;
    go.disabled = true; cancel.disabled = true;
    try {
      await api.drainMachine(m.id, picked.value);
      d.close();
      ctx.reload({ quiet: true, force: true });
    } catch (err) {
      msg.className = 'msg err'; msg.textContent = err.message;
      go.disabled = false; cancel.disabled = false;
    }
  };
  body.addEventListener('submit', submit);
  go.addEventListener('click', submit);
}

// Undrain: never refused; stopped runners start again.
function undrainDialog(ctx, m) {
  const msg = h('div', { class: 'msg', role: 'status' });
  const cancel = h('button', { type: 'button', class: 'btn' }, 'Cancel');
  const go = h('button', { type: 'button', class: 'btn primary' }, withIcon('circle-play', 'Undrain'));
  const body = h('div', null,
    h('ul', { class: 'dlg-facts' },
      h('li', null, icon('pass'), h('span', null, 'Stopped runners start again')),
      h('li', null, icon('running'), h('span', null, 'Busy runners were never touched'))),
    msg);
  const d = dialog(ctx, `Undrain ${m.display_name}?`, body, [cancel, go]);
  cancel.focus();
  cancel.addEventListener('click', () => d.close());
  go.addEventListener('click', async () => {
    go.disabled = true; cancel.disabled = true;
    try {
      await api.undrainMachine(m.id);
      d.close();
      ctx.reload({ quiet: true, force: true });
    } catch (err) {
      msg.className = 'msg err'; msg.textContent = err.message;
      go.disabled = false; cancel.disabled = false;
    }
  });
}

// Manage menu: Rename, Host details, Drain or Undrain, Disconnect (D20, §7).
// Mark an offline machine as stopped on purpose, or take any mark back. A
// refused machine's agent still calls, so it takes no mark.
function stopMarkItems(ctx, m) {
  if (m.status !== 'offline' || ag.isRefused(m)) return [];
  const on = !m.stopped;
  const run = async () => {
    try {
      await (on ? api.markStopped(m.id) : api.clearStopped(m.id));
      ctx.reload();
    } catch (err) {
      const close = h('button', { type: 'button', class: 'btn' }, 'Close');
      const d = dialog(ctx, 'Stopped mark not changed', h('p', { class: 'msg err', role: 'status' }, err.message), [close]);
      close.addEventListener('click', () => d.close());
    }
  };
  return [on ? ['circle-pause', 'Mark as stopped', run] : ['circle-play', 'Clear stopped mark', run]];
}

function manageMenu(ctx, m) {
  const dm = m.drain;
  const drainItems = !dm
    ? [['circle-pause', 'Drain…', () => drainDialog(ctx, m, null)]]
    : [
      dm.state === 'overridden'
        ? ['circle-pause', 'Drain again…', () => drainDialog(ctx, m, null)]
        : ['circle-pause', 'Change how it ends…', () => drainDialog(ctx, m, dm.until)],
      ['circle-play', 'Undrain…', () => undrainDialog(ctx, m)],
    ];
  const items = [
    ['pencil', 'Rename…', () => renameDialog(ctx, m)],
    ['server', 'Host details', () => {
      const close = h('button', { type: 'button', class: 'btn' }, 'Close');
      const d = dialog(ctx, `${m.display_name} host`, hostFacts(m), [close]);
      close.addEventListener('click', () => d.close());
    }],
    ...drainItems,
    ...stopMarkItems(ctx, m),
    ['ban', 'Disconnect machine…', () => disconnectDialog(ctx, m), 'danger'],
  ];
  const menu = h('div', { class: 'menu-pop', role: 'menu', hidden: true });
  const btn = h('button', { type: 'button', class: 'btn', 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'data-key': 'machine:manage' }, withIcon('settings', 'Manage'));
  const wrap = h('div', { class: 'menu' }, btn, menu);
  const close = (focus = false) => {
    if (menu.hidden) return;
    menu.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    ctx.paused = false;
    document.removeEventListener('pointerdown', outside, true);
    if (focus) btn.focus();
  };
  const outside = e => { if (!wrap.contains(e.target)) close(); };
  const open = () => {
    menu.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    ctx.paused = true;
    document.addEventListener('pointerdown', outside, true);
    menu.querySelector('button').focus();
  };
  for (const [ico, label, run, kind] of items) {
    const it = h('button', { type: 'button', role: 'menuitem', class: ['menu-item', kind || null] }, lucide(ico), h('span', null, label));
    it.addEventListener('click', () => { close(); run(); });
    menu.appendChild(it);
  }
  btn.addEventListener('click', () => (menu.hidden ? open() : close()));
  wrap.addEventListener('keydown', e => {
    if (menu.hidden) return;
    const its = [...menu.querySelectorAll('.menu-item')];
    const i = its.indexOf(document.activeElement);
    if (e.key === 'Escape') { e.preventDefault(); close(true); } else if (e.key === 'ArrowDown') { e.preventDefault(); its[(i + 1) % its.length].focus(); } else if (e.key === 'ArrowUp') { e.preventDefault(); its[(i - 1 + its.length) % its.length].focus(); }
  });
  wrap.addEventListener('focusout', e => { if (e.relatedTarget && !wrap.contains(e.relatedTarget)) close(); });
  return wrap;
}
