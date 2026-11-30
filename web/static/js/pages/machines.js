// Machines: one row per enrolled machine. Each resource cell is the current
// value plus its 24 h hourly trend on a shared 0–100% scale (issue #69).
import { h, fmtPct, fmtBytes, isNum, na, fmtAgo, fmtISO, osLabel } from '../dom.js';
import { api } from '../api.js';
import { sparkTrend } from '../charts.js';
import { machinePill, icon } from '../status.js';
import * as ui from '../ui.js';
import * as projects from '../projects.js';
import * as kit from '../kit/index.js';
import { osIcon } from '../icons/platform.js';
import * as ag from '../agent.js';
import { drainChip } from '../drain.js';
import { openAddMachine } from '../addmachine.js';
import { isHighlighted } from '../joined.js';
import { reservedWords, RESERVED_RULE, machineWaitingWords, idleWords, pressureWords } from '../waiting.js';

export const refreshMs = 30000;
export const title = () => 'Machines';

export async function load(ctx) {
  // The release only decides which upgrade command to show; the page works
  // without it (and against a server that predates it).
  const sel = await projects.selection(ctx);
  const [list, release] = await Promise.all([api.machines(sel.repos), api.release().catch(() => null)]);
  return { ...list, release, sel };
}

// With a project filter every machine stays listed; one that serves none of
// the filtered repos is dimmed and says so to screen readers (SPEC §7.1).
const notServing = m => m.serves_filter === false;

// Add machine opens its dialog here; ?add=1 (links from other pages) opens
// it once on arrival.
function addButton(ctx, primary) {
  const b = kit.action({ label: 'Add machine', icon: 'plus', primary, onClick: () => openAddMachine(ctx, { opener: b }) });
  b.dataset.key = 'machines:add';
  return b;
}

function openFromQuery(ctx, main) {
  if (ctx.query.get('add') !== '1') return;
  ctx.query.delete('add');
  history.replaceState(null, '', location.hash.replace(/([?&])add=1&?/, '$1').replace(/[?&]$/, ''));
  openAddMachine(ctx, { opener: main.querySelector('[data-key="machines:add"]') });
}

function pctOf(used, total) {
  return isNum(used) && isNum(total) && total > 0 ? (used / total) * 100 : null;
}

// One spark series as [{t, v}], aligned with spark_t (SPEC §5).
function series(m, key) {
  const t = m.spark_t || [], v = m[key] || [];
  return v.length === t.length ? t.map((tt, i) => ({ t: tt, v: v[i] })) : [];
}

// Current % + 24 h trend. Above 75% warns, above 90% is bad (online only).
// Offline rows show the last-known value, muted and unjudged.
function trendCell(m, label, pct, key, detail) {
  const offline = m.status === 'offline';
  const level = offline ? null : ui.levelOf(pct, 75, 90);
  const to = Date.now();
  return h('span', { class: ['trend-cell', offline ? 'stale' : null], title: offline && isNum(pct) ? `Last reported ${fmtAgo(m.last_seen_at)}` : detail || null },
    sparkTrend(series(m, key), { label, from: to - 24 * 3600 * 1000, to, muted: offline, key: `spark:${m.id}:${key.replace('_spark', '')}` }),
    h('span', { class: 'trend-now' }, isNum(pct) ? fmtPct(pct, 0) : kit.dash()),
    h('span', { class: 'trend-flag' }, level ? ui.flag(level, level === 'fail' ? 'above 90%' : 'above 75%') : null));
}

function statusCell(m) {
  const chip = drainChip(m);
  let base;
  if (ag.isRefused(m)) base = h('span', { class: 'status-cell refused' }, ag.refusedPill(m), h('span', { class: 'status-times' }, ag.refusedTimes(m)));
  else if (m.status !== 'offline') base = machinePill(m.status);
  else {
    base = h('span', { class: 'status-cell' }, machinePill('offline'),
      m.last_seen_at ? h('span', { class: 'seen-badge', title: fmtISO(m.last_seen_at) }, `last seen ${fmtAgo(m.last_seen_at)}`) : null);
  }
  // Drain is a second fact beside the status (SPEC §5.2), on its own line.
  return chip ? h('span', { class: 'status-stack' }, base, chip) : base;
}

