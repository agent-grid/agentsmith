// Repos: repo → workflow → job drill-down.
//
// The repo list always includes every watched repo (SPEC: rollups start from
// the watch list), so a repo missing from it is confirmed "not watched". A
// workflow missing from a repo may just be quiet in this window, so it gets a
// wider window, never "not found".
import { h, fmtPct, fmtDur, fmtNum, isNum, pbar } from '../dom.js';
import { api } from '../api.js';
import * as ui from '../ui.js';
import * as kit from '../kit/index.js';
import { osSlot, fillOsSlots, ensureMachines } from '../icons/platform.js';
import { lucide } from '../icons/lucide.js';

export const refreshMs = 30000;
export const title = () => 'Repos';

const enc = encodeURIComponent;
const WIDEST = '30d';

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

const PASS_TIP = ['Passed ÷ (passed + failed + timed out).', 'Cancelled and skipped jobs do not count.'];
const QUEUE_TIP = '95th percentile of the time from GitHub creating a job to a runner starting it.';
const TIME_TIP = ['Completed jobs only.', 'Median and 95th: one job\'s run time.', 'Runner min: all completed jobs added up.'];

// Pass rate below 95% warns and below 80% is bad, with the shape next to it.
function passCell(v) {
  if (!isNum(v)) return kit.dash();
  const level = ui.levelOf(v, 95, 80, false);
  return h('span', { class: 'cellbar' },
    h('span', null, fmtPct(v, 1), level ? ui.flag(level, level === 'fail' ? 'below 80%' : 'below 95%') : null),
    pbar(v, level));
}

const headTip = (text, tip, label) => h('span', { class: 'th-info' }, text, kit.infoTip(tip, { label }));
const num = v => (isNum(v) ? fmtNum(v) : kit.dash());
const dur = v => (isNum(v) ? fmtDur(v) : kit.dash());
const mins = v => (isNum(v) ? fmtNum(v, v < 10 ? 1 : 0) : kit.dash());

// A job group with no completed job yet has no durations: one "No completed
// jobs" cell across the whole group instead of 0 min and dashes.
function noneCompleted(s) {
  return !isNum(s.p50_s) && !isNum(s.p95_s) && !(s.minutes > 0) && s.jobs > 0;
}

// Columns shared by every level. group: header over adjacent columns; span:
// a cell function that can cover the whole group (returns a node or null).
function statCols(get) {
  const timeSpan = x => (noneCompleted(get(x)) ? h('span', { class: 'muted nowrap' }, 'No completed jobs') : null);
  return [
    { label: 'Workflow runs', num: true, cell: x => num(get(x).runs) },
    { label: 'Job executions', num: true, cell: x => num(get(x).jobs) },
    { label: headTip('Pass rate', PASS_TIP, 'About pass rate'), num: true, cell: x => passCell(get(x).success_pct) },
    { group: headTip('Completed job time', TIME_TIP, 'About completed job time'), groupKey: 'time', span: timeSpan, label: 'Median', num: true, cell: x => dur(get(x).p50_s) },
    { groupKey: 'time', label: '95th', num: true, cell: x => dur(get(x).p95_s) },
    { groupKey: 'time', label: 'Runner min', num: true, cell: x => mins(get(x).minutes) },
    { label: headTip('Queue time 95th', QUEUE_TIP, 'About queue time'), num: true, cell: x => dur(get(x).queue_p95_s) },
  ];
}

