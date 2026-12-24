// Capacity: how close the fleet would be to saturation at the target merge
// rate. Layout: a forecast tile row (modelled at the target), a measured tile
// row (from jobs and samples), short check rows, the pools side by side and
// queue time by runner label. Every caveat sits behind an InfoTip.
import { h, fmtPct, fmtDur, fmtNum, isNum, osLabel } from '../dom.js';
import { api } from '../api.js';
import { icon } from '../status.js';
import * as ui from '../ui.js';
import * as projects from '../projects.js';
import * as labels from '../runnerlabels.js';
import * as kit from '../kit/index.js';
import { NO_AGENT_RULE, noAgentUnknownWords, oldListWords } from '../waiting.js';
import { osIcon } from '../icons/platform.js';
import { withIcon } from '../icons/lucide.js';
import { githubReady, CONNECT_HREF, ADD_MACHINE_HREF } from '../ghstate.js';
import { appendDemand } from './capacity_demand.js';
import { costPanels } from '../costs.js';
import { billPanel } from '../cloudbill.js';

export const refreshMs = 30000;
export const title = () => 'Capacity';

// SPEC §6: above this load jobs start to wait for runners at busy times.
const LOAD_THRESHOLD = 70;
const PEAK_WARN = 85;
const QUEUE_P95_WARN_S = 120;
const WALL_P95_WARN_S = 600;
const WINDOW_WORDS = { '1h': 'last hour', '24h': 'last 24h', '7d': 'last 7 days' };

export async function load(ctx) {
  const win = ui.windowOf(ctx, '7d', ui.SAMPLE_WINDOWS);
  // Settings say whether GitHub is connected and whether the target is set
  // or automatic. Capacity still renders when they fail to load.
  const sel = await projects.selection(ctx);
  const labelSel = labels.selection(ctx, sel.repos);
  const [cap, settings, costs, bill] = await Promise.all([
    api.capacity(win, sel.repos), api.settings().catch(() => null), api.costs().catch(() => null), api.cloudCosts().catch(() => null),
  ]);
  return { cap, settings, costs, bill, sel, labelSel };
}

// With a filter on, everything but the queue rows and the project row is
// the fleet's, from all demand (SPEC §7.1): a filter never lowers the load
// or hides a capacity warning. Those sections say "fleet-wide".
let filterOn = false;
const fw = () => (filterOn ? projects.fleetWide() : null);

const n1 = v => (isNum(v) ? fmtNum(v, Math.abs(v) >= 100 ? 0 : 1) : null);
const signed = v => (isNum(v) ? `${v > 0 ? '+' : v < 0 ? '−' : ''}${n1(Math.abs(v))}` : null);
const poolName = p => (p.name === 'fleet' ? 'Fleet' : osLabel(p.name));
const loadLevel = v => ui.levelOf(v, LOAD_THRESHOLD, 100);

function loadFlag(v) {
  const lvl = loadLevel(v);
  return lvl ? ui.flag(lvl, lvl === 'fail' ? 'above 100%' : `above ${LOAD_THRESHOLD}%`) : null;
}

function pageTitle() {
  return h('div', { class: 'cap-title' },
    h('h1', null, 'Capacity'),
    h('span', { class: 'tag' }, 'Estimate'),
    kit.infoTip([
      'Estimates from past jobs and runner samples, not guarantees.',
      'Runner samples cover at most the last 7 days.',
      'Merges are counted as default-branch pushes, so a direct push counts too.',
      `Averages hide bursts: jobs can wait below ${LOAD_THRESHOLD}%. Queue time by runner label shows the waits jobs saw.`,
    ], { label: 'How capacity is estimated', key: 'capacity:estimate' }));
}

// Anything measured or modelled in this window? Jobs, runner samples and
// workflow attempts are independent inputs, so any one of them is enough to
// draw the tiles (the rest show the dash). Only fleet-wide fields count: the
// queue rows narrow with a project filter, and an idle project must not hide
// the fleet's sections.
function hasJobs(c) {
  const f = c.fleet || {};
  return c.jobs_started > 0 || f.runner_minutes_per_day_used > 0 || f.merges_per_day_observed > 0 || isNum(c.wall_p95_s);
}

