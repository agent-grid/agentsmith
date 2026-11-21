// Benchmarks: the same job on different machines, median time side by side.
// The picker sits above the matrix; the comparison method, 90th percentile
// and run counts sit behind InfoTips.
import { h, fmtDur, fmtPct, fmtNum, isNum, osLabel } from '../dom.js';
import { api } from '../api.js';
import * as ui from '../ui.js';
import * as kit from '../kit/index.js';
import { osIcon } from '../icons/platform.js';

export const refreshMs = 30000;
export const title = () => 'Benchmarks';

// A machine needs this many successful runs of a job for a cell.
const MIN_RUNS = 3;
const WINDOW_WORDS = { '1h': 'last hour', '24h': 'last 24h', '7d': 'last 7 days', '14d': 'last 14 days', '30d': 'last 30 days' };

export async function load(ctx) {
  return api.benchmarks(ctx.query.get('repo') || '', ctx.query.get('workflow') || '', ui.windowOf(ctx, '7d'));
}

function pageTitle() {
  return h('div', { class: 'cap-title' },
    h('h1', null, 'Benchmarks'),
    h('span', { class: 'tag' }, 'Successful runs'),
    kit.infoTip([
      'Each cell is the median time of one job on one machine.',
      `Only successful runs count, and a machine needs at least ${MIN_RUNS} of them for a cell.`,
      'Runs differ in commit and cache state, so compare medians over many runs, not single jobs.',
    ], { label: 'How machines are compared', key: 'bench:method' }));
}

// A wider window for "not enough runs" states: 7 days first, then the next.
function wider(win) {
  const i = ui.WINDOWS.indexOf(win);
  const week = ui.WINDOWS.indexOf('7d');
  if (i >= 0 && i < week) return '7d';
  return i >= 0 && i < ui.WINDOWS.length - 1 ? ui.WINDOWS[i + 1] : null;
}
const WINDOW_LABEL = { '7d': '7 days', '14d': '14 days', '30d': '30 days' };

function widerAction(ctx, win, fallback) {
  const w = wider(win);
  return w ? { label: `View ${WINDOW_LABEL[w] || w}`, onClick: () => ctx.setQuery({ window: w }) } : fallback;
}

function picker(ctx, b, options, win) {
  const key = o => `${o.repo}\u0000${o.workflow}`;
  const sel = h('select', { id: 'bench-pick' },
    options.map(o => h('option', { value: key(o), selected: o.repo === b.repo && o.workflow === b.workflow }, `${o.repo} · ${o.workflow}`)));
  sel.addEventListener('change', () => {
    const [repo, workflow] = sel.value.split('\u0000');
    ctx.setQuery({ repo, workflow });
  });
  const cur = options.find(o => o.repo === b.repo && o.workflow === b.workflow);
  return h('div', { class: 'bench-pick' },
    h('label', { for: 'bench-pick', class: 'muted small' }, 'Repository / workflow'),
    sel,
    cur ? h('span', { class: 'muted small' }, h('span', { class: 'mono' }, fmtNum(cur.jobs)), ` fleet jobs in the ${WINDOW_WORDS[win] || win}`) : null,
    cur ? kit.infoTip('Fleet jobs of this workflow, any result except skipped. Cells use successful runs only.', { label: 'About the job count', key: 'bench:count' }) : null);
}

// "+35%": how much slower this median is than the fastest one for the job.
function slower(r, c) {
  const best = r.fastest && r.cells && r.cells[r.fastest];
  if (!best || !(best.p50_s > 0)) return null;
  const pct = (c.p50_s / best.p50_s - 1) * 100;
  return pct < 1 ? '<1%' : `+${fmtNum(pct, 0)}%`;
}

function cell(r, m) {
  const c = (r.cells || {})[m.id];
  if (!c) return h('td', { class: 'num bench-none' }, h('span', { class: 'faint small' }, `<${MIN_RUNS} runs`));
  const fastest = r.fastest === m.id;
  const badge = fastest
    ? h('span', { class: 'bench-badge fast' }, 'Fastest')
    : slower(r, c) === null ? null : h('span', { class: 'bench-badge' }, slower(r, c));
  const tip = kit.infoTip(kit.tipFacts([
    ['Runs', String(c.n)],
    ['Median', fmtDur(c.p50_s)],
    ['90th percentile', fmtDur(c.p90_s)],
    ['Success', isNum(c.success_pct) ? fmtPct(c.success_pct, 1) : kit.dash()],
    fastest ? null : ['vs fastest', isNum(c.ratio) ? `${c.ratio.toFixed(2)}×` : kit.dash()],
  ]), { label: `${r.job} on ${m.display_name}: details`, key: `bench:${r.job}:${m.id}` });
  return h('td', { class: ['num', fastest ? 'fastest' : null] },
    h('span', { class: 'bench-cell' }, h('span', { class: 'bench-p50' }, fmtDur(c.p50_s)), badge, tip));
}

export function view(ctx, b) {
  const main = ctx.main;
  const win = b.window || ui.windowOf(ctx, '7d');
  main.appendChild(ui.pageHead(ctx, pageTitle(), ui.windowPicker(ctx, win)));

  const options = b.options || [];
  if (!options.length) {
    main.appendChild(h('section', { class: 'panel' }, kit.emptyState({
      text: `Need ${MIN_RUNS} successful runs per machine.`,
      action: widerAction(ctx, win, { label: 'View jobs', href: '#/jobs' }),
    })));
    return;
  }

  main.appendChild(picker(ctx, b, options, win));

  const machines = b.machines || [];
  const rows = b.rows || [];
  const head = h('div', { class: 'panel-head' }, h('h2', null, 'Median time by machine'));
  if (!rows.length || !machines.length) {
    main.appendChild(h('section', { class: 'panel' }, head, kit.emptyState({
      text: `Need ${MIN_RUNS} successful runs per machine.`, inline: true,
      action: widerAction(ctx, win, null),
    })));
    return;
  }

  const thead = h('thead', null, h('tr', null,
    h('th', null, 'Job'),
    machines.map(m => h('th', { class: 'num', title: m.os ? osLabel(m.os) : null },
      h('span', { class: 'machine-name' }, osIcon(m.os, { labelled: true }), h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.display_name))))));
  const tbody = h('tbody', null, rows.map(r => h('tr', null,
    h('td', { class: 'trunc', title: r.job }, r.job),
    machines.map(m => cell(r, m)))));
  main.appendChild(h('section', { class: 'panel' }, head,
    h('div', { class: 'panel-body flush' }, h('div', { class: 'table-wrap' }, h('table', { class: 't bench' }, thead, tbody)))));
}
