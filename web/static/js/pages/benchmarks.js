// Benchmarks: the same job on different fleet machines and on runners
// outside the fleet (SPEC.md §6 "Benchmark"): one column per GitHub-hosted
// image or other hosted label set, one per unmanaged self-hosted runner,
// marked External. Median duration side by side.
// The picker sits above the matrix; the comparison method, 90th percentile,
// and median queue time sit behind InfoTips.
import { h, fmtDur, fmtPct, fmtNum, isNum, osLabel } from '../dom.js';
import { api } from '../api.js';
import * as ui from '../ui.js';
import * as projects from '../projects.js';
import { OWN_NO_AGENT, OWN_NO_AGENT_ONE } from '../providers.js';
import { isCurrent, replaceCurrent } from '../navstate.js';
import * as kit from '../kit/index.js';
import { osIcon } from '../icons/platform.js';

export const refreshMs = 30000;
export const title = () => 'Benchmarks';

// A machine needs this many successful timed runs of a job for a median.
const MIN_RUNS = 3;
const WINDOW_WORDS = { '1h': 'last hour', '24h': 'last 24h', '7d': 'last 7 days', '14d': 'last 14 days', '30d': 'last 30 days' };

// repo= and workflow= are this page's own pick. With a project filter the
// choices are the filtered repos, and a pick outside them is dropped.
export async function load(ctx) {
  const sel = await projects.selection(ctx);
  let repo = (ctx.query.get('repo') || '').toLowerCase();
  let workflow = ctx.query.get('workflow') || '';
  if (sel.repos.length && repo && !sel.repos.includes(repo)) {
    // Always dropped from the request (the server would refuse it); the URL
    // only by the current navigation, so a load the user left (even for the
    // same URL) rewrites nothing. selection() may already have rewritten
    // the URL (repos= filled in or lower-cased); that is still this load.
    repo = '';
    workflow = '';
    if (isCurrent(ctx.nav)) {
      const q = ctx.query;
      q.delete('repo');
      q.delete('workflow');
      const base = location.hash.split('?')[0];
      const qs = q.toString().replace(/%2F/gi, '/').replace(/%2C/gi, ',');
      replaceCurrent(ctx.nav, history.state, qs ? `${base}?${qs}` : base);
    }
  }
  const scheduled = ctx.query.get('scheduled') === '1';
  const out = await api.benchmarks(repo, workflow, ui.windowOf(ctx, '7d'), sel.repos, scheduled);
  return { ...out, sel, scheduled };
}