function hasData(c) {
  const f = c.fleet || {};
  return hasJobs(c) || isNum(f.utilization_pct) || isNum(f.peak_hour_utilization_pct) || f.runners_online_avg > 0 || (c.hints || []).length > 0;
}

// Machines with a drain are left out of a pool's count (SPEC §6) but are
// still enrolled.
const enrolled = p => ((p && p.machines) || 0) + ((p && p.machines_draining) || 0);

const ghConnected = settings => !settings || githubReady(settings);

// Truly nothing to show: one line and the next step.
function emptyPage(ctx, c, settings, win) {
  const machines = enrolled(c.fleet);
  if (!ghConnected(settings)) return kit.emptyState({ text: 'No jobs yet.', action: { label: 'Connect GitHub', href: CONNECT_HREF, icon: 'plug', primary: true } });
  if (!machines) return kit.emptyState({ text: 'No machines yet.', action: { label: 'Add machine', href: ADD_MACHINE_HREF, icon: 'plus', primary: true } });
  if (win !== '7d') return kit.emptyState({ text: `No jobs in the ${WINDOW_WORDS[win] || win}.`, action: { label: 'View 7 days', onClick: () => ctx.setQuery({ window: '7d' }) } });
  return kit.emptyState({ text: 'No jobs in the last 7 days.', action: { label: 'View jobs', href: '#/jobs' } });
}

// One status row above partial data: the first missing input, with its fix.
function statusRow(ctx, c, settings, win) {
  const row = (text, act) => h('div', { class: 'statusline', role: 'status' }, icon('warn'), h('span', null, text),
    h('span', { class: 'spacer' }), act ? kit.action({ ...act, small: true }) : null);
  const wider = win !== '7d' ? { label: 'View 7 days', onClick: () => ctx.setQuery({ window: '7d' }) } : null;
  if (!ghConnected(settings)) return row('GitHub disconnected', { label: 'Connect GitHub', href: CONNECT_HREF, icon: 'plug' });
  if (!enrolled(c.fleet)) return row('No machines yet', { label: 'Add machine', href: ADD_MACHINE_HREF, icon: 'plus' });
  if (!hasJobs(c)) return row(`No jobs in the ${WINDOW_WORDS[win] || win}.`, wider);
  // Jobs ran but no default-branch push landed: the forecast has no input.
  if (!isNum(c.fleet.load_pct) && !(c.fleet.merges_per_day_observed > 0)) return row(`No default-branch pushes in the ${WINDOW_WORDS[win] || win}.`, wider);
  return null;
}

function forecastRow(ctx, c, settings) {
  const f = c.fleet;
  const target = c.merges_per_day_target;
  const load = f.load_pct;
  const head = f.headroom_merges_per_day;
  const past = isNum(head) && head < 0;
  // 0 in Settings means "use the observed rate".
  const mode = settings ? (settings.merges_per_day_target > 0 ? 'Set' : 'Automatic') : null;
  return kit.statRow({
    title: 'Forecast at target',
    right: fw(),
    info: 'Modelled from runner minutes per merge and average runners online, at the target merge rate. Not a measurement.',
    tiles: [
      kit.statTile({
        label: 'Fleet load', value: isNum(load) ? fmtNum(load, 0) : null, unit: '%', flag: loadFlag(load),
        meter: kit.gauge({ value: load, threshold: LOAD_THRESHOLD, scale: true, label: 'Forecast fleet load at target', tone: loadLevel(load) || 'busy' }),
        info: [
          'Runner minutes the target would use ÷ runner minutes available.',
          `The mark is ${LOAD_THRESHOLD}%, a planning threshold: above it jobs start to wait at busy times.`,
        ],
      }),
      kit.statTile({
        label: `Headroom to ${LOAD_THRESHOLD}%`, value: signed(head), unit: '/day',
        flag: past ? ui.flag('fail', `already past ${LOAD_THRESHOLD}%`) : null,
        sub: !isNum(head) ? null : past ? `Reduce target by ${n1(-head)} merges/day` : 'Merges/day above target',
        info: `Extra merges a day the fleet can take before forecast load reaches ${LOAD_THRESHOLD}%.`,
      }),
      kit.statTile({
        label: 'Target merges/day', value: n1(target),
        sub: [mode ? h('span', { class: 'tag' }, mode) : null, settings ? targetButton(ctx, settings) : null],
        info: 'Automatic uses the observed rate, or set a fixed target.',
      }),
      kit.statTile({
        label: 'Runner minutes per merge', value: n1(f.runner_minutes_per_merge), unit: 'min',
        sub: isNum(f.runner_minutes_per_day_available) ? [h('span', { class: 'mono' }, fmtNum(f.runner_minutes_per_day_available, 0)), ' min/day available'] : null,
        info: [
          'Fleet job minutes ÷ default-branch pushes, so the PR runs before a merge count toward it.',
          'Available: average runners online × 1,440 min.',
        ],
      }),
    ],
  });
}

