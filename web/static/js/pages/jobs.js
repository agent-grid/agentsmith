// Jobs: filterable, paginated table. Filters live in the URL hash.
import { h } from '../dom.js';
import { api } from '../api.js';
import * as ui from '../ui.js';
import { withIcon, setLabel } from '../icons/lucide.js';

export const refreshMs = 30000;
export const title = () => 'Jobs';

const FILTERS = ['repo', 'workflow', 'name', 'machine', 'ran_on', 'status', 'conclusion', 'branch'];
const PAGE = 50;

function filtersOf(ctx) {
  const f = {};
  for (const k of FILTERS) {
    const v = ctx.query.get(k);
    if (v) f[k] = v;
  }
  return f;
}

export async function load(ctx) {
  const f = filtersOf(ctx);
  const win = ui.windowOf(ctx, '24h');
  const [jobs, repos, machines] = await Promise.allSettled([
    api.jobs({ ...f, window: win, limit: PAGE }),
    api.repos(win),
    api.machines(),
  ]);
  if (jobs.status === 'rejected') throw jobs.reason;
  return {
    window: win,
    filters: f,
    items: jobs.value.items || [],
    next: jobs.value.next_cursor || '',
    repos: repos.status === 'fulfilled' ? repos.value.items || [] : [],
    machines: machines.status === 'fulfilled' ? machines.value.items || [] : [],
  };
}

function select(name, label, options, value, onChange) {
  const sel = h('select', { name, 'aria-label': label },
    h('option', { value: '' }, 'any'),
    options.map(([v, t]) => h('option', { value: v, selected: v === value }, t)));
  if (value && !options.some(([v]) => v === value)) sel.appendChild(h('option', { value, selected: true }, value));
  sel.addEventListener('change', () => onChange(sel.value));
  return h('div', { class: 'field' }, h('label', null, label), sel);
}

export function view(ctx, d) {
  const main = ctx.main;
  const f = d.filters;
  main.appendChild(ui.pageHead(ctx, 'Jobs', ui.windowPicker(ctx, d.window)));
  const set = (k, v) => {
    const next = { [k]: v };
    if (k === 'repo') { next.workflow = ''; next.name = ''; }
    if (k === 'workflow') next.name = '';
    ctx.setQuery(next);
  };
  const repo = d.repos.find(r => r.repo === f.repo);
  const workflows = repo ? repo.workflows : d.repos.flatMap(r => r.workflows);
  const wfNames = [...new Set(workflows.map(w => w.workflow))].sort();
  const wf = f.workflow ? workflows.filter(w => w.workflow === f.workflow) : workflows;
  const jobNames = [...new Set(wf.flatMap(w => w.jobs.map(j => j.name)))].sort();

  const branch = h('input', { type: 'text', class: 'mono', value: f.branch || '', placeholder: 'exact name', 'aria-label': 'Branch' });
  const branchForm = h('form', { class: 'field' }, h('label', null, 'Branch'), branch);
  branchForm.addEventListener('submit', e => { e.preventDefault(); set('branch', branch.value.trim()); });
  branch.addEventListener('change', () => set('branch', branch.value.trim()));

  const any = Object.keys(f).length > 0;
  const bar = h('div', { class: 'filters' },
    select('repo', 'Repo', d.repos.map(r => [r.repo, r.repo]), f.repo, v => set('repo', v)),
    select('workflow', 'Workflow', wfNames.map(w => [w, w]), f.workflow, v => set('workflow', v)),
    select('name', 'Job', jobNames.map(n => [n, n]), f.name, v => set('name', v)),
    select('machine', 'Machine', d.machines.map(m => [m.id, m.display_name]), f.machine, v => set('machine', v)),
    select('ran_on', 'Ran on', [['fleet', 'fleet'], ['hosted', 'GitHub-hosted'], ['other', 'other (unclassified)']], f.ran_on, v => set('ran_on', v)),
    select('status', 'Status', [['queued', 'queued'], ['in_progress', 'running'], ['completed', 'completed'], ['waiting', 'waiting'], ['pending', 'pending']], f.status, v => set('status', v)),
    select('conclusion', 'Result', [['success', 'success'], ['failure', 'failure'], ['cancelled', 'cancelled'], ['timed_out', 'timed out']], f.conclusion, v => set('conclusion', v)),
    branchForm,
    any ? h('div', { class: 'field' }, h('label', null, ' '), h('button', { class: 'btn', type: 'button', onclick: () => ctx.setQuery(Object.fromEntries(FILTERS.map(k => [k, '']))) }, withIcon('filter-x', 'Clear filters'))) : null);

  const body = h('div');
  const more = h('div', { style: 'padding:10px 14px', class: 'row' });
  const p = ui.panel(`Jobs created in the last ${d.window}`, [bar, body, more], { flush: true, right: h('span', { class: 'small muted' }, ui.QUEUE_HELP) });
  main.appendChild(p);

  let items = d.items.slice();
  let next = d.next;
  const paint = () => {
    body.textContent = '';
    if (!items.length) {
      body.appendChild(ui.stateBox(any
        ? { title: 'No jobs match these filters', body: 'Clear a filter or pick a wider set.', actions: [h('button', { class: 'btn', type: 'button', onclick: () => ctx.setQuery(Object.fromEntries(FILTERS.map(k => [k, '']))) }, withIcon('filter-x', 'Clear filters'))] }
        : { title: 'No jobs yet', body: 'Jobs from watched repos appear after the next GitHub poll. Check that a token is set and repos are watched in Settings.', actions: [h('a', { class: 'btn', href: '#/settings' }, 'Open Settings')] }));
    } else {
      body.appendChild(ui.jobsTable(items));
    }
    more.textContent = '';
    more.appendChild(h('span', { class: 'small muted' }, `${items.length} shown${next ? '' : ' · end of list'}`));
    if (next) {
      const btn = h('button', { class: 'btn', type: 'button' }, withIcon('chevrons-down', 'Load more'));
      btn.addEventListener('click', async () => {
        btn.disabled = true;
        setLabel(btn, 'Loading…');
        // Pause before awaiting, so a background refresh that lands meanwhile
        // cannot replace the table this page is appended to.
        const wasPaused = ctx.paused;
        ctx.paused = true;
        try {
          const page = await api.jobs({ ...f, window: d.window, limit: PAGE, cursor: next });
          items = items.concat(page.items || []);
          next = page.next_cursor || '';
          paint(); // stays paused: a refresh would drop the loaded pages
        } catch (e) {
          ctx.paused = wasPaused;
          btn.disabled = false;
          setLabel(btn, 'Load more');
          more.appendChild(h('span', { class: 'msg err' }, e.message));
        }
      });
      more.appendChild(btn);
    }
  };
  paint();
}
