// Jobs: filterable, paginated table. Filters live in the URL hash.
//
// Vocabulary (one set of words for filters, chips and cells):
//   Provider     Fleet · Your runners without an agent · GitHub-hosted · Blacksmith · … · Other (provider, SPEC §3.1.1)
//   Runner       the fleet machine's name, the name of a runner without an agent, or the provider; a dash until assigned
//   Status       Queued · Pending · Awaiting approval · Running · Passed · Failed · …
import { replaceCurrent } from '../navstate.js';
import { h, ago, fmtDur, elapsed, isNum, shortSHA } from '../dom.js';
import { api } from '../api.js';
import { clock } from '../clock.js';
import * as ui from '../ui.js';
import * as projects from '../projects.js';
import * as kit from '../kit/index.js';
import { unknownRunner, pill, jobState, unconfirmedCell, WAITING, unconfirmedWhy } from '../status.js';
import { staleSync, staleLine, asOf } from '../stale.js';
import { osIcon, osOf } from '../icons/platform.js';
import { lucide, withIcon, setLabel } from '../icons/lucide.js';
import { githubReady, CONNECT_HREF, WATCH_HREF } from '../ghstate.js';
import { PROVIDERS, providerName, providerOptions, jobProvider, OWN_NO_AGENT, OWN_NO_AGENT_ONE, OWN_NO_AGENT_HELP, OWN_NO_AGENT_LIMITS, OTHER_HELP } from '../providers.js';
import { openProviderRules } from '../providerrules.js';
import { placementLine } from '../routing.js';

export const refreshMs = 30000;
export const title = () => 'Jobs';

// The repo is the global project filter (projects.js, SPEC §7.1), not one
// of these: an old ?repo= link becomes ?repos=.
const FILTERS = ['workflow', 'name', 'machine', 'provider', 'ran_on', 'status', 'conclusion', 'branch'];
const MORE = ['name', 'machine', 'branch']; // behind "More filters"
const PAGE = 50;

// ran_on is still accepted in links from older pages.
const RUNNER_TYPES = [['fleet', 'Fleet'], [OWN_NO_AGENT, providerName(OWN_NO_AGENT)], ['hosted', 'GitHub-hosted'], ['other', 'Third party or not identified']];
const RUNNER_TYPE_HELP = [
  'Fleet: a runner on one of your machines.',
  `Your runners without an agent: ${OWN_NO_AGENT_HELP} ${OWN_NO_AGENT_LIMITS}`,
  'On other runners, the provider is named from the job\'s runner labels, runner name and runner group: GitHub-hosted, GitHub larger runners, Blacksmith, Depot, Namespace, WarpBuild, BuildJet or Ubicloud.',
  OTHER_HELP,
];

// Status choices: GitHub's lifecycle status and conclusion in one menu.
// Values are "status:<v>" or "conclusion:<v>".
const STATUS_GROUPS = [
  ['In progress', [['status:queued', 'Queued'], ['status:pending', 'Pending'], ['status:waiting', 'Awaiting approval'], ['status:in_progress', 'Running on GitHub'],
    // The Overview's two counts (api.JobsRunning, api.JobsLikelyDone): together less than Running on GitHub by the unconfirmed jobs.
    ['status:running', 'Running'], ['status:likely_done', 'Likely done']]],
  ['Finished', [['conclusion:success', 'Passed'], ['conclusion:failure', 'Failed'], ['conclusion:timed_out', 'Timed out'], ['conclusion:cancelled', 'Cancelled'], ['status:completed', 'Any result']]],
];
const STATUS_WORD = Object.fromEntries(STATUS_GROUPS.flatMap(([, opts]) => opts));

const QUEUE_TIP = 'Time from GitHub creating the job to a runner starting it. A job cancelled before a runner took it counts with the time until the cancel. A job still waiting shows its wait when GitHub was last read for it. The time before an approval or its concurrency group let a job go is left out.';

// More filters: null follows the filters (open when one of them is set);
// true/false is the user's own choice, kept across the 30 s refresh.
let moreOpen = null;
let moreSig = null; // the More-filter values last rendered; a new value resets moreOpen
let moreShown = false; // whether the panel was open in the last render
// The filter control the user just changed: the change re-routes the page,
// so the new render puts focus back on it.
let refocus = null;
// Settings for the first-run line, kept once fetched so a refresh renders
// the final state at once.
let lastSettings = null;

