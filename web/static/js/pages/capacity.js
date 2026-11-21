// Capacity: an estimate of how close the fleet is to saturation at the
// target merge rate, in sentences and numbers.
import { h, fmtPct, fmtDur, fmtNum, isNum, na, pbar, osLabel } from '../dom.js';
import { api } from '../api.js';
import { hintPill } from '../status.js';
import * as ui from '../ui.js';
import { withIcon } from '../icons/lucide.js';

export const refreshMs = 30000;
export const title = () => 'Capacity';

export async function load(ctx) {
  return api.capacity(ui.windowOf(ctx, '7d', ui.SAMPLE_WINDOWS));
}

const n1 = v => (isNum(v) ? fmtNum(v, v >= 100 ? 0 : 1) : 'n/a');
const strong = t => h('strong', null, t);

function poolName(p) {
  return p.name === 'fleet' ? 'Whole fleet' : `${osLabel(p.name)} pool`;
}

function headroomText(p) {
  if (!isNum(p.headroom_merges_per_day)) return 'Headroom: n/a (no merges or no runner minutes in this window).';
  if (p.headroom_merges_per_day < 0) {
    return `Already past 70% load at the target: it would need ${n1(-p.headroom_merges_per_day)} fewer merges a day, or more runners, to get back under 70%.`;
  }
  return `Room for ${n1(p.headroom_merges_per_day)} more merges a day beyond the target before load reaches 70%.`;
}

function poolCard(p, target) {
  const load = p.load_pct;
  const loadLevel = ui.levelOf(load, 70, 100);
  const peakLevel = ui.levelOf(p.peak_hour_utilization_pct, 85, Infinity);
  const past = isNum(p.headroom_merges_per_day) && p.headroom_merges_per_day < 0;
  return h('section', { class: 'panel' },
    h('div', { class: 'panel-head' }, h('h2', null, poolName(p)), h('span', { class: 'spacer' }),
      h('span', { class: 'small muted' }, `${p.machines} machine${p.machines === 1 ? '' : 's'} · ${n1(p.runners_online_avg)} runners online on average`)),
    h('div', { class: 'panel-body' },
      h('div', { class: 'cards four', style: 'margin-bottom:12px' },
        ui.card({ label: 'Load at target', big: isNum(load) ? [fmtNum(load, 0), h('span', { class: 'unit' }, '%'), loadLevel ? ui.flag(loadLevel, loadLevel === 'fail' ? 'above 100%' : 'above 70%') : null] : na(),
          extra: h('div', { class: 'bar' }, pbar(load, loadLevel)) }),
        ui.card({ label: 'Headroom, merges/day', big: isNum(p.headroom_merges_per_day) ? [fmtNum(p.headroom_merges_per_day, 1), past ? ui.flag('fail', 'already past 70% load') : null] : na(),
          sub: past ? [h('span', null, 'already past 70% load')] : null }),
        ui.card({ label: 'Utilization', big: isNum(p.utilization_pct) ? [fmtNum(p.utilization_pct, 0), h('span', { class: 'unit' }, '%')] : na(),
          sub: [h('span', null, `peak hour ${fmtPct(p.peak_hour_utilization_pct, 0)}`, peakLevel ? ui.flag('warn', 'busiest hour above 85%') : null)] }),
        ui.card({ label: 'Runner min / merge', big: n1(p.runner_minutes_per_merge) }),
      ),
      h('div', { class: 'sentences' },
        h('p', null, 'Each merge costs about ', strong(`${n1(p.runner_minutes_per_merge)} runner minutes`),
          ' here, counting the PR runs before it. At ', strong(`${n1(target)} merges/day`), ' that is ',
          strong(isNum(p.runner_minutes_per_merge) ? `${fmtNum(target * p.runner_minutes_per_merge, 0)} min/day` : 'n/a'),
          ' against ', strong(`${fmtNum(p.runner_minutes_per_day_available, 0)} min/day`), ' available (',
          n1(p.runners_online_avg), ' runners online × 1,440). In this window it used ', strong(`${n1(p.runner_minutes_per_day_used)} min/day`), '.'),
        h('p', null, headroomText(p)))));
}

