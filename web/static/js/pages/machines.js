// Machines: one row per enrolled machine. Each resource cell is the current
// value plus its 24 h hourly trend on a shared 0–100% scale (issue #69).
import { replaceCurrent } from '../navstate.js';
import { h, fmtPct, fmtBytes, isNum, na, fmtAgo, fmtISO, osLabel } from '../dom.js';
import { api } from '../api.js';
import { sparkTrend } from '../charts.js';
import { machinePill, stoppedPill, runnerPill, icon, pill, STOPPED_RULE } from '../status.js';
import * as ui from '../ui.js';
import * as projects from '../projects.js';
import * as labels from '../runnerlabels.js';
import * as kit from '../kit/index.js';
import { osIcon } from '../icons/platform.js';
import { loadLine } from '../load.js';
import * as ag from '../agent.js';
import { drainChip } from '../drain.js';
import { openAddMachine } from '../addmachine.js';
import { isHighlighted } from '../joined.js';
import { asOf } from '../stale.js';
import { clockOrStamp } from '../clock.js';
import { reservedWords, RESERVED_RULE, machineWaitingWords, machineWaitingTip, noAgentUnknownWords, oldListWords } from '../waiting.js';
import { alertOf, alertKind, alertWords, diskLevel, slowWords, fullestDisk, swapWords } from '../pressure.js';
import { ordersShort, ordersWords, ordersHelp, poolLabels } from '../consent.js';

export const refreshMs = 30000;
export const title = () => 'Machines';

export async function load(ctx) {
  // The release only decides which upgrade command to show; the page works
  // without it (and against a server that predates it).
  const sel = await projects.selection(ctx);
  const labelSel = labels.selection(ctx, sel.repos);
  const [list, release] = await Promise.all([
    api.machines(sel.repos, { labels: labelSel.selected, groups: labelSel.groups }), api.release().catch(() => null),
  ]);
  return { ...list, release, sel, labelSel };
}

// With a project filter every machine stays listed; one that serves none of
// the filtered repos is dimmed and says so to screen readers (SPEC §7.1).
const notServing = m => m.serves_filter === false;

// The quick filter (?status=): a busy machine is online, every other status
// is Machine.status as the server gives it.
const STATUSES = [
  { key: 'all', label: 'All', has: () => true },
  { key: 'online', label: 'Online', has: m => m.status !== 'offline' },
  { key: 'offline', label: 'Offline', has: m => m.status === 'offline' },
];
const statusOf = ctx => STATUSES.find(s => s.key === ctx.query.get('status')) || STATUSES[0];

function statusFilter(ctx, items, matching, current) {
  return h('div', { class: 'seg', role: 'group', 'aria-label': 'Machine status' }, STATUSES.map(s => h('button', {
    type: 'button',
    class: s === current ? 'on' : null,
    'aria-pressed': s === current ? 'true' : 'false',
    'data-key': `machines:status:${s.key}`,
    onclick: () => ctx.setFilter({ status: s.key === 'all' ? null : s.key }, { said: `${s.label} machines shown` }),
  }, `${s.label} ${(s.key === 'all' ? items : matching.filter(s.has)).length}`)));
}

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
  replaceCurrent(ctx.nav, history.state, location.hash.replace(/([?&])add=1&?/, '$1').replace(/[?&]$/, ''));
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
// opts.level overrides the 75/90 flag (RAM and disk use the pressure
// thresholds, SPEC.md §6); opts.why its words; opts.sub a second line.
function trendCell(m, label, pct, key, detail, opts = {}) {
  const offline = m.status === 'offline';
  const level = offline ? null : ('level' in opts ? opts.level : ui.levelOf(pct, 75, 90));
  const to = Date.now();
  return h('span', { class: ['trend-cell', offline ? 'stale' : null], title: offline && isNum(pct) ? `Last reported ${fmtAgo(m.last_seen_at)}` : detail || null },
    sparkTrend(series(m, key), { label, from: to - 24 * 3600 * 1000, to, muted: offline, key: `spark:${m.id}:${key.replace('_spark', '')}` }),
    h('span', { class: 'trend-now' }, isNum(pct) ? fmtPct(pct, 0) : kit.dash()),
    h('span', { class: 'trend-flag' }, level ? ui.flag(level, opts.why || (level === 'fail' ? 'above 90%' : 'above 75%')) : null),
    opts.sub ? h('span', { class: 'trend-sub small muted' }, opts.sub) : null);
}