// One Status constraint: an old URL with both status and conclusion (the
// previous two controls could make one) keeps the conclusion, which implies
// completed, so the request matches the single chip shown.
function normalize(ctx) {
  const q = ctx.query;
  if (!q.get('status') || !q.get('conclusion')) return;
  q.delete('status');
  const base = location.hash.split('?')[0];
  replaceCurrent(ctx.nav, history.state, `${base}?${q.toString()}`);
}

function filtersOf(ctx) {
  normalize(ctx);
  const f = {};
  for (const k of FILTERS) {
    const v = ctx.query.get(k);
    if (v) f[k] = v;
  }
  return f;
}

export async function load(ctx) {
  const sel = await projects.selection(ctx, { legacy: true });
  const f = filtersOf(ctx);
  const win = ui.windowOf(ctx, '24h');
  const reposParam = sel.repos.join(',');
  const [jobs, repos, machines, rules] = await Promise.allSettled([
    api.jobs({ ...f, repos: reposParam, window: win, limit: PAGE }),
    api.repos(win),
    api.machines(),
    api.settings().then(st => st.provider_rules || []),
  ]);
  if (jobs.status === 'rejected') throw jobs.reason;
  const items = jobs.value.items || [];
  // First run or a quiet window: settings pick the one next step. They are
  // optional, so the page renders now and the line updates when they land.
  const settings = !items.length && !Object.keys(f).length && !sel.repos.length
    ? api.settings().then(st => (lastSettings = st), () => null)
    : null;
  return {
    window: win,
    filters: f,
    sel,
    reposParam,
    items,
    next: jobs.value.next_cursor || '',
    stale: staleSync(jobs.value.github),
    // Workflow and job choices come from the filtered projects only.
    repos: (repos.status === 'fulfilled' ? repos.value.items || [] : [])
      .filter(r => !sel.repos.length || sel.repos.includes(String(r.repo).toLowerCase())),
    machines: machines.status === 'fulfilled' ? machines.value.items || [] : [],
    // Custom providers from user rules join the Provider filter.
    providers: providerOptions(rules.status === 'fulfilled' ? rules.value : []),
    settings,
  };
}

// ---- cells ---------------------------------------------------------------

export { WAITING };
const OPEN = new Set([...WAITING, 'in_progress', 'running', 'likely_done']);

function statusWord(job) {
  if (job.status === 'waiting') return 'Awaiting approval';
  const [, w] = jobState(job);
  if (w === 'success') return 'Passed';
  if (w === 'failure') return 'Failed';
  if (w === 'startup failure') return 'Startup failed';
  return w.charAt(0).toUpperCase() + w.slice(1);
}

export function statusCell(job) {
  const [kind] = jobState(job);
  return pill(kind, statusWord(job));
}

export function runnerCell(job) {
  if (job.ran_on === 'fleet' && job.machine_id) {
    return h('span', { class: 'machine-name' }, osIcon(osOf(job.machine_id)),
      h('a', { href: `#/machines/${encodeURIComponent(job.machine_id)}` }, job.machine_name || job.machine_id));
  }
  const p = jobProvider(job);
  if (p === OWN_NO_AGENT) {
    return h('span', { class: 'own-runner', title: OWN_NO_AGENT_HELP },
      job.runner_name ? h('span', { class: 'mono' }, job.runner_name) : null,
      h('span', { class: 'muted small' }, OWN_NO_AGENT_ONE));
  }
  if (p) return h('span', { class: 'muted nowrap' }, providerName(p));
  if (job.status === 'completed' && !job.started_at) return h('span', { class: 'faint nowrap' }, 'not started');
  return unknownRunner(job) ? h('span', { class: 'faint nowrap' }, 'Unknown runner') : kit.dash();
}

// "Why here?" (SPEC.md §3.5): a disclosure under the runner of a job that
// was picked up, filled from /placement when first opened. Open ones and
// their answers survive the 30 s refresh.
const whyOpen = new Set();
const whyCache = new Map();

