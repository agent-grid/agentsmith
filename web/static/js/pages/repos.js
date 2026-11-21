// Repos: repo → workflow → job drill-down.
import { h, fmtPct, fmtDur, fmtMinutes, fmtNum, isNum, na, pbar } from '../dom.js';
import { api } from '../api.js';
import * as ui from '../ui.js';
import { osSlot, fillOsSlots, ensureMachines } from '../icons/platform.js';

export const refreshMs = 30000;
export const title = () => 'Repos';

const enc = encodeURIComponent;

export async function load(ctx) {
  return api.repos(ui.windowOf(ctx, '7d'));
}

function repoHref(repo, ctx) {
  const [o, r] = repo.split('/');
  return `#/repos/${enc(o)}/${enc(r)}${winQS(ctx)}`;
}
function wfHref(repo, wf, ctx) {
  return `${repoHref(repo, { query: new URLSearchParams() })}/${enc(wf)}${winQS(ctx)}`;
}
function winQS(ctx) {
  const w = ctx.query.get('window');
  return w ? `?window=${enc(w)}` : '';
}

// Success below 95% warns and below 80% is bad, with the shape next to it.
function successCell(v) {
  if (!isNum(v)) return na();
  const level = ui.levelOf(v, 95, 80, false);
  return h('span', { class: 'cellbar' },
    h('span', null, fmtPct(v, 1), level ? ui.flag(level, level === 'fail' ? 'below 80%' : 'below 95%') : null),
    pbar(v, level));
}

// Columns shared by every level.
function statCols(get) {
  return [
    { label: 'Runs', num: true, cell: x => fmtNum(get(x).runs) },
    { label: 'Jobs', num: true, cell: x => fmtNum(get(x).jobs) },
    { label: 'Success', num: true, title: 'success ÷ (success + failure + timed out)', cell: x => successCell(get(x).success_pct) },
    { label: 'p50', num: true, title: 'job duration, median', cell: x => fmtDur(get(x).p50_s) },
    { label: 'p95', num: true, cell: x => fmtDur(get(x).p95_s) },
    { label: 'Minutes', num: true, cell: x => fmtMinutes(get(x).minutes) },
    { label: 'Queue p95', num: true, title: ui.QUEUE_HELP, cell: x => fmtDur(get(x).queue_p95_s) },
  ];
}

export function view(ctx, data) {
  const main = ctx.main;
  const win = ui.windowOf(ctx, '7d');
  const { owner, repo, workflow } = ctx.params;
  const items = data.items || [];
  const full = owner && repo ? `${owner}/${repo}` : null;

  const trail = [['Repos', `#/repos${winQS(ctx)}`]];
  if (full) trail.push([full, workflow ? repoHref(full, ctx) : null]);
  if (workflow) trail.push([workflow, null]);
  // The machine split's glyphs are decoration: render now, add them when the
  // shared machine list (cached for 5 min) is in.
  if (workflow) ensureMachines(api.machines).then(() => fillOsSlots(main));
  main.appendChild(ui.pageHead(ctx, full ? ui.crumbs(trail) : 'Repos', ui.windowPicker(ctx, win)));

  if (!items.length) {
    main.appendChild(ui.panel('No repos', ui.stateBox({
      title: 'No watched repos',
      body: 'Add owner/repo entries under Settings → Watched repos. Jobs appear after the next GitHub poll.',
      actions: [h('a', { href: '#/settings', class: 'btn primary' }, 'Open Settings')],
    })));
    return;
  }

  if (!full) {
    const cols = [
      { label: 'Repo', cell: r => h('a', { href: repoHref(r.repo, ctx), class: 'mono' }, r.repo) },
      { label: 'Workflows', num: true, cell: r => String(r.workflows.length) },
      ...statCols(r => r.stats),
    ];
    main.appendChild(ui.panel(`Repos · ${win}`, ui.table(cols, items, { rowHref: r => repoHref(r.repo, ctx) }), { flush: true }));
    return;
  }

  const r = items.find(x => x.repo === full);
  if (!r) {
    main.appendChild(ui.panel(full, ui.stateBox({ title: 'Not watched', body: `${full} is not on the watch list or has no jobs in this window.`, actions: [h('a', { href: `#/repos${winQS(ctx)}`, class: 'btn' }, 'All repos')] })));
    return;
  }

  if (!workflow) {
    if (!r.workflows.length) {
      main.appendChild(ui.panel(full, ui.stateBox({ title: 'No jobs in this window', body: 'Pick a wider window, or wait for the next GitHub poll.' })));
      return;
    }
    const cols = [
      { label: 'Workflow', cell: w => h('a', { href: wfHref(full, w.workflow, ctx) }, w.workflow) },
      { label: 'Job names', num: true, cell: w => String(w.jobs.length) },
      ...statCols(w => w.stats),
    ];
    main.appendChild(ui.panel(`Workflows in ${full} · ${win}`, ui.table(cols, r.workflows, { rowHref: w => wfHref(full, w.workflow, ctx) }), { flush: true }));
    return;
  }

  const w = r.workflows.find(x => x.workflow === workflow);
  if (!w) {
    main.appendChild(ui.panel(workflow, ui.stateBox({ title: 'No jobs in this window', body: `No ${workflow} jobs in the last ${win}.`, actions: [h('a', { href: repoHref(full, ctx), class: 'btn' }, `Back to ${full}`)] })));
    return;
  }
  const jobsHref = j => `#/jobs?repo=${enc(full)}&workflow=${enc(workflow)}&name=${enc(j.name)}&window=${enc(win)}`;
  const cols = [
    { label: 'Job', cell: j => h('a', { href: jobsHref(j) }, j.name), cls: 'trunc' },
    ...statCols(j => j.stats),
    { label: 'Where it ran', cell: j => machineSplit(j.machines) },
  ];
  main.appendChild(ui.panel(`Jobs in ${workflow} · ${win}`, ui.table(cols, w.jobs), {
    flush: true,
    right: h('a', { href: `#/benchmarks?repo=${enc(full)}&workflow=${enc(workflow)}&window=${enc(win)}`, class: 'small' }, 'Compare machines'),
  }));
}

// Machine split: jobs and p50 per machine, with a thin proportional bar.
// Fixed column widths (.split in app.css) so rows line up across jobs.
function machineSplit(shares) {
  if (!shares || !shares.length) return na();
  const total = shares.reduce((a, s) => a + s.count, 0) || 1;
  return h('div', { class: 'split' },
    shares.map(s => [
      s.machine_id
        ? h('span', { class: 'small split-name machine-name' }, osSlot(s.machine_id), h('a', { href: `#/machines/${enc(s.machine_id)}`, title: s.machine_name }, s.machine_name))
        : h('span', { class: 'small muted split-name' }, s.machine_name === 'other' ? 'other (unclassified)' : s.machine_name),
      pbar((s.count / total) * 100),
      h('span', { class: 'num small' }, `${s.count} job${s.count === 1 ? '' : 's'}`),
      h('span', { class: 'num small muted', title: 'p50 duration' }, isNum(s.p50_s) ? `p50 ${fmtDur(s.p50_s)}` : 'p50 n/a'),
    ]));
}