// The selected projects' own demand, apart from the fleet-wide forecast:
// what they use and their part of the fleet's load (SPEC §7.1).
function projectRow(c, win) {
  const p = c.project;
  if (!filterOn || !p) return null;
  const name = projects.label(c.repos || []);
  const load = c.fleet && c.fleet.load_pct;
  return kit.statRow({
    title: `${name} · ${WINDOW_WORDS[win] || win}`,
    info: ['The filtered projects\' own demand. Load, headroom and the warnings below stay fleet-wide: other repos use the same runners.'],
    tiles: [
      kit.statTile({
        label: 'Share of runner minutes', value: isNum(p.runner_minutes_share_pct) ? fmtNum(p.runner_minutes_share_pct, 0) : null, unit: '%',
        sub: [h('span', { class: 'mono' }, fmtNum(p.runner_minutes_per_day_used, 0)), ' min/day used'],
        info: 'Their fleet job minutes ÷ all fleet job minutes in the window.',
      }),
      kit.statTile({
        label: 'Part of the fleet load', value: isNum(p.load_pts) ? fmtNum(p.load_pts, 0) : null,
        of: isNum(load) ? `of ${fmtNum(load, 0)} points` : null,
        info: 'Fleet load at target × their share of runner minutes.',
      }),
      kit.statTile({
        label: 'Observed merges/day', value: n1(p.merges_per_day_observed),
        sub: h('span', { class: 'tag' }, 'Push proxy'),
        info: 'Default-branch pushes per day in these repos.',
      }),
      kit.statTile({
        label: 'Runner minutes per merge', value: n1(p.runner_minutes_per_merge), unit: 'min',
        info: 'Their fleet job minutes ÷ their default-branch pushes.',
      }),
    ],
  });
}

// The target on its own line, for the empty page.
function targetRow(ctx, settings) {
  const set = settings.merges_per_day_target > 0;
  return h('div', { class: 'statusline cap-target-row' },
    h('span', { class: 'muted' }, 'Target merges/day'),
    h('strong', { class: 'mono' }, set ? n1(settings.merges_per_day_target) : 'Auto'),
    h('span', { class: 'spacer' }), targetButton(ctx, settings));
}

// Edit target: a small dialog beside the forecast gauge. "Auto (observed)"
// saves 0, which the server reads as "use the observed rate".
function targetButton(ctx, settings) {
  const b = h('button', { class: 'btn link small cap-edit', type: 'button', 'data-key': 'capacity:target' }, 'Edit target');
  b.addEventListener('click', () => targetDialog(ctx, settings, b));
  return b;
}