export function whyHere(job) {
  if (!job.started_at || !job.ran_on) return null;
  const id = String(job.id);
  const body = h('div', { class: 'why-body' });
  const fill = () => {
    if (whyCache.has(id)) {
      body.replaceChildren(placementLine(whyCache.get(id)));
      return;
    }
    body.replaceChildren(h('span', { class: 'muted' }, 'Loading…'));
    api.placement(job.id).then(p => {
      whyCache.set(id, p);
      body.replaceChildren(placementLine(p));
    }, () => body.replaceChildren(h('span', { class: 'muted' }, 'Could not load why it ran here.')));
  };
  const d = h('details', { class: 'why-here', open: whyOpen.has(id) },
    h('summary', { 'data-key': `why:${id}`, tabindex: 0 }, 'Why here?'), body);
  if (d.open) fill();
  d.addEventListener('toggle', () => {
    if (d.open) { whyOpen.add(id); fill(); } else whyOpen.delete(id);
  });
  return d;
}

function runnerWhyCell(job) {
  const why = whyHere(job);
  return why ? h('div', { class: 'runner-why' }, runnerCell(job), why) : runnerCell(job);
}

export function queueTimeCell(job) {
  if (job.unconfirmed && WAITING.has(job.status)) return unconfirmedCell(job);
  if (WAITING.has(job.status)) {
    const s = ui.waitedSoFar(job);
    if (isNum(s)) return h('span', { class: 'muted nowrap', title: ui.waitedTitle(job) }, `Waiting ${fmtDur(s)}`);
  }
  return isNum(job.queue_s) ? fmtDur(job.queue_s) : kit.dash();
}

export function durationCell(job) {
  if ((job.unconfirmed || job.probably_finished_at) && job.status === 'in_progress') return unconfirmedCell(job);
  if (job.status === 'in_progress' && job.started_at) {
    const s = elapsed(job.started_at);
    if (isNum(s)) return h('span', { class: 'running-for nowrap', title: 'Still running' }, `Running ${fmtDur(s)}`);
  }
  return isNum(job.duration_s) ? fmtDur(job.duration_s) : kit.dash();
}

function queueHead() {
  return h('span', { class: 'th-info' }, 'Queue time', kit.infoTip(QUEUE_TIP, { label: 'About queue time', key: 'jobs:queue-time' }));
}

function runnerHead() {
  return h('span', { class: 'th-info' }, 'Runner', kit.infoTip(RUNNER_TYPE_HELP, { label: 'About runner types', key: 'jobs:runner-types' }));
}

// A re-run copy (SPEC.md §6): GitHub copied this finished job into a later
// attempt of its run; it did not run again, so no statistic counts it.
const COPY_TIP = 'GitHub copied this finished job into a later attempt when the run was re-run. It did not run again, so it is not counted in minutes, durations, queue times or job counts.';

export function copyTag(job) {
  if (!job.copied) return null;
  return h('span', { class: 'row job-copy' }, h('span', { class: 'tag' }, 'Re-run copy'),
    kit.infoTip(COPY_TIP, { label: 'About re-run copies', key: `jobs:copy:${job.id}` }));
}

function statusCopyCell(job) {
  const tag = copyTag(job);
  return tag ? h('span', { class: 'status-copy' }, statusCell(job), tag) : statusCell(job);
}

function jobsTable(jobs) {
  return ui.table([
    { label: 'Status', cell: statusCopyCell },
    { label: 'Job', cell: j => ui.jobNameCell(j) },
    { label: 'Repo', cell: j => h('span', { class: 'mono' }, j.repo), cls: 'trunc' },
    { label: 'Workflow', cell: j => j.workflow, cls: 'trunc' },
    { label: 'Branch', cell: j => (j.branch ? h('span', { class: 'mono', title: j.head_sha ? shortSHA(j.head_sha) : null }, j.branch) : null), cls: 'trunc' },
    { label: runnerHead(), cell: runnerWhyCell },
    { label: queueHead(), num: true, cell: queueTimeCell },
    { label: 'Duration', num: true, cell: durationCell },
    { label: 'Started', num: true, cell: j => ago(j.started_at) },
  ], jobs, { rowKey: j => `job:${j.id}`, rowHref: ui.jobHref }); // per-row focus scope for repeated links
}

// ---- filters -------------------------------------------------------------

function select(name, label, options, value, onChange, { groups } = {}) {
  const opt = ([v, t]) => h('option', { value: v, selected: v === value }, t);
  const sel = h('select', { name, 'aria-label': label, class: value ? 'set' : null },
    h('option', { value: '' }, 'All'),
    groups ? groups.map(([g, opts]) => h('optgroup', { label: g }, opts.map(opt))) : options.map(opt));
  const known = groups ? groups.some(([, opts]) => opts.some(([v]) => v === value)) : options.some(([v]) => v === value);
  if (value && !known) sel.appendChild(h('option', { value, selected: true }, value));
  sel.addEventListener('change', () => { refocus = name; onChange(sel.value); });
  return h('div', { class: 'field' }, h('label', null, label), sel);
}