export function view(ctx, c) {
  const main = ctx.main;
  const win = c.window || ui.windowOf(ctx, '7d', ui.SAMPLE_WINDOWS);
  main.appendChild(ui.pageHead(ctx, 'Capacity', ui.windowPicker(ctx, win, ui.SAMPLE_WINDOWS)));
  main.appendChild(h('div', { class: 'banner' },
    h('span', { class: 'muted' }, 'These numbers are estimates from past jobs and samples, not guarantees. Sample-based numbers cover at most the last 7 days. Merges are counted as default-branch pushes, so a direct push counts as a merge too.')));

  const fleet = c.fleet;
  if (!fleet || fleet.machines === 0) {
    main.appendChild(ui.panel('No capacity data', ui.stateBox({
      title: 'No machines to estimate',
      body: 'Capacity needs at least one machine reporting and some jobs. Add a machine in Settings.',
      actions: [h('a', { href: '#/settings?add=1', class: 'btn primary' }, withIcon('plus', 'Add machine'))],
    })));
    return;
  }

  const target = c.merges_per_day_target;
  const observed = fleet.merges_per_day_observed;
  const usingObserved = isNum(observed) && Math.abs(target - observed) < 0.05;

  // The model in one paragraph
  main.appendChild(ui.panel(`The model · ${win}`, h('div', { class: 'sentences' },
    h('p', null, 'Observed: ', strong(`${n1(observed)} merges/day (default-branch pushes)`), '. Target: ', strong(`${n1(target)} merges/day`),
      usingObserved ? ' (no target set, so the observed rate is used; set one in ' : ' (from ', h('a', { href: '#/settings' }, 'Settings'), ').'),
    h('p', null, 'At the target the fleet would be ', strong(isNum(fleet.load_pct) ? `${fmtNum(fleet.load_pct, 0)}% loaded` : 'n/a loaded'),
      '. Above about 70% jobs start to wait for runners at busy times. These are averages and hide bursts; see queue time by label set below for the waits jobs actually saw.'),
    h('p', null, headroomText(fleet)),
    h('p', null, 'Workflow wall time p95',
      c.wall_workflow ? [' for ', strong(c.wall_workflow), ' (the busiest PR-triggered workflow)'] : '',
      ': ', strong(isNum(c.wall_p95_s) ? fmtDur(c.wall_p95_s) : 'n/a'),
      '. That is from the first job created to the last job done in one attempt; it is wall time, not a dependency critical path.'))));

  // Hints
  const hints = c.hints || [];
  const allOk = hints.length > 0 && hints.every(x => x.level === 'ok');
  main.appendChild(ui.panel('Hints', [
    hints.length
      ? h('ul', { class: 'hints' }, hints.map(x => h('li', null, hintPill(x.level), h('span', null, x.text))))
      : h('p', { class: 'muted', style: 'margin:0' }, 'No hints for this window.'),
    allOk ? h('p', { class: 'small muted', style: 'margin:8px 0 0' }, 'No capacity warnings in this window. This briefing is over.') : null]));

  // Whole fleet first: it answers "are we near saturation". Then the pools.
  main.appendChild(poolCard(fleet, target));
  const grid = h('div', { class: 'grid-even' });
  main.appendChild(grid);
  for (const p of c.pools || []) grid.appendChild(poolCard(p, target));

  // Queue by label set
  const q = c.queue_by_labels || [];
  main.appendChild(ui.panel('Queue time by label set', q.length
    ? ui.table([
      { label: 'runs-on labels', cell: x => h('span', null, (x.labels || []).map(l => h('span', { class: 'tag' }, l))) },
      { label: 'Jobs', num: true, cell: x => fmtNum(x.jobs) },
      { label: 'Queue p50', num: true, cell: x => fmtDur(x.queue_p50_s) },
      { label: 'Queue p95', num: true, cell: x => h('span', null, fmtDur(x.queue_p95_s), ui.levelOf(x.queue_p95_s, 120, Infinity) ? ui.flag('warn', 'above 2 minutes') : null) },
    ], q)
    : ui.stateBox({ title: 'No queue data', body: 'No jobs started in this window.' }),
    { flush: true, right: h('span', { class: 'small muted' }, ui.QUEUE_HELP) }));
}