function targetDialog(ctx, settings, opener) {
  const isAuto = !(settings.merges_per_day_target > 0);
  const mode = v => h('input', { type: 'radio', name: 'target-mode', value: v, checked: (v === 'auto') === isAuto });
  const auto = mode('auto');
  const set = mode('set');
  const target = h('input', { id: 'target', type: 'number', min: '0', step: 'any', class: 'mono', placeholder: '20', 'aria-label': 'Merges per day', style: 'width:96px', value: isAuto ? '' : String(settings.merges_per_day_target) });
  const custom = h('span', { class: 'target-custom' }, target, h('span', { class: 'muted small' }, 'merges/day'));
  // In Auto the custom field is disabled as well as hidden, so a stale draft
  // can never block the save.
  const sync = () => {
    custom.classList.toggle('hidden', !set.checked);
    target.disabled = !set.checked;
  };
  auto.addEventListener('change', sync);
  set.addEventListener('change', () => { sync(); target.focus(); });
  sync();
  const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
  const cancel = h('button', { class: 'btn', type: 'button' }, 'Cancel');
  const save = h('button', { class: 'btn primary', type: 'submit', form: 'target-form' }, withIcon('save', 'Save target'));
  const form = h('form', { id: 'target-form', novalidate: true },
    h('fieldset', { class: 'choice' },
      h('legend', { class: 'vh' }, 'Merges per day target'),
      h('label', { class: 'choice-opt' }, auto, 'Auto (observed)'),
      h('label', { class: 'choice-opt' }, set, 'Set target'),
      custom),
    msg);
  const d = h('dialog', { class: 'dlg', 'aria-label': 'Capacity target' },
    h('h2', null, 'Capacity target'), form, h('div', { class: 'dlg-actions' }, cancel, save));
  cancel.addEventListener('click', () => d.close());
  form.addEventListener('submit', async e => {
    e.preventDefault();
    let t = 0;
    if (set.checked) {
      t = Number(target.value);
      if (!target.value || !Number.isFinite(t) || t <= 0) { msg.className = 'msg err'; msg.textContent = 'Enter a target above 0.'; target.focus(); return; }
    }
    save.disabled = true;
    try {
      // Target only: a watch list saved meanwhile is never overwritten.
      await api.patchSettings({ merges_per_day_target: t });
      d.close();
      ctx.reload({ quiet: true, force: true });
    } catch (err) {
      msg.className = 'msg err';
      msg.textContent = err.message;
      save.disabled = false;
    }
  });
  d.addEventListener('close', () => {
    ctx.paused = false;
    d.remove();
    const again = ctx.main.querySelector('[data-key="capacity:target"]');
    (again || opener).focus();
  });
  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();
  (isAuto ? auto : target).focus();
}

function measuredRow(c, win) {
  const f = c.fleet;
  const peak = f.peak_hour_utilization_pct;
  const wall = c.wall_p95_s;
  return kit.statRow({
    title: `Measured · ${WINDOW_WORDS[win] || win}`,
    right: fw(),
    info: 'From jobs and runner samples in this window.',
    tiles: [
      kit.statTile({
        label: 'Observed merges/day', value: n1(f.merges_per_day_observed),
        sub: h('span', { class: 'tag' }, 'Push proxy'),
        info: 'Default-branch pushes per day. A direct push counts too, so this can be higher than real merges.',
      }),
      kit.statTile({
        label: 'Runner utilization', value: isNum(f.utilization_pct) ? fmtNum(f.utilization_pct, 0) : null, unit: '%',
        sub: isNum(f.runners_online_avg) ? [h('span', { class: 'mono' }, n1(f.runners_online_avg)), ' runners online on average'] : null,
        meter: kit.gauge({ value: f.utilization_pct, label: 'Observed runner utilization', tone: 'muted' }),
        info: 'Busy runner time ÷ online runner time, from machine samples.',
      }),
      kit.statTile({
        label: 'Busiest hour', value: isNum(peak) ? fmtNum(peak, 0) : null, unit: '%',
        flag: isNum(peak) && peak > PEAK_WARN ? ui.flag('warn', `above ${PEAK_WARN}%`) : null,
        info: 'Runner utilization in the busiest hour of the window.',
      }),
      kit.statTile({
        label: 'Workflow p95', value: isNum(wall) ? fmtDur(wall) : null,
        flag: isNum(wall) && wall > WALL_P95_WARN_S ? ui.flag('warn', 'above 10 minutes') : null,
        sub: c.wall_workflow ? h('span', { class: 'mono cap-trunc', title: c.wall_workflow }, c.wall_workflow) : null,
        info: 'p95 (95% of attempts were at or below this) wall time of one attempt of the busiest pull-request workflow: first job created to last job done. Not a dependency critical path.',
      }),
    ],
  });
}