// Busy of online, now. An offline machine has no current count. Reserved
// runners and idle ones that can't take the jobs waiting now get a second
// line (SPEC.md §7 "Waiting jobs"): "2 of 3" is not 1 free slot for them.
function runnersCell(m) {
  if (m.status === 'offline') return h('span', { title: `${m.runners.total} runners, none online` }, kit.dash());
  const count = h('span', { class: 'nowrap', title: `${m.runners.total} runners in total` },
    String(m.runners.busy), h('span', { class: 'muted' }, ` of ${m.runners.online}`));
  // Short in the cell so the table fits at 1280 px; the tip says it in full.
  // Its part in the jobs waiting now (#187): runners that match them (and
  // this machine's pressure), or why its idle runners can't take them.
  const l = m.latest;
  const diskPct = l && l.disk_total ? (l.disk_used / l.disk_total) * 100 : null;
  const waiting = machineWaitingWords(m.waiting);
  const notes = [
    m.runners.reserved > 0 && !(m.waiting && m.waiting.idle || []).some(it => it.reason === 'release_only') ? `${m.runners.reserved} reserved` : null,
    waiting || (m.idle_cant_take > 0 ? `${m.idle_cant_take} can't take waiting` : null),
  ].filter(Boolean);
  if (!notes.length) return count;
  const mw = m.waiting;
  const tip = [
    m.runners.reserved > 0 ? `${reservedWords(m.runners.reserved, m.reserved_labels)}. ${RESERVED_RULE}` : null,
    mw && mw.match_runners ? `${mw.match_runners} of its runners can take jobs waiting now, ${mw.match_busy} busy${(mw.pressure || []).length ? `; it is ${pressureWords({ pressure: mw.pressure, disk_pct: diskPct })} (agent-reported)` : ''}.` : null,
    ...((mw && mw.idle) || []).map(it => `${idleWords(it)}: can't take the jobs waiting now.`),
    !mw && m.idle_cant_take > 0 ? `${m.idle_cant_take} idle, can't take the jobs waiting now (labels or repo don't match).` : null,
  ].filter(Boolean).join('\n');
  return h('span', { class: ['status-stack', 'end'], 'data-scope': `runners-notes:${m.id}`, title: tip }, count, notes.map(n => h('span', { class: 'muted small runners-note' }, n)));
}

const colHead = (label, sub) => [label, h('div', { class: 'th-sub' }, sub)];

// Agent: the version and a marker in words; no marker when current. A row
// the installer line cannot fix says what can, in one line.
function agentCell(m, rel) {
  const a = ag.agentOf(m);
  const version = a.version || m.host.agent_version;
  const rem = ag.remedyFor(m, rel);
  return h('span', { class: 'agent-cell' },
    h('span', { class: 'agent-ver' }, version ? h('span', { class: 'mono' }, version) : kit.dash(), ag.driftMarker(m)),
    rem && rem.text ? h('div', { class: 'small muted agent-remedy' }, rem.text) : null);
}

// Above the table, only when something is off: how many agents are behind,
// how many are refused, and the one command (or why there is none).
function driftLine(items, rel) {
  const behind = items.filter(ag.isBehind).length;
  const refused = items.filter(ag.isRefused).length;
  if (!behind && !refused) return null;
  const serverVersion = rel && rel.version ? ` (${rel.version})` : '';
  const parts = [];
  if (behind) parts.push(`${behind} of ${items.length} ${items.length === 1 ? 'agent' : 'agents'} ${behind === 1 ? 'is' : 'are'} behind this server${serverVersion}`);
  if (refused) parts.push(`${refused} upgrade required`);
  const rem = ag.fleetRemedy(items, rel);
  return h('section', { class: 'drift-box', 'data-scope': 'agent-drift', 'aria-label': 'Agent versions' },
    h('div', { class: 'drift-head' }, h('span', { class: ['drift-shape', refused ? 'fail' : 'warn'] }, icon(refused ? 'fail' : 'warn')), h('span', null, parts.join(' · '))),
    ag.remedyNode(rem, 'upgrade-command'));
}