// CPU: its hover names the load, or "No load on Windows" (null load, never 0).
function cpuCell(m) {
  const l = m.latest;
  return trendCell(m, 'CPU', l ? l.cpu_pct : null, 'cpu_spark', l ? `${loadLine(l, m.host)} · ${m.host.cores || '?'} cores` : null);
}

// RAM: flagged only for memory pressure (sustained, SPEC.md §6), like
// MCP memory_pressure; swap shows under it, used / total or "no swap". An
// older agent sends no total: only 1 GiB or more in use shows. Agent-reported.
function ramCell(m) {
  const l = m.latest, a = alertOf(m, 'memory_pressure');
  const words = l ? swapWords(m.host, l) : null;
  return trendCell(m, 'RAM', l ? pctOf(l.mem_used, m.host.mem_total) : null, 'mem_spark',
    l ? `${fmtBytes(l.mem_used)} of ${fmtBytes(m.host.mem_total)}${words ? `, ${words}` : l.swap_used ? `, ${fmtBytes(l.swap_used)} swap` : ''} (agent-reported)` : null,
    { level: a ? alertKind(a) : null, why: !a ? null : isNum(a.mem_stall_pct) || isNum(a.mem_level) ? 'short of memory' : 'memory full and swapping', sub: words });
}

// Disk: the agent home's volume. The flag is the fullest disk's, at 90%
// (warning) and 95% (critical), like MCP disk_full; when that is another
// disk, its mount and % show under the value.
function diskCell(m) {
  const l = m.latest, pct = l ? pctOf(l.disk_used, l.disk_total) : null;
  const full = fullestDisk(l), level = diskLevel(full && full.pct);
  const other = full && !full.home ? `${full.mount} ${fmtPct(full.pct, 0)}` : null;
  const all = l && l.disks && l.disks.length ? l.disks.map(d => `${d.mount}: ${fmtBytes(d.used)} of ${fmtBytes(d.total)}`).join('\n') : null;
  return trendCell(m, 'Disk', pct, 'disk_spark', l ? `${all || `${fmtBytes(l.disk_used)} of ${fmtBytes(l.disk_total)}`} (agent-reported)` : null,
    { level, why: `${other ? `${full.mount} ` : ''}${level === 'fail' ? 'at or above 95%' : 'at or above 90%'}`, sub: other });
}

function statusCell(m) {
  const chip = drainChip(m);
  let base;
  if (ag.isRefused(m)) base = h('span', { class: 'status-cell refused' }, ag.refusedPill(m), h('span', { class: 'status-times' }, ag.refusedTimes(m)));
  else if (m.status !== 'offline') base = machinePill(m.status);
  else {
    base = h('span', { class: 'status-cell' }, m.stopped ? stoppedPill(m.stopped) : machinePill('offline'),
      m.last_seen_at ? h('span', { class: 'seen-badge', title: fmtISO(m.last_seen_at) }, `last seen ${fmtAgo(m.last_seen_at)}`) : null);
  }
  // Drain is a second fact beside the status (SPEC §5.2), on its own line;
  // so is "jobs slow" (job data, SPEC.md §6 "Machine pressure").
  const slow = alertOf(m, 'jobs_slow');
  const slowChip = slow ? h('span', { class: 'small muted jobs-slow', 'data-scope': `jobs-slow:${m.id}`, title: alertWords(slow).tip },
    pill('warn', slowWords(slow))) : null;
  if (!chip && !slowChip) return base;
  return h('span', { class: 'status-stack' }, base, chip, slowChip);
}

// Busy of online, now. An offline machine has no current count. Reserved
// runners and idle ones that can't take the jobs waiting now get a second
// line (SPEC.md §7 "Waiting jobs"): "2 of 3" is not 1 free slot for them.
// A machine's part in the jobs waiting now (#187), in the cell's short
// words: runners that match them, or why its idle runners can't take them.
// Its runners are live; the waiting jobs may be last known only (#507).
function waitingNote(m) {
  const words = machineWaitingWords(m.waiting), old = m.waiting && m.waiting.stale && m.waiting.as_of ? asOf(m.waiting.as_of) : '';
  return (words ? words + (old ? ` (jobs ${old})` : '') : '') || (m.idle_cant_take > 0 ? `${m.idle_cant_take} idle can't take the waiting jobs` : '');
}