// Table with optional grouped headers, group-spanning cells and a trailing
// chevron on rows that open a drill-down. The first cell's link is the
// keyboard target; the row click and chevron are pointer conveniences.
function rollupTable(cols, rows, { rowHref, label } = {}) {
  const grouped = cols.some(c => c.groupKey);
  const thCls = c => [c.num ? 'num' : null, c.opt ? 'opt' : null];
  let head;
  if (!grouped) {
    head = h('tr', null, cols.map(c => h('th', { class: thCls(c), scope: 'col' }, c.label)), rowHref ? h('th', { class: 'chev', 'aria-hidden': 'true' }) : null);
  } else {
    const top = [], sub = [];
    for (let i = 0; i < cols.length; i++) {
      const c = cols[i];
      if (!c.groupKey) { top.push(h('th', { class: thCls(c), rowspan: 2, scope: 'col' }, c.label)); continue; }
      if (c.group) {
        const span = cols.filter(x => x.groupKey === c.groupKey).length;
        top.push(h('th', { class: 'grp', colspan: span, scope: 'colgroup' }, c.group));
      }
      sub.push(h('th', { class: [...thCls(c), 'sub'], scope: 'col' }, c.label));
    }
    if (rowHref) top.push(h('th', { class: 'chev', rowspan: 2, 'aria-hidden': 'true' }));
    head = [h('tr', null, top), h('tr', null, sub)];
  }
  const body = rows.map(r => {
    const tds = [];
    for (let i = 0; i < cols.length; i++) {
      const c = cols[i];
      const whole = c.span ? c.span(r) : null;
      if (whole) {
        const span = cols.filter(x => x.groupKey === c.groupKey).length;
        tds.push(h('td', { colspan: span, class: 'grp-cell' }, whole));
        i += span - 1;
        continue;
      }
      const v = c.cell(r);
      tds.push(v instanceof HTMLTableCellElement ? v : h('td', { class: [c.num ? 'num' : null, c.cls || null] }, v === null || v === undefined || v === '' ? kit.dash() : v));
    }
    if (rowHref) tds.push(h('td', { class: 'chev', 'aria-hidden': 'true' }, lucide('chevron-right', { size: 14 })));
    const tr = h('tr', { class: rowHref ? 'clickable' : null }, tds);
    if (rowHref) {
      tr.addEventListener('click', e => {
        if (e.target.closest('a,button')) return;
        location.hash = rowHref(r);
      });
    }
    return tr;
  });
  return h('div', { class: 'table-wrap' }, h('table', { class: ['t', 'rollup', grouped ? 'grouped' : null], 'aria-label': label || null }, h('thead', null, head), h('tbody', null, body)));
}

// Title block for drill-downs: the parent trail above, the item as the H1.
function drillTitle(trail, name) {
  return h('div', { class: 'drill-title' }, ui.crumbs(trail), h('h1', { class: 'mono' }, name));
}

function widerAction(ctx, win, fallback) {
  if (win !== WIDEST) return { label: `View ${WIDEST}`, onClick: () => ctx.setQuery({ window: WIDEST }) };
  return fallback;
}

