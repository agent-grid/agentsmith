// Shared view pieces: page header, window picker, cards, tables, states.
import { h, na, ago, fmtDur, elapsed, ghLink, isGitHubURL, shortSHA, fmtAgo, isNum } from './dom.js';
import { jobPill, ranOnWord, unknownRunner, icon, unconfirmedCell, WAITING } from './status.js';
import { clockOrStamp } from './clock.js';
import { api } from './api.js';
import { osIcon, osOf } from './icons/platform.js';
import * as kit from './kit/index.js';
import { lucide } from './icons/lucide.js';

export const WINDOWS = ['1h', '24h', '7d', '14d', '30d'];

export function windowOf(ctx, def = '24h', windows = WINDOWS) {
  const w = ctx.query.get('window');
  return windows.includes(w) ? w : def;
}

// Sample-based pages (utilization, capacity, machine charts) offer up to 7d:
// the server keeps samples for 7 days.
export const SAMPLE_WINDOWS = ['1h', '24h', '7d'];

export function windowPicker(ctx, current, windows = WINDOWS, pick = w => ctx.setQuery({ window: w })) {
  return h('div', { class: 'seg', role: 'group', 'aria-label': 'Time window' },
    windows.map(w => h('button', {
      type: 'button',
      class: w === current ? 'on' : null,
      'aria-pressed': w === current ? 'true' : 'false',
      'data-key': `window:${w}`,
      onclick: () => pick(w),
    }, w)));
}

// The freshness stamp ("updated 10s ago") sits in a fixed-width slot at the
// right end, and only on pages that auto-refresh (ctx.page_refresh).
// Every page gets an h1: a string title is the visible h1; a node title
// (breadcrumbs) gets a visually hidden h1 with the page name, so focus
// always has a heading to fall back to (kit/preserve.js).
export function pageHead(ctx, title, ...right) {
  const fresh = ctx.page_refresh !== false;
  const updated = fresh ? h('span', { class: 'updated', 'data-updated': '1' }) : null;
  const head = h('div', { class: 'page-head', 'data-scope': 'page-head' },
    typeof title === 'string' ? h('h1', null, title)
      : title.querySelector && title.querySelector('h1') ? title // a title block with its own h1 (chip, InfoTip)
        : [h('h1', { class: 'sr' }, document.title.split(' · ')[0]), title],
    h('span', { class: 'spacer' }),
    ...right,
    updated);
  if (fresh) startUpdatedClock(updated, ctx.updatedAt);
  return head;
}

let clockT = null;
function startUpdatedClock(el, at = Date.now()) {
  clearInterval(clockT);
  const paint = () => { el.textContent = `updated ${fmtAgo(new Date(at).toISOString())}`; };
  paint();
  clockT = setInterval(() => {
    if (!el.isConnected) { clearInterval(clockT); return; }
    paint();
  }, 5000);
}

export function crumbs(items) {
  const out = [];
  items.forEach(([label, href], i) => {
    if (i) out.push(h('span', { class: 'faint' }, '/'));
    out.push(href ? h('a', { href }, label) : h('span', { class: 'mono', style: 'color:var(--as-text)', 'data-crumb-current': '1' }, label));
  });
  return h('div', { class: 'crumbs' }, out);
}

export function loading(text = 'Loading…') {
  return h('div', { class: 'loading', role: 'status' }, text);
}

export function stateBox({ title, body, actions, kind }) {
  return h('div', { class: ['state', kind] },
    h('h3', null, title),
    Array.isArray(body) ? body.map(b => h('p', null, b)) : body ? h('p', null, body) : null,
    actions && actions.length ? h('div', { class: 'actions' }, actions) : null);
}

// A failed page load: one line + Retry, details behind an InfoTip (kit).
// A 404 is not retryable: it gets the not-found state with a way back.
// what: the page or item name, e.g. 'Capacity'. notFound: { text, action }
// for the 404 state (default 'Page not found.' + 'Go to Overview').
export function errorBox(err, retry, { what, notFound } = {}) {
  if (kit.isNotFound(err)) return h('div', { class: 'panel' }, kit.notFoundState(notFound || {}));
  return h('div', { class: 'panel' }, kit.errorState({ what: what || 'this page', err, retry }));
}

