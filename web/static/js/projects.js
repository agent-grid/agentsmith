// The global project filter (SPEC §7.1): the picker in the page header, the
// "Filtered: acme/web ✕" chip under it, and selection(), which pages call
// from load() to get the repos to send as repos=. The rules live in
// projectstate.js.
import { h } from './dom.js';
import { api, afterWrite } from './api.js';
import { lucide } from './icons/lucide.js';
import { KEY, MAX, SEARCH_AT, resolve, label, search } from './projectstate.js';
import { isCurrent } from './navstate.js';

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
  const q = ctx.query;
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
    history.replaceState({ ...(history.state || {}), projects: r.url }, '', url);
  }
  return out;
}

// After the picker or the chip changes the filter, the next render puts
// focus back on the picker button (the old one is gone with the page).
let refocus = false;

// Pick repos (none: all projects): remember them and re-route.
export function setRepos(ctx, repos) {
  refocus = true;
  const v = [...repos].sort().join(',');
  remember(v);
  const before = location.hash;
  ctx.setQuery({ repos: v || null, repo: null });
  if (location.hash === before) ctx.reload();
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

// The header picker, the first action in every page header: a button that
// opens a small panel of watched repos. Ticks are a draft until Apply (or
// Enter); clicking a repo's name applies that repo alone at once. Escape,
// Cancel or a click outside drop the draft. The page doesn't refresh while
// the panel is open. null with no watched repos (nothing to filter by).
export function picker(ctx, sel) {
  const watched = sel && sel.watched;
  if (!watched || !watched.length) return null;
  const draft = new Set(sel.repos);
  const btn = h('button', {
    type: 'button', class: ['btn', 'proj-btn', sel.repos.length ? 'set' : null],
    'aria-haspopup': 'dialog', 'aria-expanded': 'false', 'data-key': 'projects:picker',
    title: sel.repos.length ? sel.repos.join(', ') : null,
  }, lucide('folder-git-2'), h('span', { class: 'lbl' }, label(sel.repos)));
  const pop = h('div', { class: 'proj-pop', role: 'dialog', 'aria-label': 'Filter by project', hidden: true });
  const wrap = h('div', { class: 'proj' }, btn, pop);

  const list = h('ul', { class: 'proj-list' });
  const note = h('p', { class: 'small muted proj-note', role: 'status' });
  const all = h('button', { type: 'button', class: 'btn small', 'data-key': 'projects:all' }, 'Show all projects');
  const apply = h('button', { type: 'button', class: 'btn primary small', 'data-key': 'projects:apply' }, 'Apply');
  const cancel = h('button', { type: 'button', class: 'btn ghost small' }, 'Cancel');
  const find = watched.length > SEARCH_AT
    ? h('input', { type: 'search', class: 'proj-search', placeholder: 'Search repos', 'aria-label': 'Search repos', autocomplete: 'off' })
    : null;

  const paint = () => {
    const shown = search(watched, find ? find.value : '');
    const full = draft.size >= MAX;
    list.replaceChildren(...shown.map(r => {
      const box = h('input', { type: 'checkbox', value: r, checked: draft.has(r), disabled: full && !draft.has(r), 'aria-label': `Select ${r}` });
      box.addEventListener('change', () => {
        if (box.checked) draft.add(r); else draft.delete(r);
        paint();
        const again = list.querySelector(`input[value="${CSS.escape(r)}"]`);
        if (again) again.focus();
      });
      // The checkbox batches for Apply; the name applies this repo alone.
      const only = h('button', { type: 'button', class: 'proj-only mono', title: `Show only ${r}`, 'data-key': `projects:only:${r}` }, r);
      only.addEventListener('click', () => { close(false); setRepos(ctx, [r]); });
      return h('li', null, h('label', { class: 'proj-tick' }, box), only);
    }));
    if (!shown.length) list.appendChild(h('li', { class: 'muted small' }, 'No matching repos.'));
    note.textContent = full ? `At most ${MAX} projects.` : draft.size ? `${draft.size} selected` : 'Showing all projects';
  };

  const applyDraft = () => { const v = [...draft]; close(false); setRepos(ctx, v); };
  let onDoc = null;
  const close = (focus = true) => {
    if (pop.hidden) return;
    pop.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    document.removeEventListener('mousedown', onDoc, true);
    ctx.paused = false;
    if (focus) btn.focus();
  };
  const open = () => {
    draft.clear();
    sel.repos.forEach(r => draft.add(r));
    if (find) find.value = '';
    paint();
    pop.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    ctx.paused = true;
    onDoc = e => { if (!wrap.contains(e.target)) close(false); };
    document.addEventListener('mousedown', onDoc, true);
    (find || list.querySelector('input') || apply).focus();
  };

  btn.addEventListener('click', () => (pop.hidden ? open() : close()));
  pop.addEventListener('keydown', e => {
    if (e.key === 'Escape') { e.preventDefault(); close(); return; }
    // Enter applies the draft, except on a button, which does its own thing.
    if (e.key === 'Enter' && !(e.target && e.target.tagName === 'BUTTON')) { e.preventDefault(); applyDraft(); }
  });
  if (find) find.addEventListener('input', paint);
  all.addEventListener('click', () => { close(false); setRepos(ctx, []); });
  cancel.addEventListener('click', () => close());
  apply.addEventListener('click', () => applyDraft());

  pop.append(...[find, list, note].filter(Boolean), h('div', { class: 'proj-actions' }, all, h('span', { class: 'spacer' }), cancel, apply));
  if (refocus) {
    refocus = false;
    setTimeout(() => { if (btn.isConnected !== false) btn.focus(); }, 0);
  }
  return wrap;
}