function statusValue(f) {
  if (f.conclusion) return `conclusion:${f.conclusion}`;
  if (f.status) return `status:${f.status}`;
  return '';
}

// Applied filters as removable chips, in one vocabulary with the controls.
function chips(f, d, set, clearAll, { showClear }) {
  const machineName = id => (d.machines.find(m => m.id === id) || {}).display_name || id;
  const list = [];
  const add = (keys, label, value, data = true) => list.push({ keys, label, value, data });
  if (f.workflow) add(['workflow'], 'Workflow', f.workflow);
  if (f.provider) add(['provider'], 'Provider', providerName(f.provider), false);
  if (f.ran_on) add(['ran_on'], 'Runner type', (RUNNER_TYPES.find(([v]) => v === f.ran_on) || [, f.ran_on])[1], false);
  if (f.status && !f.conclusion) add(['status'], 'Status', STATUS_WORD[`status:${f.status}`] || f.status, false);
  if (f.conclusion) add(['status', 'conclusion'], 'Status', STATUS_WORD[`conclusion:${f.conclusion}`] || f.conclusion, false);
  if (f.name) add(['name'], 'Job', f.name);
  if (f.machine) add(['machine'], 'Fleet machine', machineName(f.machine));
  if (f.branch) add(['branch'], 'Branch', f.branch);
  if (!list.length) return null;
  return h('div', { class: 'filter-chips' },
    h('ul', { class: 'chip-list', 'aria-label': 'Applied filters' }, list.map(c => h('li', { class: 'chip' },
      h('span', { class: 'chip-k' }, `${c.label}:`), h('span', { class: ['chip-v', c.data ? 'mono' : null] }, c.value),
      h('button', {
        type: 'button', class: 'chip-x', 'aria-label': `Remove ${c.label} filter`, title: 'Remove',
        onclick: () => set(Object.fromEntries(c.keys.map(k => [k, '']))),
      }, lucide('x', { size: 12 }))))),
    showClear ? h('button', { type: 'button', class: 'btn ghost small', onclick: clearAll }, withIcon('filter-x', 'Clear all')) : null);
}

// "Manage providers…": the provider rule editor, in a small dialog
// (providerrules.js). Hidden in demo mode, where Settings can't be saved.
function manageProviders(d) {
  if (!d.ctx) return null;
  const b = h('button', { class: 'btn link small manage-providers', type: 'button', 'data-key': 'jobs:manage-providers' }, 'Manage providers…');
  b.addEventListener('click', () => openProviderRules(d.ctx, b));
  return b;
}