// A failed background refresh keeps the old data and says it is stale, in
// one line; the reason sits in the InfoTip.
export function flashStale(main, err) {
  let b = main.querySelector('[data-stale]');
  if (b && b.tip) {
    // A repeat failure: update the details in place, so an open, focused
    // Error details control stays mounted.
    b.tip.update(kit.errorFacts(err));
    return;
  }
  b = h('div', { class: 'statusline', 'data-stale': '1', role: 'status' });
  b.tip = kit.errorTip(err);
  b.append(icon('warn'), h('span', null, 'Refresh failed. Showing the last data loaded.'), b.tip);
  main.insertBefore(b, main.firstChild);
}

// A threshold judgement next to a value: the warn or fail shape plus a word
// for screen readers and a tooltip, so it is never colour alone.
export function flag(level, why) {
  const kind = level === 'fail' ? 'fail' : 'warn';
  return h('span', { class: ['flag', kind], title: why || null },
    icon(kind), h('span', { class: 'sr' }, kind === 'fail' ? ` bad${why ? ': ' + why : ''}` : ` warning${why ? ': ' + why : ''}`));
}

// level for a value against warn/fail thresholds; higherIsWorse picks the direction.
export function levelOf(v, warnAt, failAt, higherIsWorse = true) {
  if (!isNum(v)) return null;
  if (higherIsWorse) return v > failAt ? 'fail' : v > warnAt ? 'warn' : null;
  return v < failAt ? 'fail' : v < warnAt ? 'warn' : null;
}

export function card({ label, big, sub, note, extra, title }) {
  return h('div', { class: 'card', title: title || null },
    h('div', { class: 'label' }, label),
    h('div', { class: 'big' }, big),
    sub ? h('div', { class: 'sub' }, sub) : null,
    extra || null,
    note ? h('div', { class: 'note' }, note) : null);
}

export function panel(title, body, { right, flush } = {}) {
  return h('section', { class: 'panel', 'data-scope': typeof title === 'string' ? `panel:${title}` : null },
    h('div', { class: 'panel-head' }, h('h2', null, title), h('span', { class: 'spacer' }), right || null),
    h('div', { class: ['panel-body', flush ? 'flush' : null] }, body));
}

// A click on the row goes to href, but not one on a control, with a modifier
// key or that ends a text selection. The keyboard has the link in the row.
export function rowClick(tr, href) {
  tr.addEventListener('click', e => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.target.closest('a,button,details,.infotip')) return;
    if (getSelection()?.isCollapsed === false) return;
    location.hash = href;
  });
}

// Generic table. cols: [{label, num, cell: row => node|string}]. rowKey(row)
// gives each row a stable scope (e.g. job:<id>) so focus on a link in it
// survives a refresh (kit/preserve.js). rowHref(row): see rowClick.
export function table(cols, rows, { onRow, rowHref, rowClass, rowKey, cls } = {}) {
  // cls: a class of the table, whose cells then name their column for CSS.
  // c.opt: a less important column, hidden on narrow screens (app.css .opt).
  // c.full: a shortened header's full wording (title and accessible name).
  const thead = h('thead', null, h('tr', null, cols.map(c => h('th', { class: [c.num ? 'num' : null, c.opt ? 'opt' : null], title: c.title || c.full || null, 'aria-label': c.full || null }, c.label))));
  const tbody = h('tbody', null, rows.map(r => {
    const tr = h('tr', { class: [onRow || rowHref ? 'clickable' : null, rowClass ? rowClass(r) : null], 'data-scope': rowKey ? rowKey(r) : null },
      cols.map(c => {
        const v = c.cell(r);
        if (v instanceof HTMLTableCellElement) return v;
        return h('td', { class: [c.num ? 'num' : null, c.cls || null, c.opt ? 'opt' : null], 'data-label': cls ? c.label : null }, v === null || v === undefined || v === '' ? na() : v);
      }));
    if (rowHref) rowClick(tr, rowHref(r));
    return tr;
  }));
  return h('div', { class: 'table-wrap' }, h('table', { class: ['t', cls || null] }, thead, tbody));
}

export const QUEUE_HELP = 'Queue time: time from GitHub creating the job to a runner starting it. A job cancelled while waiting counts its wait up to the cancel. Any other finished job that never got a runner has no queue time. A job that still waits shows its wait when GitHub was last read for it. The time before an approval or its concurrency group let a job go is left out.';