function pageTitle() {
  return h('div', { class: 'cap-title' },
    h('h1', null, 'Benchmarks'),
    h('span', { class: 'tag' }, 'Successful runs'),
    kit.infoTip([
      'Each cell counts successful runs with a recorded duration for one job on one runner. Its details include the p90 (90% of runs were at or below it) and median queue time.',
      'After the fleet machines come runners without an agent: one column per runner of yours (tagged No agent), and, tagged External, one per GitHub-hosted image (its runs-on labels, such as ubuntu-latest) and one per other hosted service image.',
      `Self-hosted runners that get a new name for every job rarely reach ${MIN_RUNS} runs each, so they don't show. A provider rule in Settings groups them into one column.`,
      `Medians and speed comparisons need at least ${MIN_RUNS} successful timed runs. Median queue time includes all outcomes.`,
      'Runs differ in commit and cache state, so compare medians over many runs, not single jobs.',
    ], { label: 'How runners are compared', key: 'bench:method' }));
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

function eventFilter(ctx, scheduled) {
  const button = (only, label) => h('button', {
    type: 'button', class: scheduled === only ? 'on' : null, 'aria-pressed': String(scheduled === only),
    'data-key': only ? 'bench:scheduled' : 'bench:all', onclick: () => ctx.setQuery({ scheduled: only ? '1' : null }),
  }, label);
  return h('div', { class: 'bench-events' },
    h('div', { class: 'seg', role: 'group', 'aria-label': 'Workflow trigger' },
      button(false, 'All runs'), button(true, 'Scheduled runs only')),
    kit.infoTip('This filter keeps only jobs triggered by a GitHub schedule. For example, it separates full scheduled Storybook sweeps from faster pushes that check only changed stories.',
      { label: 'About scheduled runs', key: 'bench:trigger' }));
}

function picker(ctx, b, options, win) {
  const cur = options.find(o => o.repo === b.repo && o.workflow === b.workflow);
  const pick = [b.repo, b.workflow].filter(Boolean).join(' · ');
  const key = o => `${o.repo}\u0000${o.workflow}`;
  const sel = h('select', { id: 'bench-pick', disabled: !options.length },
    !cur && pick ? h('option', { selected: true, disabled: true }, `${pick} (no results)`) : null,
    options.map(o => h('option', { value: key(o), selected: o.repo === b.repo && o.workflow === b.workflow }, `${o.repo} · ${o.workflow}`)));
  sel.addEventListener('change', () => {
    const [repo, workflow] = sel.value.split('\u0000');
    ctx.setQuery({ repo, workflow });
  });
  const showPick = options.length || pick;
  return h('div', { class: 'bench-pick' },
    showPick ? h('label', { for: 'bench-pick', class: 'muted small' }, 'Repository / workflow') : null,
    showPick ? sel : null,
    eventFilter(ctx, b.scheduled),
    cur ? h('span', { class: 'muted small' }, h('span', { class: 'mono' }, fmtNum(cur.jobs)), ` jobs in the ${WINDOW_WORDS[win] || win}`) : null,
    cur ? kit.infoTip('Jobs of this workflow on the fleet and on external runners, any result except skipped jobs and re-run copies (finished jobs GitHub copied into a re-run). Durations use successful runs only.', { label: 'About the job count', key: 'bench:count' }) : null);
}

// "+35%": how much slower this median is than the fastest one for the job.
function slower(r, c) {
  const best = r.fastest && r.cells && r.cells[r.fastest];
  if (!best || !(best.p50_s > 0)) return null;
  const pct = (c.p50_s / best.p50_s - 1) * 100;
  return pct < 1 ? '<1%' : `+${fmtNum(pct, 0)}%`;
}

function cell(r, m, edge) {
  const c = (r.cells || {})[m.id];
  const n = c?.n ?? r.under_threshold?.[m.id] ?? 0;
  const count = h('div', { class: 'muted small' }, `${fmtNum(n)} ${n === 1 ? 'run' : 'runs'}`);
  if (!c) return h('td', { class: ['num', 'bench-none', edge] }, count);
  const fastest = r.fastest === m.id;
  const badge = fastest
    ? h('span', { class: 'bench-badge fast' }, 'Fastest')
    : slower(r, c) === null ? null : h('span', { class: 'bench-badge' }, slower(r, c));
  const tip = kit.infoTip(kit.tipFacts([
    ['Median', fmtDur(c.p50_s)],
    ['p90', fmtDur(c.p90_s)],
    ['Median queue', isNum(c.queue_p50_s) ? fmtDur(c.queue_p50_s) : kit.dash()],
    ['Success', isNum(c.success_pct) ? fmtPct(c.success_pct, 1) : kit.dash()],
    fastest ? null : ['vs fastest', isNum(c.ratio) ? `${c.ratio.toFixed(2)}×` : kit.dash()],
  ]), { label: `${r.job} on ${columnName(m)}: details`, key: `bench:${r.job}:${m.id}` });
  return h('td', { class: ['num', fastest ? 'fastest' : null, edge] },
    h('span', { class: 'bench-cell' }, h('span', { class: 'bench-p50' }, fmtDur(c.p50_s)),
      badge, tip), count);
}

const external = m => !!m.provider && m.provider !== 'fleet';
// The provider line under an external column.
const providerLabel = m => (m.provider === OWN_NO_AGENT ? OWN_NO_AGENT_ONE : m.provider_name || '');
// "GitHub-hosted · ubuntu-latest", as MCP names it; a fleet machine's name.
const columnName = m => {
  const p = external(m) ? providerLabel(m) : '';
  return p && p !== m.display_name ? `${p} · ${m.display_name}` : m.display_name;
};

// A fleet machine links to its page; an external column is its runs-on
// labels or runner name, tagged External (No agent when it is the operator's own), with the
// provider under it.
function columnHead(m) {
  if (external(m)) {
    const provider = providerLabel(m);
    const shown = provider === m.display_name ? null : provider;
    return h('span', { class: 'bench-ext-head' },
      h('span', { class: 'machine-name' }, h('span', { class: 'mono' }, m.display_name), h('span', { class: 'tag ext' }, m.provider === OWN_NO_AGENT ? 'No agent' : 'External')),
      shown ? h('span', { class: 'faint small' }, shown) : null);
  }
  return h('span', { class: 'machine-name' }, osIcon(m.os, { labelled: true }), h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.display_name));
}

export function view(ctx, b) {
  const main = ctx.main;
  const win = b.window || ui.windowOf(ctx, '7d');
  main.appendChild(ui.pageHead(ctx, pageTitle(), projects.picker(ctx, b.sel), ui.windowPicker(ctx, win)));
  const filtered = projects.chip(ctx, b.sel);
  if (filtered) main.appendChild(filtered);

  const options = b.options || [];
  main.appendChild(picker(ctx, b, options, win));
  if (!options.length) {
    main.appendChild(h('section', { class: 'panel' }, kit.emptyState({
      text: `Need ${MIN_RUNS} successful runs per machine or external runner.`,
      action: widerAction(ctx, win, { label: 'View jobs', href: '#/jobs' }),
    })));
    return;
  }

  const machines = b.machines || [];
  const rows = b.rows || [];
  // A divider before the first external column (fleet columns come first).
  const firstExt = machines.find(external);
  const edge = m => (m === firstExt && machines[0] !== m ? 'bench-ext-start' : null);
  const head = h('div', { class: 'panel-head' }, h('h2', null, 'Median duration by runner'));
  if (!rows.length || !machines.length) {
    main.appendChild(h('section', { class: 'panel' }, head, kit.emptyState({
      text: `Need ${MIN_RUNS} successful runs per machine or external runner.`, inline: true,
      action: widerAction(ctx, win, null),
    })));
    return;
  }

  const thead = h('thead', null, h('tr', null,
    h('th', null, 'Job'),
    machines.map(m => h('th', { class: ['num', edge(m)], title: m.os ? osLabel(m.os) : null }, columnHead(m)))));
  const tbody = h('tbody', null, rows.map(r => h('tr', null,
    h('td', { class: 'trunc', title: r.job }, r.job),
    machines.map(m => cell(r, m, edge(m))))));
  main.appendChild(h('section', { class: 'panel' }, head,
    h('div', { class: 'panel-body flush' }, h('div', { class: 'table-wrap' }, h('table', { class: 't bench' }, thead, tbody)))));
}