function toolbar(d, set) {
  const f = d.filters;
  const workflows = d.repos.flatMap(r => r.workflows);
  const wfNames = [...new Set(workflows.map(w => w.workflow))].sort();
  const wf = f.workflow ? workflows.filter(w => w.workflow === f.workflow) : workflows;
  const jobNames = [...new Set(wf.flatMap(w => w.jobs.map(j => j.name)))].sort();

  const branch = h('input', { type: 'text', name: 'branch', class: 'mono', value: f.branch || '', placeholder: 'exact name', 'aria-label': 'Branch' });
  const branchForm = h('form', { class: 'field' }, h('label', null, 'Branch'), branch);
  // Refocus only when the value changes: an unchanged submit does not
  // navigate, so a pending refocus would fire on a later refresh.
  const setBranch = () => {
    const v = branch.value.trim();
    if (v === (f.branch || '')) return;
    refocus = 'branch';
    set({ branch: v });
  };
  branchForm.addEventListener('submit', e => { e.preventDefault(); setBranch(); });
  branch.addEventListener('change', setBranch);

  const moreSet = MORE.filter(k => f[k]).length;
  // A link or chip that changes a More filter (e.g. Repos → a job name)
  // drops the user's earlier open/closed choice, so an applied filter is
  // never hidden; a plain refresh keeps it.
  const sig = MORE.map(k => f[k] || '').join('\u0000');
  // Clearing one inside the open panel keeps it as it was shown.
  if (sig !== moreSig) {
    if (moreSet > 0) moreOpen = null;
    else if (moreShown) moreOpen = true;
    moreSig = sig;
  }
  const open = moreOpen === null ? moreSet > 0 : moreOpen;
  moreShown = open;
  const extra = h('div', { class: 'filters-more', id: 'jobs-more-filters', hidden: !open },
    select('name', 'Job', jobNames.map(n => [n, n]), f.name, v => set({ name: v })),
    select('machine', 'Fleet machine', d.machines.map(m => [m.id, m.display_name]), f.machine, v => set({ machine: v })),
    branchForm);
  const toggle = h('button', {
    type: 'button', 'data-key': 'jobs:more-filters', class: ['btn', 'ghost', 'more-toggle'], 'aria-expanded': open ? 'true' : 'false', 'aria-controls': 'jobs-more-filters',
  }, lucide('chevron-right'), h('span', { class: 'lbl' }, moreSet ? `More filters (${moreSet})` : 'More filters'));
  toggle.addEventListener('click', () => {
    moreOpen = extra.hidden;
    moreShown = moreOpen;
    extra.hidden = !moreOpen;
    toggle.setAttribute('aria-expanded', moreOpen ? 'true' : 'false');
  });

  const statusSel = select('status', 'Status', null, statusValue(f), v => {
    const [k, val] = v ? v.split(':') : ['', ''];
    set({ status: k === 'status' ? val : '', conclusion: k === 'conclusion' ? val : '' });
  }, { groups: STATUS_GROUPS });

  return h('div', { class: 'filters jobs-filters' },
    h('div', { class: 'filters-main' },
      select('workflow', 'Workflow', wfNames.map(w => [w, w]), f.workflow, v => set({ workflow: v, name: '' })),
      h('div', { class: 'provider-filter' },
        select('provider', 'Provider', d.providers || PROVIDERS, f.provider, v => set({ provider: v, ran_on: '' })),
        manageProviders(d)),
      statusSel,
      toggle),
    extra);
}

// ---- page ----------------------------------------------------------------

// No jobs and no filters: one line and the next step, no filter wall.
// The action carries a stable data-key so kit/preserve.js keeps its focus
// across a refresh.
function firstRun(ctx, d, st) {
  const el = firstRunState(ctx, d, st);
  const btn = el.querySelector('a, button');
  if (btn) btn.dataset.key = 'jobs-empty-action';
  return el;
}

function firstRunState(ctx, d, st) {
  if (st && !githubReady(st)) {
    return kit.emptyState({ text: 'No jobs yet.', action: { label: 'Connect GitHub', href: CONNECT_HREF, icon: 'plug', primary: true } });
  }
  if (st && !(st.watched_repos || []).length) {
    return kit.emptyState({ text: 'No jobs yet.', action: { label: 'Add repository', href: WATCH_HREF, icon: 'plus', primary: true } });
  }
  const wider = d.window !== '30d';
  return kit.emptyState({
    text: `No jobs in the last ${d.window}.`,
    action: wider ? { label: 'View 30d', onClick: () => ctx.setQuery({ window: '30d' }) } : null,
  });
}