export function view(ctx, data) {
  const main = ctx.main;
  const win = ui.windowOf(ctx, '7d');
  const { owner, repo, workflow } = ctx.params;
  const items = data.items || [];
  const full = owner && repo ? `${owner}/${repo}` : null;
  const reposHref = `#/repos${winQS(ctx)}`;
  const panel = (title, body, opts) => main.appendChild(ui.panel(title, body, opts));
  const bare = node => main.appendChild(h('section', { class: 'panel' }, node));
  // Runner glyphs are decoration: render now, add them when the shared
  // machine list (cached for 5 min) is in.
  if (workflow) ensureMachines(api.machines).then(() => fillOsSlots(main));

  if (!full) {
    main.appendChild(ui.pageHead(ctx, 'Repos', ui.windowPicker(ctx, win)));
    if (!items.length) {
      bare(kit.emptyState({ text: 'No watched repos.', action: { label: 'Add repository', href: '#/settings?watch=1', icon: 'plus', primary: true } }));
      return;
    }
    const cols = [
      { label: 'Repo', cell: r => h('a', { href: repoHref(r.repo, ctx), class: 'mono' }, r.repo) },
      { label: 'Workflows', num: true, cell: r => String(r.workflows.length) },
      ...statCols(r => r.stats),
    ];
    panel(`Watched repos · ${win}`, rollupTable(cols, items, { rowHref: r => repoHref(r.repo, ctx), label: 'Watched repos' }), { flush: true });
    return;
  }

  const r = items.find(x => x.repo.toLowerCase() === full.toLowerCase());
  const name = r ? r.repo : full;

  if (!workflow) {
    main.appendChild(ui.pageHead(ctx, drillTitle([['Repos', reposHref]], name), ui.windowPicker(ctx, win)));
    if (!r) {
      bare(kit.notFoundState({ text: 'Repository not watched.', action: { label: 'All repos', href: reposHref, icon: 'arrow-left' } }));
      return;
    }
    if (!r.workflows.length) {
      bare(kit.emptyState({ text: `No jobs in the last ${win}.`, action: widerAction(ctx, win, { label: 'All repos', href: reposHref, icon: 'arrow-left' }) }));
      return;
    }
    const cols = [
      { label: 'Workflow', cell: w => h('a', { href: wfHref(name, w.workflow, ctx) }, w.workflow), cls: 'trunc' },
      { label: 'Job names', num: true, cell: w => String(w.jobs.length) },
      ...statCols(w => w.stats),
    ];
    panel(`Workflows · ${win}`, rollupTable(cols, r.workflows, { rowHref: w => wfHref(name, w.workflow, ctx), label: 'Workflows' }), { flush: true });
    return;
  }

  const benchHref = `#/benchmarks?repo=${enc(name)}&workflow=${enc(workflow)}&window=${enc(win)}`;
  const compare = r ? kit.action({ label: 'Compare machines', href: benchHref, icon: 'chart-column' }) : null;
  main.appendChild(ui.pageHead(ctx, drillTitle([['Repos', reposHref], [name, repoHref(name, ctx)]], workflow), ...[compare, ui.windowPicker(ctx, win)].filter(Boolean)));
  if (!r) {
    bare(kit.notFoundState({ text: 'Repository not watched.', action: { label: 'All repos', href: reposHref, icon: 'arrow-left' } }));
    return;
  }
  const w = r.workflows.find(x => x.workflow === workflow);
  if (!w) {
    bare(kit.emptyState({ text: `No jobs in the last ${win}.`, action: widerAction(ctx, win, { label: `Back to ${name}`, href: repoHref(name, ctx), icon: 'arrow-left' }) }));
    return;
  }
  const jobsHref = j => `#/jobs?repo=${enc(name)}&workflow=${enc(workflow)}&name=${enc(j.name)}&window=${enc(win)}`;
  const cols = [
    { label: 'Job', cell: j => h('a', { href: jobsHref(j) }, j.name), cls: 'trunc' },
    ...statCols(j => j.stats),
    { label: 'Runner distribution', cell: j => runnerDistribution(j.machines) },
  ];
  panel(`Jobs · ${win}`, rollupTable(cols, w.jobs, { label: 'Jobs' }), { flush: true });
}

// Runner distribution: one compact stacked bar per job; the per-runner
// counts and medians sit in a disclosure under it.
// Fleet machines first, largest share first, alternating dark and mid
// shades; GitHub-hosted and unknown runners last in the light shade.
const FLEET_TONES = ['strong', 'mid'];
function runnerName(s) {
  if (s.machine_name === 'other') return 'Unknown runner';
  return s.machine_name;
}

function runnerDistribution(shares) {
  if (!shares || !shares.length) return kit.dash();
  shares = shares.slice().sort((a, b) => (!!b.machine_id - !!a.machine_id) || b.count - a.count);
  let fi = 0;
  const segs = shares.map(s => ({ label: runnerName(s), value: s.count, tone: s.machine_id ? FLEET_TONES[fi++ % 2] : 'weak' }));
  const bar = kit.stackBar({ segments: segs, label: 'Runner distribution', format: v => `${fmtNum(v, 0)} job${v === 1 ? '' : 's'}`, legend: false });
  const n = shares.length;
  const list = h('table', { class: 'dist-list' },
    h('thead', null, h('tr', null, h('th', { scope: 'col' }, 'Runner'), h('th', { scope: 'col', class: 'num' }, 'Jobs'), h('th', { scope: 'col', class: 'num' }, 'Median'))),
    h('tbody', null, shares.map((s, i) => h('tr', null,
      h('td', { class: 'dist-name' }, h('i', { class: ['swatch', 'stack-seg', segs[i].tone], 'aria-hidden': 'true' }),
        s.machine_id
          ? h('span', { class: 'machine-name' }, osSlot(s.machine_id), h('a', { href: `#/machines/${enc(s.machine_id)}`, title: s.machine_name }, s.machine_name))
          : h('span', { class: 'muted' }, runnerName(s))),
      h('td', { class: 'num' }, fmtNum(s.count, 0)),
      h('td', { class: 'num muted' }, isNum(s.p50_s) ? fmtDur(s.p50_s) : kit.dash())))));
  return h('div', { class: 'dist' }, bar,
    h('details', { class: 'dist-more' }, h('summary', null, n === 1 ? runnerName(shares[0]) : `${n} runners`), list));
}