export function durCell(job) {
  if ((job.unconfirmed || job.probably_finished_at) && job.status !== 'completed') return unconfirmedCell(job);
  if (job.status === 'in_progress' && job.started_at) {
    return h('span', { class: 'muted', title: 'elapsed, still running' }, fmtDur(elapsed(job.started_at)) + ' …');
  }
  return isNum(job.duration_s) ? fmtDur(job.duration_s) : na();
}

// How long an open job had waited when GitHub was last read for it; to now when
// the row does not say when that was.
export const waitedSoFar = job => (job.confirmed_at ? Math.max(0, (Date.parse(job.confirmed_at) - Date.parse(job.released_at || job.created_at)) / 1000) : elapsed(job.released_at || job.created_at));

// The tooltip of that wait.
export const waitedTitle = job => (job.confirmed_at ? `Waited when GitHub was last read for this job, ${clockOrStamp(job.confirmed_at)}` : 'Waiting so far');

export function queueCell(job) {
  if (job.unconfirmed && WAITING.has(job.status)) return unconfirmedCell(job);
  if (WAITING.has(job.status)) {
    return h('span', { class: 'muted', title: waitedTitle(job) }, fmtDur(waitedSoFar(job)));
  }
  return isNum(job.queue_s) ? fmtDur(job.queue_s) : na();
}

export function ranOnCell(job) {
  if (job.ran_on === 'fleet' && job.machine_id) {
    return h('span', { class: 'machine-name' }, osIcon(osOf(job.machine_id)),
      h('a', { href: `#/machines/${encodeURIComponent(job.machine_id)}` }, job.machine_name || job.machine_id));
  }
  const w = ranOnWord(job);
  if (w) return h('span', { class: 'muted' }, w);
  return h('span', { class: 'faint nowrap' }, unknownRunner(job) ? 'Unknown runner' : 'not started');
}

export const jobHref = job => `#/jobs/${encodeURIComponent(job.id)}`;

// The job's name leads to its page (pages/job.js); the icon beside it to GitHub.
export function jobNameCell(job, compactResult = false) {
  return h('td', { class: 'trunc', title: `${job.name} · run ${job.run_id}${job.run_attempt ? ' attempt ' + job.run_attempt : ''}` },
    h('span', { class: 'job-link' }, h('a', { class: 'job-name', href: jobHref(job) }, job.name), ghIcon(job)),
    compactResult ? h('span', { class: 'machine-job-compact-result' }, jobPill(job)) : null);
}

function ghIcon(job) {
  if (!isGitHubURL(job.html_url)) return null;
  const a = ghLink(job.html_url, lucide('external-link'));
  a.setAttribute('class', 'job-gh');
  a.setAttribute('aria-label', `Open ${job.name} on GitHub`);
  a.setAttribute('title', 'Open on GitHub');
  return a;
}

// Standard jobs table used by Overview, Jobs and Machine detail.
export function jobsTable(jobs, { compact = false, machine = false } = {}) {
  const job = { label: 'Job', cell: j => jobNameCell(j, machine) };
  const duration = { label: 'Duration', num: true, cell: durCell };
  const result = { label: 'Result', cell: jobPill };
  const cols = [
    ...(machine ? [job, duration, result] : [result, job]),
    { label: 'Repo', cell: j => h('span', { class: 'mono' }, j.repo), cls: 'trunc' },
    { label: 'Workflow', cell: j => j.workflow, cls: 'trunc' },
    { label: 'Branch', cell: j => (j.branch ? h('span', { class: 'mono', title: j.head_sha ? shortSHA(j.head_sha) : null }, j.branch) : null), cls: 'trunc' },
    ...(machine ? [] : [{ label: 'Ran on', cell: ranOnCell }]),
    { label: 'Queue', num: true, title: QUEUE_HELP, cell: queueCell },
    ...(machine ? [] : [duration]),
    { label: compact ? 'Created' : 'Started', num: true, cell: j => compact ? ago(j.created_at) : ago(j.started_at) },
  ];
  const wrap = table(cols, jobs, { rowKey: j => `job:${j.id}`, rowHref: jobHref });
  if (machine) wrap.classList.add('machine-jobs-table');
  return wrap;
}

export function mutedLink(href, text) {
  return h('a', { href }, text);
}

export function isMock() {
  return !!api.mode;
}