// Runners that are down on a machine that is up: a fault, with the warning
// shape and colour the runner line uses.
const offlineFlag = n => h('span', { class: 'flag warn', 'data-scope': 'runners-offline' }, icon('warn'), ` ${n} offline`);

// A cell whose runners are held: the count, and the reason on a second small
// line like the other notes, so the table fits at 1280 px.
function heldCell(scope, runners, reason, title) {
  return h('span', { class: ['status-stack', 'end'], 'data-scope': scope, title }, h('span', { class: 'nowrap runners-held' }, runners), h('span', { class: 'muted small runners-note' }, reason));
}

// A drain holds the machine's runners, unless it was undone on the machine
// itself ("Undrained locally"): then they serve, and are down with the machine.
const holds = m => !!m.drain && m.drain.state !== 'overridden';

function runnersCell(m) {
  // Nothing of it is meant to run: the count and why, never "0 of 0" (#649).
  const all = m.runners.total, runners = `${all} ${all === 1 ? 'runner' : 'runners'}`;
  // Draining with nothing left running: held with the machine, never "0 of
  // 0". A drain comes before a stop mark, as in the server's counts.
  if (all > 0 && !m.runners.online && holds(m)) return heldCell(`runners-held:${m.id}`, runners, 'held: machine draining', 'The machine is draining: its runners take no new jobs until it serves again.');
  if (all > 0 && m.stopped) return heldCell(`runners-held:${m.id}`, runners, 'machine stopped on purpose', 'The machine was stopped on purpose. Its runners take no jobs until it is started again.');
  if (all > 0 && m.runners.stopped === all) return heldCell(`runners-held:${m.id}`, runners, all === 1 ? 'stopped on purpose' : 'all stopped on purpose', STOPPED_RULE);
  if (m.status === 'offline') return h('span', { title: `${m.runners.total} runners, none online` }, kit.dash());
  // Up, with runners that are all down and not known to be stopped on purpose:
  // said as it is, not as a machine without runners.
  if (all > 0 && !m.runners.online) {
    // Some stopped on purpose, the rest down: both numbers, each with its word.
    const held = m.runners.stopped || 0, down = all - held;
    const title = `${held ? `${held} stopped on purpose. The other ${down}: not` : 'Not'} stopped on purpose as far as the agent can tell: a runner counts as that only when its service is disabled. ${STOPPED_RULE}`;
    return held ? heldCell(`runners-down:${m.id}`, runners, [h('div', null, `${held} stopped on purpose`), h('div', null, offlineFlag(down))], title)
      : heldCell(`runners-down:${m.id}`, runners, h('span', { class: 'flag warn', 'data-scope': 'runners-offline' }, icon('warn'), ' none online'), title);
  }
  const count = h('span', { class: 'nowrap', title: `${m.runners.total} runners in total` },
    String(m.runners.busy), h('span', { class: 'muted' }, ` of ${m.runners.online}`));
  // Short in the cell so the table fits at 1280 px; the tip says it in full.
  // Its part in the jobs waiting now (#187): runners that match them (and
  // this machine's pressure), or why its idle runners can't take them.
  const waiting = waitingNote(m), old = m.waiting && m.waiting.stale && m.waiting.as_of ? asOf(m.waiting.as_of) : '';
  const stopped = m.runners.stopped || 0;
  // The rest that is down: a fault, unless the machine is draining.
  const off = holds(m) ? 0 : Math.max(0, m.runners.total - m.runners.online - stopped);
  const notes = [
    stopped > 0 ? [`${m.runners.online} online · ${stopped} stopped on purpose`, off ? [' · ', offlineFlag(off)] : null] : null,
    // Some down and none stopped on purpose: a fault, said in its colour.
    !stopped && off ? offlineFlag(off) : null,
    m.runners.reserved > 0 && !(m.waiting && m.waiting.idle || []).some(it => it.reason === 'release_only') ? `${m.runners.reserved} reserved for releases` : null,
    waiting,
  ].filter(Boolean);
  if (!notes.length) return count;
  const mw = m.waiting;
  const tip = [
    stopped > 0 ? `${m.runners.total} runners in total. ${STOPPED_RULE}` : null,
    !stopped && off ? `${m.runners.total} runners in total, ${off} not running. Not stopped on purpose as far as the agent can tell: a runner counts as that only when its service is disabled.` : null,
    m.runners.reserved > 0 ? `${reservedWords(m.runners.reserved, m.reserved_labels)}. ${RESERVED_RULE}` : null,
    old ? `The waiting jobs are last known, ${old}: GitHub sync is not current. The runners are live, from the agent.` : null,
    ...machineWaitingTip(mw, fullestDisk(m.latest)),
    !mw && m.idle_cant_take > 0 ? `${m.idle_cant_take} idle, can't take the waiting jobs (labels or repo don't match).` : null,
  ].filter(Boolean).join('\n');
  return h('span', { class: ['status-stack', 'end'], 'data-scope': `runners-notes:${m.id}`, title: tip }, count, notes.map(n => h('span', { class: 'muted small runners-note' }, n)));
}