// Short status rows: a shape, one line, optionally a muted value and one
// action. Derived from the numbers; the server's hint sentences only flag the
// two conditions it does not send numbers for (fleet queue p95, outside jobs).
function checks(c, win) {
  const rows = [];
  const pools = [c.fleet, ...(c.pools || [])];
  const addMachine = { label: 'Add machine', href: ADD_MACHINE_HREF, small: true };
  // One row per condition; the pools it hits go in the muted value.
  const names = ps => ps.map(poolName).join(' · ');
  const worstLoad = pools.filter(p => loadLevel(p.load_pct)).sort((a, b) => b.load_pct - a.load_pct);
  if (worstLoad.length) {
    const top = worstLoad[0];
    rows.push({ kind: loadLevel(top.load_pct), what: `Load at target up to ${fmtNum(top.load_pct, 0)}%`, meta: names(worstLoad), action: addMachine });
  }
  const hot = pools.filter(p => isNum(p.peak_hour_utilization_pct) && p.peak_hour_utilization_pct > PEAK_WARN)
    .sort((a, b) => b.peak_hour_utilization_pct - a.peak_hour_utilization_pct);
  if (hot.length) rows.push({ kind: 'warn', what: `Busiest hour ${fmtNum(hot[0].peak_hour_utilization_pct, 0)}%`, meta: names(hot) });
  for (const p of c.pools || []) {
    if (p.machines === 1) rows.push({ kind: 'warn', what: [osIcon(p.name), h('strong', null, poolName(p)), ' has 1 machine'], meta: 'No spare', action: addMachine });
  }
  const hints = (c.hints || []).map(x => x.text || '');
  if (hints.some(t => /p95/i.test(t) && /queue/i.test(t))) rows.push({ kind: 'warn', what: 'Queue p95 above 2 min' });
  if (isNum(c.wall_p95_s) && c.wall_p95_s > WALL_P95_WARN_S) {
    rows.push({ kind: 'warn', what: `Workflow p95 ${fmtDur(c.wall_p95_s)}`, meta: c.wall_workflow || null });
  }
  if (hints.some(t => /hosted|unclassified|other runners/i.test(t))) {
    rows.push({ kind: 'warn', what: 'Jobs ran on runners that aren\'t known to be yours', action: { label: 'View jobs', href: `#/jobs?window=${encodeURIComponent(win)}`, small: true } });
  }
  if (hints.some(t => /your runners without an agent/i.test(t))) {
    rows.push({ kind: 'warn', what: 'Jobs ran on your runners without an agent', meta: 'Not in these numbers', action: addMachine });
  }
  if (!rows.length) {
    return h('div', { class: 'statusline cap-ok', role: 'status' }, h('span', { class: 'att-shape pass' }, icon('pass')), h('span', null, 'No capacity warnings'), fw());
  }
  return h('section', { class: 'attention', 'aria-label': filterOn ? 'Capacity checks, fleet-wide' : 'Capacity checks' },
    rows.map(r => h('div', { class: 'attention-item' },
      h('span', { class: ['att-shape', r.kind] }, icon(r.kind)),
      h('span', { class: 'att-what' }, r.what),
      r.meta ? h('span', { class: 'att-meta' }, r.meta) : null,
      h('span', { class: 'spacer' }),
      kit.action(r.action))));
}

function panelWith(headKids, body, right) {
  return h('section', { class: 'panel' },
    h('div', { class: 'panel-head' }, headKids, h('span', { class: 'spacer' }), right || null),
    h('div', { class: 'panel-body flush' }, body));
}

