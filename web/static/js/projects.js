// The global project filter (SPEC §7.1): the picker in the page header, the
// "Filtered: acme/web ✕" chip under it, and selection(), which pages call
// from load() to get the repos to send as repos=. The rules live in
// projectstate.js.
import { h } from './dom.js';
import { api, afterWrite } from './api.js';
import { lucide } from './icons/lucide.js';
import { KEY, MAX, SEARCH_AT, resolve, label } from './projectstate.js';
import { isCurrent, replaceCurrent } from './navstate.js';
import { filterPicker, filteredWords } from './filterpicker.js';

export { label };

// Watched repos, from settings; kept a minute so a 10 s refresh doesn't
// fetch settings each time. null when they can't be loaded.
let watchedCache = null;
const WATCHED_TTL_MS = 60000;

// Any change made from this dashboard (watching or unwatching a repo among
// them) drops the cache, so the next page reads the watched list afresh.
let watchedGen = 0;
export function forgetWatched() { watchedCache = null; watchedGen += 1; }
afterWrite(forgetWatched);

async function watchedRepos() {
  if (watchedCache && Date.now() - watchedCache.at < WATCHED_TTL_MS) return watchedCache.list;
  const gen = watchedGen;
  try {
    const st = await api.settings();
    const list = [...new Set((st.watched_repos || []).map(r => r.toLowerCase()))].sort();
    // An answer asked for before the cache was dropped may predate the
    // change that dropped it: use it, but don't keep it.
    if (gen === watchedGen) watchedCache = { at: Date.now(), list };
    return list;
  } catch {
    return watchedCache ? watchedCache.list : null;
  }
}

function stored() {
  try { return localStorage.getItem(KEY) || ''; } catch { return ''; }
}

function remember(v) {
  try {
    if (v) localStorage.setItem(KEY, v); else localStorage.removeItem(KEY);
  } catch { /* storage off: the URL still carries the filter */ }
}

// The filter recorded in the current history entry, or null.
function entryFilter() {
  const st = history.state;
  return st && typeof st.projects === 'string' ? st.projects : null;
}

// selection(ctx, { legacy }) → { repos, watched }. Applies the URL, else
// this history entry's own filter, else the remembered one; writes the
// result into the URL (without a navigation) and into the history entry,
// so Back and Forward return to it (All projects included), and keeps the
// remembered one in step. legacy: the page's old one-repo ?repo= is read
// as the filter and replaced by repos=.
//
// A load the user has already left (they navigated while Settings was on its
// way, even back to the same URL) writes nothing: no URL, history entry or
// remembered filter. That is judged by ctx.nav, the router's navigation id,
// not by the URL.
export async function selection(ctx, { legacy = false } = {}) {
  const q = ctx.query, nav = ctx.nav;
  const pick = watched => resolve({
    urlRepos: q.has('repos') ? q.get('repos') : null,
    urlRepo: legacy ? q.get('repo') : null,
    entry: entryFilter(),
    stored: stored(),
    watched,
  });
  const cached = !!(watchedCache && Date.now() - watchedCache.at < WATCHED_TTL_MS);
  let watched = await watchedRepos();
  let r = pick(watched);
  // Before dropping a name on a cached list, ask again: the repo may have
  // been watched since (in another tab, say).
  if (cached && r.dropped && r.dropped.length) {
    forgetWatched();
    watched = await watchedRepos();
    r = pick(watched);
  }
  // Another filter was picked on this page meanwhile: its own load is on the
  // way, and the router drops this one (app.js setFilter).
  if (nav !== ctx.nav) throw new Error('superseded by a newer filter');
  const out = { repos: r.repos, watched: watched || [], dropped: r.dropped || [] };
  if (!isCurrent(ctx.nav)) return out;
  if (r.remember !== null) remember(r.remember);
  const hadLegacy = legacy && q.has('repo');
  if (hadLegacy) q.delete('repo');
  if (r.url) q.set('repos', r.url); else q.delete('repos');
  const base = location.hash.split('?')[0] || '#/overview';
  const qs = q.toString().replace(/%2F/gi, '/').replace(/%2C/gi, ',');
  const url = qs ? `${base}?${qs}` : base;
  if (url !== location.hash || entryFilter() !== r.url) {
    replaceCurrent(ctx.nav, { ...history.state, projects: r.url }, url);
  }
  return out;
}

// After the chip clears the filter, the next render puts focus on the picker
// button (the chip is gone with the filter).
let refocus = false;

// Pick repos (none: all projects): remember them and show the page with them.
// replace: a further change in the same open menu, no history entry of its own.
export function setRepos(ctx, repos, { replace = false } = {}) {
  if (!isCurrent(ctx.nav)) return;
  refocus = !ctx.openFilter;
  const names = [...repos].sort();
  remember(names.join(','));
  ctx.setFilter({ repos: names.join(','), repo: null }, { replace, said: filteredWords('project', names) });
}

// "Filtered: acme/web ✕", under the page header; null with no filter. A
// repo left out because it isn't watched (never was, or no longer is: a
// shared link, a typo, an unwatch) gets one line saying so.
export function chip(ctx, sel) {
  const gone = sel && sel.dropped && sel.dropped.length
    ? h('p', { class: 'small muted proj-gone', role: 'status' },
      `Not watched, so left out of the filter: ${sel.dropped.join(', ')}.`)
    : null;
  if (!sel || !sel.repos.length) return gone;
  return h('div', { class: 'filter-chips proj-chip', 'data-scope': 'project-chip' }, gone,
    h('ul', { class: 'chip-list', 'aria-label': 'Project filter' }, h('li', { class: 'chip' },
      h('span', { class: 'chip-k' }, 'Filtered:'),
      h('span', { class: 'chip-v', title: sel.repos.join(', ') }, label(sel.repos)),
      h('button', {
        type: 'button', class: 'chip-x', 'aria-label': 'Clear the project filter', title: 'Clear',
        'data-key': 'projects:clear', onclick: () => setRepos(ctx, []),
      }, lucide('x', { size: 12 })))));
}

// The small "fleet-wide" word on a number the filter doesn't narrow.
export function fleetWide() {
  return h('span', { class: 'fleet-wide', title: 'Machine numbers can\'t be split by project: this is the whole fleet.' }, 'fleet-wide');
}

// The header picker, the first action in every page header (filterpicker.js).
// null with no watched repos (nothing to filter by).
export function picker(ctx, sel) {
  const watched = sel && sel.watched;
  if (!watched || !watched.length) return null;
  const node = filterPicker(ctx, {
    key: 'projects', kind: 'project', itemName: 'repos', icon: 'folder-git-2',
    options: watched, selected: sel.repos, caption: label, limit: MAX, searchAt: SEARCH_AT,
    onApply: (repos, how) => setRepos(ctx, repos, how), refocus,
  });
  refocus = false;
  return node;
}