const colHead = (label, sub, sub2) => [label, h('div', { class: 'th-sub' }, sub), sub2 ? h('div', { class: 'th-sub' }, sub2) : null];

// Agent: the version and a marker in words; no marker when current. A row
// the installer line cannot fix says what can, in one line.
function agentCell(m, rel) {
  const a = ag.agentOf(m);
  const version = a.version || m.host.agent_version;
  const rem = ag.remedyFor(m, rel);
  // Runner orders (#192): the state, and the command behind the tip.
  const o = m.runner_orders;
  const help = o ? ordersHelp(o, { id: `orders-${m.id}`, pool: poolLabels(m.host) }) : [];
  // Watch only is the usual state: a badge, the sentence in its tip. A
  // refusal (admission_closed) keeps its own short words.
  const watchOnly = !!o && o.state !== 'on' && !o.admission_closed;
  const orders = o ? h('div', { class: 'small muted runner-orders', 'data-scope': `runner-orders:${m.id}`, title: ordersWords(o) },
    watchOnly ? h('span', { class: 'chip quiet' }, 'Watch only') : ordersShort(o),
    help.length || watchOnly ? kit.infoTip([h('p', { class: 'small' }, ordersWords(o)), ...help], { label: `Runner orders on ${m.display_name}`, key: `orders:${m.id}` }) : null) : null;
  return h('span', { class: 'agent-cell' },
    h('span', { class: 'agent-ver' }, version ? h('span', { class: 'mono' }, version) : kit.dash(), ag.driftMarker(m)),
    rem && rem.text ? h('div', { class: 'small muted agent-remedy' }, rem.text) : null,
    orders);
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

// The online runners GitHub lists that no agent reports, by name (SPEC.md §3.5),
// so an expected temporary machine can be told from an unexpected runner. No
// panel when there are none and every runner list is known and current; a list
// that is not is said, never shown as none, and what an old one has is last
// known, never now. Names and labels are GitHub's free text.
function noAgentPanel(n) {
  if (!n) return null;
  const items = n.items || [], more = n.more || 0, unread = noAgentUnknownWords(n.no_agent_unknown), old = oldListWords(n);
  if (!items.length && !unread && !old) return null;
  const read = clockOrStamp(n.no_agent_as_of);
  const cols = [
    { label: 'Runner', cell: r => [h('span', { class: 'mono' }, r.name || kit.dash()), h('div', { class: 'small muted' }, `Registered to ${r.scope}`)] },
    { label: 'Status', cls: 'nowrap', cell: r => (old ? pill(r.busy ? 'running' : 'pass', `${r.busy ? 'busy' : 'idle'}, last known`, `As GitHub listed it at ${read}`) : runnerPill({ listener: true, busy: r.busy })) },
    { label: 'Labels', cell: r => (r.labels && r.labels.length ? h('span', null, r.labels.map(l => h('span', { class: 'tag' }, l))) : h('span', { class: 'muted' }, 'No labels')) },
  ];
  const notes = [
    items.length ? `Online runners that GitHub lists and no AgentSmith agent reports, such as temporary VMs.${old ? ` The ones shown are last known, as GitHub listed them at ${read}.` : read ? ` Status as of ${read}.` : ''}` : null,
    more ? `${more} more ${more === 1 ? 'is' : 'are'} not shown.` : null,
    old ? `${old}.` : null,
    unread ? `${unread}.` : null,
  ].filter(Boolean);
  return ui.panel('Runners without an agent', [
    items.length ? ui.table(cols, items, { rowKey: r => `no-agent:${r.scope}:${r.name}` }) : null,
    notes.map(t => h('div', { class: 'muted small cap-note', 'data-scope': 'no-agent-note' }, t)),
  ], { flush: true, right: items.length ? h('span', { class: 'small muted' }, `${items.length + more} online${old ? `, last known ${read}` : ''}`) : null });
}

export function view(ctx, data) {
  const main = ctx.main;
  const items = data.items || [];
  const { sel, labelSel } = data;
  const groupOn = !!labelSel?.groups.length;
  const byMachine = labels.matchInventory(labelSel) ? labelSel.byMachine || {} : null;
  const complete = labels.active(labelSel) && labels.complete(labelSel);
  const match = m => Object.hasOwn(byMachine || {}, m.id) ? byMachine[m.id] : null;
  // Runners whose labels are not known might match: such a machine is not dimmed.
  const dim = m => byMachine && complete ? !match(m) : !groupOn && notServing(m);
  const status = statusOf(ctx);
  // All lists and counts every machine; Online and Offline leave out the ones
  // the other filters dim.
  const matching = items.filter(m => !dim(m));
  main.appendChild(ui.pageHead(ctx, 'Machines', projects.picker(ctx, sel), labels.picker(ctx, labelSel), labels.groupPicker(ctx, labelSel), items.length ? statusFilter(ctx, items, matching, status) : null, items.length ? addButton(ctx, false) : null));
  const filters = labels.chips(ctx, projects.chip(ctx, sel), labelSel);
  if (filters) main.appendChild(filters);
  const labelStatus = labels.status(ctx, labelSel);
  if (labelStatus) main.appendChild(labelStatus);
  if (!items.length) {
    main.appendChild(h('div', { class: 'panel' }, kit.emptyState({ text: 'No machines yet.', action: addButton(ctx, true) })));
    const bare = noAgentPanel(data.no_agent);
    if (bare) main.appendChild(bare);
    openFromQuery(ctx, main);
    return;
  }
  openFromQuery(ctx, main);
  const filterOn = !!(data.sel && data.sel.repos.length);
  const online = items.filter(m => m.status !== 'offline').length;
  const rel = data.release || null;
  const drift = driftLine(items, rel);
  if (drift) main.appendChild(drift);
  const cols = [
    { label: 'Machine', cls: 'nowrap', cell: m => h('span', null,
      h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.display_name || m.host.hostname || m.id),
      dim(m) ? h('span', { class: 'sr' }, byMachine ? ' (does not match the runner filters)' : ' (not serving the filter)') : null,
      h('div', { class: 'small faint mono machine-os' }, osIcon(m.host.os, { labelled: false }), `${osLabel(m.host.os)} ${m.host.arch || ''}`)) },
    // A row dimmed by the project filter keeps its warnings legible.
    { label: 'Status', cls: 'nowrap keep-contrast', cell: statusCell },
    { label: 'Agent', cls: 'nowrap keep-contrast', cell: m => agentCell(m, rel) },
    { label: colHead('Busy runners', 'of online'), num: true, cell: m => {
      const counts = match(m);
      if (!counts && !(byMachine && complete)) return runnersCell(m);
      // Under a runner filter the cell is about those runners only: the
      // machine's own numbers would stand beside them as a second count of
      // the same things. All of them add up to the first line.
      const n = counts?.total || 0, one = n === 1, held = n ? labels.notOnline(counts) : { held: 0, offline: 0 };
      // All of them held for one reason: one sentence, not "0 busy of 0 online".
      const allHeld = !n ? '' : counts.machine_stopped === n ? 'machine stopped on purpose' : counts.draining === n ? 'held: machine draining'
        : counts.stopped === n ? `${one ? '' : 'all '}stopped on purpose` : '';
      // The machine's own note is about all its runners, not only these.
      const whole = m.stopped || !n ? '' : waitingNote(m);
      return h('div', { 'data-scope': `runners-filtered:${m.id}`, title: `${m.runners.total} ${m.runners.total === 1 ? 'runner' : 'runners'} on this machine in total` },
        // Two pieces that may stand on two lines when the table is tight.
        h('span', { class: allHeld ? 'runners-scope runners-held' : 'runners-scope' }, h('span', { class: 'nowrap' }, `${n} ${one ? 'runner' : 'runners'}`), ' ', h('span', { class: 'nowrap' }, labels.scopeWords(labelSel))), h('div', { class: 'machine-label-match muted small' },
        allHeld ? h('div', null, allHeld) : null,
        // Nothing is known of them after a failed scan: not "none online".
        n && !allHeld && (counts.online || counts.unknown !== n) ? h('div', null, counts.online ? `${counts.busy} busy of ${counts.online} online` : 'none online') : null,
        counts?.stopped && !allHeld ? h('div', null, `${counts.stopped} stopped on purpose`) : null,
        counts?.draining && !allHeld ? h('div', null, `${counts.draining} held: machine draining`) : null,
        counts?.machine_stopped && !allHeld ? h('div', null, `${counts.machine_stopped} held: machine stopped on purpose`) : null,
        held.offline ? h('div', null, m.status === 'offline' ? `${held.offline} offline` : offlineFlag(held.offline)) : null,
        counts?.reserved ? h('div', { title: RESERVED_RULE }, `${counts.reserved} reserved for releases`) : null,
        whole ? h('div', { 'data-scope': `machine-note:${m.id}`, title: 'About all runners of this machine, not only those the filter picks.' }, `Whole machine: ${whole}`) : null,
        labels.membershipWords(labelSel, counts) ? h('div', { 'data-scope': 'membership-as-of' }, labels.membershipWords(labelSel, counts)) : null,
        counts?.unknown ? h('div', { title: 'The agent\'s last runner scan failed.' }, `${counts.unknown} status unknown`) : null,
        counts?.labels_unknown ? h('div', null, `${counts.labels_unknown} might: labels not known`) : null));
    } },
    { label: [h('span', { class: 'th-tip' }, '24h utilization', kit.infoTip('Busy runner time ÷ online runner time over the last 24 hours.', { label: 'About 24h utilization' }))],
      num: true, cell: m => (isNum(m.utilization_pct) ? h('span', { class: m.status === 'offline' ? 'muted' : null }, fmtPct(m.utilization_pct, 0)) : na()) },
    { label: colHead('CPU', 'last 24h · now'), num: true, cls: 'trend-td', cell: cpuCell },
    { label: colHead('RAM', 'last 24h · now', 'agent-reported'), num: true, cls: 'trend-td', cell: ramCell },
    { label: colHead('Disk', 'last 24h · now', 'agent-reported'), num: true, cls: 'trend-td', cell: diskCell },

  ];
  const serving = items.filter(m => m.serves_filter === true).length;
  const matched = items.filter(m => match(m)?.total).length;
  const scope = byMachine && (complete || matched) ? ` · ${matched} ${matched === 1 ? 'has' : 'have'} runners ${labels.scopeWords(labelSel)}`
    : filterOn && !groupOn ? ` · ${serving} serving ${projects.label(sel.repos)}` : '';
  const title = `${items.length} machines · ${online} online${scope}`;
  const shown = status.key === 'all' ? items : matching.filter(status.has);
  main.appendChild(ui.panel(title,
    !shown.length ? kit.emptyState({ text: `No ${status.key} machines${items.some(status.has) ? ' match these filters' : ''}.`, inline: true }) : ui.table(cols, shown, { rowHref: m => `#/machines/${encodeURIComponent(m.id)}`, rowClass: m => [m.status === 'offline' ? 'offline-row' : '', isHighlighted(m.id) ? 'row-new' : '', dim(m) ? 'not-serving' : ''].filter(Boolean).join(' ') || null }), { flush: true }));
  if (byMachine && (complete || matched)) main.appendChild(h('p', { class: 'small muted' }, groupOn
    ? `The counts ${labels.scopeWords(labelSel)} use the last verified runner group membership; busy and online are live, from the agents. The runner counts are of those runners only; resource metrics cover each whole machine.`
    : `The counts ${labels.scopeWords(labelSel)} use GitHub's labels; without them, the labels of jobs a runner ran. The runner counts are of those runners only; resource metrics cover each whole machine.`));
  if (filterOn) main.appendChild(h('p', { class: 'small muted', 'data-scope': 'machines-fleet-wide' }, 'CPU, RAM, disk and utilization are per machine, for all its work: ', projects.fleetWide()));
  const bare = noAgentPanel(data.no_agent);
  if (bare) main.appendChild(bare);
}
