// Benchmarks: the same job on different machines, p50 side by side.
import { h, fmtDur, fmtPct, isNum, osLabel } from '../dom.js';
import { api } from '../api.js';
import * as ui from '../ui.js';

export const refreshMs = 30000;
export const title = () => 'Benchmarks';

export async function load(ctx) {
  return api.benchmarks(ctx.query.get('repo') || '', ctx.query.get('workflow') || '', ui.windowOf(ctx, '7d'));
}

export function view(ctx, b) {
  const main = ctx.main;
  const win = b.window || ui.windowOf(ctx, '7d');
  main.appendChild(ui.pageHead(ctx, 'Benchmarks', ui.windowPicker(ctx, win)));

  main.appendChild(h('div', { class: 'banner' },
    h('span', { class: 'muted' }, 'Runs differ in commit and cache state, so compare medians over many runs, not single jobs. Only successful runs count; a machine needs at least 3 of them for a job to get a cell.')));

  const options = b.options || [];
  if (!options.length) {
    main.appendChild(ui.panel('Nothing to compare yet', ui.stateBox({
      title: 'Not enough runs in this window',
      body: 'A job needs at least 3 successful runs on a machine. Pick a wider window, or come back after more jobs have run on the fleet.',
    })));
    return;
  }

  const key = o => `${o.repo}\u0000${o.workflow}`;
  const sel = h('select', { 'aria-label': 'Repo and workflow' },
    options.map(o => h('option', { value: key(o), selected: o.repo === b.repo && o.workflow === b.workflow }, `${o.repo} · ${o.workflow} (${o.jobs} jobs)`)));
  sel.addEventListener('change', () => {
    const [repo, workflow] = sel.value.split('\u0000');
    ctx.setQuery({ repo, workflow });
  });
  const picker = h('div', { class: 'row' }, h('label', { class: 'muted small' }, 'Repo · workflow'), sel);

  const machines = b.machines || [];
  const rows = b.rows || [];
  if (!rows.length || !machines.length) {
    main.appendChild(ui.panel(`${b.repo} · ${b.workflow}`, ui.stateBox({ title: 'No job has 3 successful runs on a machine yet', body: 'Pick another workflow or a wider window.' }), { right: picker }));
    return;
  }

  const thead = h('thead', null, h('tr', null,
    h('th', null, 'Job'),
    machines.map(m => h('th', { class: 'num', title: m.os ? osLabel(m.os) : null },
      h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.display_name),
      m.os ? h('span', { class: 'faint', style: 'margin-left:6px' }, osLabel(m.os)) : null))));
  const tbody = h('tbody', null, rows.map(r => {
    const present = Object.keys(r.cells || {}).length;
    return h('tr', null,
      h('td', { class: 'trunc', title: r.job }, r.job),
      machines.map(m => {
        const c = (r.cells || {})[m.id];
        if (!c) return h('td', { class: 'num faint', title: 'fewer than 3 successful runs on this machine' }, '');
        const fastest = present > 1 && r.fastest === m.id;
        const tip = `n=${c.n} · p50 ${fmtDur(c.p50_s)} · p90 ${fmtDur(c.p90_s)} · success ${isNum(c.success_pct) ? fmtPct(c.success_pct, 1) : 'n/a'}`;
        return h('td', { class: ['num', fastest ? 'fastest' : null], title: tip },
          h('span', null, fmtDur(c.p50_s)),
          fastest
            ? h('span', { class: 'mark' }, '◆ fastest')
            : h('span', { class: 'ratio' }, isNum(c.ratio) ? `${c.ratio.toFixed(2)}×` : 'n/a'),
          h('div', { class: 'small faint' }, `p90 ${fmtDur(c.p90_s)} · n=${c.n}`));
      }));
  }));
  main.appendChild(ui.panel(`${b.repo} · ${b.workflow} · p50 per machine`,
    h('div', { class: 'table-wrap' }, h('table', { class: 't' }, thead, tbody)),
    { flush: true, right: picker }));
  main.appendChild(h('p', { class: 'small muted' }, 'Ratio is this machine\'s p50 divided by the fastest p50 for the job. Empty cells: fewer than 3 successful runs there.'));
}