export function view(ctx, data) {
  const main = ctx.main;
  const items = data.items || [];
  if (!items.length) {
    main.appendChild(ui.pageHead(ctx, 'Machines'));
    main.appendChild(h('div', { class: 'panel' }, kit.emptyState({ text: 'No machines yet.', action: addButton(ctx, true) })));
    openFromQuery(ctx, main);
    return;
  }
  main.appendChild(ui.pageHead(ctx, 'Machines', projects.picker(ctx, data.sel), addButton(ctx, false)));
  const filtered = projects.chip(ctx, data.sel);
  if (filtered) main.appendChild(filtered);
  openFromQuery(ctx, main);
  const filterOn = !!(data.sel && data.sel.repos.length);
  const online = items.filter(m => m.status !== 'offline').length;
  const rel = data.release || null;
  const drift = driftLine(items, rel);
  if (drift) main.appendChild(drift);
  const cols = [
    { label: 'Machine', cls: 'nowrap', cell: m => h('span', null,
      h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.display_name || m.host.hostname || m.id),
      notServing(m) ? h('span', { class: 'sr' }, ' (not serving the filter)') : null,
      h('div', { class: 'small faint mono machine-os' }, osIcon(m.host.os, { labelled: false }), `${osLabel(m.host.os)} ${m.host.arch || ''}`)) },
    // A row dimmed by the project filter keeps its warnings legible.
    { label: 'Status', cls: 'nowrap keep-contrast', cell: statusCell },
    { label: 'Agent', cls: 'nowrap keep-contrast', cell: m => agentCell(m, rel) },
    { label: colHead('Busy runners', 'of online'), num: true, cell: runnersCell },
    { label: colHead('CPU', 'last 24h · now'), num: true, cls: 'trend-td', cell: m => trendCell(m, 'CPU', m.latest ? m.latest.cpu_pct : null, 'cpu_spark') },
    { label: colHead('RAM', 'last 24h · now'), num: true, cls: 'trend-td', cell: m => trendCell(m, 'RAM',
      m.latest ? pctOf(m.latest.mem_used, m.host.mem_total) : null, 'mem_spark',
      m.latest ? `${fmtBytes(m.latest.mem_used)} of ${fmtBytes(m.host.mem_total)}` : null) },
    { label: colHead('Disk', 'last 24h · now'), num: true, cls: 'trend-td', cell: m => trendCell(m, 'Disk',
      m.latest ? pctOf(m.latest.disk_used, m.latest.disk_total) : null, 'disk_spark',
      m.latest ? `${fmtBytes(m.latest.disk_used)} of ${fmtBytes(m.latest.disk_total)}` : null) },
    { label: [h('span', { class: 'th-tip' }, '24h utilization', kit.infoTip('Busy runner time ÷ online runner time over the last 24 hours.', { label: 'About 24h utilization' }))],
      num: true, cell: m => (isNum(m.utilization_pct) ? h('span', { class: m.status === 'offline' ? 'muted' : null }, fmtPct(m.utilization_pct, 0)) : na()) },
  ];
  const serving = items.filter(m => m.serves_filter === true).length;
  const title = `${items.length} machines · ${online} online${filterOn ? ` · ${serving} serving ${projects.label(data.sel.repos)}` : ''}`;
  main.appendChild(ui.panel(title,
    ui.table(cols, items, { rowHref: m => `#/machines/${encodeURIComponent(m.id)}`, rowClass: m => [m.status === 'offline' ? 'offline-row' : '', isHighlighted(m.id) ? 'row-new' : '', notServing(m) ? 'not-serving' : ''].filter(Boolean).join(' ') || null }), { flush: true }));
  if (filterOn) main.appendChild(h('p', { class: 'small muted', 'data-scope': 'machines-fleet-wide' }, 'CPU, RAM, disk and utilization are per machine, for all its work: ', projects.fleetWide()));
}