// Runner minutes behind the forecast, per day: what this window used, what
// the online runners offer, and what the target would need.
function poolFacts(p, target) {
  const min = v => (isNum(v) ? `${fmtNum(v, 0)} min/day` : kit.dash());
  const need = isNum(p.runner_minutes_per_merge) && isNum(target) ? target * p.runner_minutes_per_merge : null;
  return kit.tipFacts([
    ['Used', min(p.runner_minutes_per_day_used)],
    ['Available', min(p.runner_minutes_per_day_available)],
    ['Needed at target', min(need)],
  ]);
}

function poolsTable(c) {
  const pools = [c.fleet, ...(c.pools || [])];
  const num = v => (v === null || v === undefined ? kit.dash() : h('span', { class: 'mono' }, v));
  const table = ui.table([
    {
      label: 'Pool',
      cell: p => h('span', { class: 'cap-pool' }, p.name === 'fleet' ? null : osIcon(p.name), h('strong', null, poolName(p)),
        kit.infoTip(poolFacts(p, c.merges_per_day_target), { label: `${poolName(p)} runner minutes`, key: `pool:${p.name}` })),
    },
    { label: 'Machines', num: true, cell: p => h('span', { class: 'nowrap' }, num(String(p.machines)),
      p.machines_draining > 0 ? h('span', { class: 'muted small' }, ` · ${p.machines_draining} draining`) : null) },
    // Beside the average, never in it: no load or time online is known for them.
    { label: 'Runners online', num: true, cell: p => h('span', { class: 'nowrap' }, num(n1(p.runners_online_avg)),
      p.runners_no_agent > 0 ? h('span', { class: 'muted small' }, ` · +${p.runners_no_agent} without an agent ${c.no_agent_stale ? 'at the last read' : 'now'}`)
        : p.name === 'fleet' && oldListWords(c) ? h('span', { class: 'muted small' }, ' · runner list is old, maybe more') : null) },
    {
      label: 'Load at target', num: true,
      cell: p => h('span', { class: 'cap-load' },
        kit.gauge({ value: p.load_pct, threshold: LOAD_THRESHOLD, label: `${poolName(p)} forecast load at target`, tone: loadLevel(p.load_pct) || 'busy' }),
        num(isNum(p.load_pct) ? `${fmtNum(p.load_pct, 0)}%` : null), loadFlag(p.load_pct)),
    },
    { label: 'Headroom/day', num: true, cell: p => num(signed(p.headroom_merges_per_day)) },
    { label: 'Utilization', num: true, cell: p => num(isNum(p.utilization_pct) ? fmtPct(p.utilization_pct, 0) : null) },
    {
      label: 'Busiest hour', num: true,
      cell: p => h('span', null, num(isNum(p.peak_hour_utilization_pct) ? fmtPct(p.peak_hour_utilization_pct, 0) : null),
        isNum(p.peak_hour_utilization_pct) && p.peak_hour_utilization_pct > PEAK_WARN ? ui.flag('warn', `above ${PEAK_WARN}%`) : null),
    },
    { label: 'Min/merge', num: true, cell: p => num(n1(p.runner_minutes_per_merge)) },
  ], pools, { rowClass: p => (p.name === 'fleet' ? 'cap-fleet' : null) });
  return panelWith([h('h2', null, 'By pool'), fw(), kit.infoTip([
    'Load at target and headroom are forecasts; utilization and busiest hour are measured.',
    'Min/merge: fleet job minutes per default-branch push.',
    pools.some(p => p.runners_no_agent > 0) ? `${NO_AGENT_RULE} They are in no other number here.` : null,
    c.no_agent_unknown?.length ? `${noAgentUnknownWords(c.no_agent_unknown)}.` : null,
    oldListWords(c) ? `${oldListWords(c)}.` : null,
  ].filter(Boolean), { label: 'About pools', key: 'capacity:pools' })], table);
}