export function view(ctx, d) {
  const main = ctx.main;
  const f = d.filters;
  const any = Object.keys(f).length > 0 || d.sel.repos.length > 0;
  main.appendChild(ui.pageHead(ctx, 'Jobs', projects.picker(ctx, d.sel), ui.windowPicker(ctx, d.window)));
  const filtered = projects.chip(ctx, d.sel);
  if (filtered) main.appendChild(filtered);
  const stale = d.stale ? staleNote(d.stale, d.items) : unconfirmedNote(d.items);
  if (stale) main.appendChild(stale);

  if (!d.items.length && !any) {
    refocus = null; // no toolbar on this state
    const box = main.appendChild(h('section', { class: 'panel' }, firstRun(ctx, d, lastSettings)));
    if (d.settings) {
      d.settings.then(st => {
        if (!st || !box.isConnected) return;
        const next = firstRun(ctx, d, st);
        if (next.textContent === box.textContent) return; // same line and action: keep the node and its focus
        const hadFocus = box.contains(document.activeElement);
        box.replaceChildren(next);
        const btn = next.querySelector('a, button');
        if (hadFocus && btn) btn.focus({ preventScroll: true });
      });
    }
    return;
  }

  const set = next => ctx.setQuery(next);
  const clearAll = () => ctx.setQuery(Object.fromEntries(FILTERS.map(k => [k, ''])));

  const chipRow = h('div');
  const body = h('div');
  const more = h('div', { class: 'row jobs-foot' });
  d.ctx = ctx;
  main.appendChild(ui.panel(`Jobs of the last ${d.window}`, [toolbar(d, set), chipRow, body, more], { flush: true }));
  if (refocus) {
    const el = main.querySelector(`.jobs-filters [name="${refocus}"]`);
    refocus = null;
    if (el) el.focus({ preventScroll: true });
  }

  let items = d.items.slice();
  let next = d.next;
  const paint = () => {
    chipRow.textContent = '';
    const c = chips(f, d, set, clearAll, { showClear: items.length > 0 });
    if (c) chipRow.appendChild(c);
    body.textContent = '';
    more.textContent = '';
    if (!items.length) {
      // Only the project filter on: offer all projects (Clear filters would
      // change nothing). With page filters too, say the project filter
      // stays: Clear filters clears only the page's own.
      const onlyProjects = !Object.keys(f).length;
      const scope = d.sel.repos.length ? projects.label(d.sel.repos) : '';
      body.appendChild(kit.emptyState({
        text: onlyProjects ? `No jobs for ${scope} in the last ${d.window}.`
          : `${scope ? `No ${scope} jobs match these filters. The project filter stays on.` : 'No matching jobs.'}${d.stale && OPEN.has(f.status) ? ` Open jobs are ${d.stale.asOf ? `last known, ${asOf(d.stale.asOf)}` : 'not known: GitHub has not synced yet'}.` : ''}`,
        action: onlyProjects
          ? { label: 'Show all projects', icon: 'filter-x', onClick: () => projects.setRepos(ctx, []) }
          : { label: 'Clear filters', icon: 'filter-x', onClick: clearAll },
      }));
      more.hidden = true;
      return;
    }
    more.hidden = false;
    body.appendChild(jobsTable(items));
    more.appendChild(h('span', { class: 'small muted' }, next ? `${items.length} shown` : `${items.length} job${items.length === 1 ? '' : 's'}`));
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
          const page = await api.jobs({ ...f, repos: d.reposParam, window: d.window, limit: PAGE, cursor: next });
          items = items.concat(page.items || []);
          next = page.next_cursor || '';
          paint(); // stays paused: a refresh would drop the loaded pages
        } catch (e) {
          ctx.paused = wasPaused;
          btn.disabled = false;
          setLabel(btn, 'Load more');
          more.appendChild(kit.errorState({ what: 'more jobs', err: e, inline: true }));
        }
      });
      more.appendChild(btn);
    }
  };
  paint();
}

// While no GitHub sync is current every open job here is last known (#507):
// one line says so with its time, also when the page lists none.
function staleNote(st, items) {
  const open = (items || []).filter(j => j.last_known).length;
  return h('div', { class: 'statusline', role: 'status', 'data-scope': 'jobs-stale' },
    pill('warn', open ? `${open} open job${open === 1 ? '' : 's'} below last known` : 'Open jobs outdated'),
    h('span', null, ` ${staleLine(st)}${st.asOf ? ' They may have started or finished since.' : ''}`),
    h('span', { class: 'spacer' }),
    kit.action({ label: 'Why? See Overview', href: '#/', small: true }));
}

// Open jobs GitHub has not confirmed lately (Job.unconfirmed, SPEC.md §3.1): one
// line over the table saying so, with the latest confirmation (#303). GitHub
// sync is current here (else staleNote), so the reason is the jobs' own.
function unconfirmedNote(items) {
  const open = (items || []).filter(j => j.unconfirmed && !j.probably_finished_at);
  if (!open.length) return null;
  const last = open.reduce((t, j) => (j.confirmed_at && (!t || j.confirmed_at > t) ? j.confirmed_at : t), '');
  const when = clock(last), one = open.length === 1;
  return h('div', { class: 'statusline', role: 'status', 'data-scope': 'jobs-unconfirmed' },
    pill('warn', `${open.length} open job${open.length === 1 ? '' : 's'} not confirmed`),
    h('span', { class: 'statusline-text' }, `${last ? `GitHub has not confirmed ${one ? 'it' : 'them'} since ${when}; ${one ? 'it' : 'they'} may have finished.` : `GitHub has never confirmed ${one ? 'it' : 'them'}.`} ${unconfirmedWhy(open.length)}`));
}