function queueTable(ctx, c, win, selected) {
  const q = (c.queue_by_labels || []).filter(row => labels.requested(row.labels, selected));
  // The one table a filter narrows: these rows are the selected repos' jobs.
  const scope = filterOn && c.repos ? h('span', { class: 'muted small' }, projects.label(c.repos)) : null;
  const head = [h('h2', null, selected.length ? 'Queue time by requested label' : 'Queue time by runner label'), scope, kit.infoTip([
    ui.QUEUE_HELP,
    'Only waits for your own runners, with or without an agent, that ended in this window: GitHub-hosted and third-party jobs are left out.',
    'Runner labels: the runs-on labels the job asked for.',
  ], { label: 'About queue time by runner label', key: 'capacity:queue' })];
  if (!q.length) {
    const act = win !== '7d' ? { label: 'View 7 days', onClick: () => ctx.setQuery({ window: '7d' }), small: true } : null;
    const whose = filterOn && c.repos ? `${projects.label(c.repos)} jobs` : 'jobs';
    return panelWith(head, kit.emptyState({ text: selected.length ? `No ${whose} with all selected labels started in this window.` : `No ${whose} started in this window.`, action: act, inline: true }));
  }
  return panelWith(head, ui.table([
    { label: selected.length ? 'Requested labels' : 'Runner labels', cell: x => h('span', null, (x.labels || []).map(l => h('span', { class: 'tag' }, l))) },
    { label: 'Jobs', num: true, cell: x => fmtNum(x.jobs) },
    { label: 'Median', num: true, cell: x => (isNum(x.queue_p50_s) ? fmtDur(x.queue_p50_s) : kit.dash()) },
    {
      label: 'p95', num: true,
      cell: x => h('span', null, isNum(x.queue_p95_s) ? fmtDur(x.queue_p95_s) : kit.dash(),
        ui.levelOf(x.queue_p95_s, QUEUE_P95_WARN_S, Infinity) ? ui.flag('warn', 'above 2 minutes') : null),
    },
  ], q));
}

function appendBill(main, bill) {
  const p = billPanel(bill, fw());
  if (p) main.appendChild(p);
}

export function view(ctx, data) {
  const { cap: c, settings, sel, labelSel } = data;
  const main = ctx.main;
  // The span the numbers cover (at most 7 days of samples).
  const win = c.effective_window || c.window || ui.windowOf(ctx, '7d', ui.SAMPLE_WINDOWS);
  filterOn = !!(sel && sel.repos.length);
  main.appendChild(ui.pageHead(ctx, pageTitle(), projects.picker(ctx, sel), labels.picker(ctx, labelSel), labels.groupPicker(ctx, labelSel), ui.windowPicker(ctx, win, ui.SAMPLE_WINDOWS)));
  const filters = labels.chips(ctx, projects.chip(ctx, sel), labelSel);
  if (filters) main.appendChild(filters);
  const labelStatus = labels.status(ctx, labelSel);
  if (labelStatus) main.appendChild(labelStatus);
  const matching = labels.summary(labelSel);
  if (matching) main.appendChild(matching);

  if (!c.fleet || !hasData(c)) {
    main.appendChild(h('section', { class: 'panel' }, emptyPage(ctx, c, settings, win)));
    // The target can be set before there is data to forecast with.
    if (settings) main.appendChild(targetRow(ctx, settings));
    if (data.costs !== undefined) main.append(...costPanels(data.costs, fw));
    appendBill(main, data.bill);
    return;
  }
  const status = statusRow(ctx, c, settings, win);
  if (status) main.appendChild(status);

  const own = projectRow(c, win);
  if (own) main.appendChild(own);
  main.appendChild(forecastRow(ctx, c, settings));
  main.appendChild(measuredRow(c, win));
  main.appendChild(checks(c, win));
  main.appendChild(poolsTable(c));
  main.appendChild(queueTable(ctx, c, win, labelSel?.selected || []));
  if (data.costs !== undefined) main.append(...costPanels(data.costs, fw));
  appendBill(main, data.bill);
  appendDemand(main, c, { win, words: WINDOW_WORDS[win] || win, right: fw(), onWider: () => ctx.setQuery({ window: '7d' }) });
}
