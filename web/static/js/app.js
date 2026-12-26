// App shell: hash router, page lifecycle, auto-refresh that pauses when the tab
// is hidden, and the 401 → login redirect.
import { h, clear } from './dom.js';
import { api, ApiError } from './api.js';
import * as ui from './ui.js';
import { themeSwitch, wordmark } from './theme.js';
import { lucide } from './icons/lucide.js';
import { hideSparkTip, redrawCharts } from './charts.js';
import * as kit from './kit/index.js';
import { forgetWatched } from './projects.js';
import { announce, renderAround } from './filterpicker.js';
import { isCurrent, nextNavigation } from './navstate.js';
import { buildLabel, loadedBuild, watchBuild } from './newversion.js';

const NAV = [
  ['overview', 'Overview', 'layout-dashboard'],
  ['machines', 'Machines', 'server'],
  ['jobs', 'Jobs', 'list-checks'],
  ['repos', 'Repos', 'folder-git-2'],
  ['benchmarks', 'Benchmarks', 'gauge'],
  ['capacity', 'Capacity', 'chart-column'],
  ['docs', 'How it works', 'book-open'],
  ['settings', 'Settings', 'settings'],
];

const PAGES = {
  overview: () => import('./pages/overview.js'),
  machines: () => import('./pages/machines.js'),
  machine: () => import('./pages/machine.js'),
  jobs: () => import('./pages/jobs.js'),
  job: () => import('./pages/job.js'),
  repos: () => import('./pages/repos.js'),
  benchmarks: () => import('./pages/benchmarks.js'),
  capacity: () => import('./pages/capacity.js'),
  settings: () => import('./pages/settings.js'),
  docs: () => import('./pages/docs.js'),
  login: () => import('./pages/login.js'),
};

// Default 404 states for detail routes: name the missing thing and go back
// to its list. A page can override with export notFound(ctx).
const back = (label, href) => ({ label: `Back to ${label}`, href, icon: 'arrow-left' });
const NOT_FOUND = {
  machine: { text: 'Machine not found.', action: back('Machines', '#/machines') },
  job: { text: 'Job not found.', action: back('Jobs', '#/jobs') },
  repos: { text: 'Not found.', action: back('Repos', '#/repos') },
};

const root = document.getElementById('app');
const BUILD = loadedBuild() || (api.mode ? 'v0.4.0' : ''); // the mock server's version

let current = null; // { key, page, ctx }
let seq = 0;
let shownPath = null; // the hash without its query, of the last route
const build = watchBuild({ paused: () => !!current?.ctx.paused });

// Parse "#/repos/acme/web?window=7d" → { parts: ['repos','acme','web'], query }
function parseHash() {
  const raw = location.hash.replace(/^#\/?/, '');
  const [path, qs] = raw.split('?');
  const parts = path.split('/').filter(Boolean).map(p => {
    try { return decodeURIComponent(p); } catch { return p; }
  });
  return { parts, query: new URLSearchParams(qs || '') };
}

function resolve({ parts }) {
  const [head, ...rest] = parts;
  switch (head) {
    case undefined:
    case '':
    case 'overview': return { key: 'overview', nav: 'overview', params: {} };
    case 'machines':
      if (rest.length) return { key: 'machine', nav: 'machines', params: { id: rest[0] } };
      return { key: 'machines', nav: 'machines', params: {} };
    case 'jobs':
      if (rest.length) return { key: 'job', nav: 'jobs', params: { id: rest[0] } };
      return { key: 'jobs', nav: 'jobs', params: {} };
    case 'repos': return { key: 'repos', nav: 'repos', params: { owner: rest[0], repo: rest[1], workflow: rest[2] } };
    case 'benchmarks': return { key: 'benchmarks', nav: 'benchmarks', params: {} };
    case 'capacity': return { key: 'capacity', nav: 'capacity', params: {} };
    case 'settings': return { key: 'settings', nav: 'settings', params: {} };
    case 'docs': return { key: 'docs', nav: 'docs', params: {} };
    case 'login': return { key: 'login', nav: null, params: {} };
    default: return { key: 'notfound', nav: null, params: {} };
  }
}

// The frame stays from route to route, and with it the new-version bar: a route
// replaces the sidebar and the page.
let frame = null;

function shell(navKey) {
  const main = h('main', { class: 'main', id: 'main' });
  const outMsg = h('div', { class: 'msg err small', role: 'alert' });
  const logout = h('button', { class: 'btn ghost small signout', type: 'button' },
    lucide('log-out'), h('span', { class: 'lbl' }, 'Sign out'));
  logout.addEventListener('click', async () => {
    logout.disabled = true;
    outMsg.textContent = '';
    try {
      await api.logout();
    } catch (e) {
      // 401: the session is already gone, which is what we wanted.
      if (!(e instanceof ApiError && e.status === 401)) {
        outMsg.textContent = `Not signed out: ${e.message}`;
        logout.disabled = false;
        return;
      }
    }
    location.hash = '#/login';
  });
  const foot = h('div', { class: 'side-foot' },
    api.mode ? h('span', { class: 'badge', title: 'Data is generated in the browser. Open with ?mock=0 to use the server.' }, 'mock data') : null,
    themeSwitch(),
    logout,
    BUILD ? h('span', { class: 'build', title: `AgentSmith ${BUILD}` }, `Build ${buildLabel(BUILD)}`) : null,
    outMsg);
  const side = h('aside', { class: 'side' },
    h('a', { class: 'brand', href: '#/overview', 'aria-label': 'AgentSmith, overview' }, wordmark()),
    h('nav', { class: 'nav', 'aria-label': 'Main' }, NAV.map(([k, label, ico]) => h('a', {
      href: `#/${k}`, class: k === navKey ? 'active' : null, 'aria-current': k === navKey ? 'page' : null,
    }, lucide(ico), h('span', null, label)))),
    foot);
  if (frame) {
    const col = build.bar.parentNode;
    frame.removeChild(frame.firstChild);
    frame.insertBefore(side, col);
    col.removeChild(build.bar.nextSibling);
    col.appendChild(main);
  } else {
    frame = h('div', { class: 'shell' }, side, h('div', { class: 'main-col' }, build.bar, main));
  }
  if (root.firstChild !== frame) clear(root).appendChild(frame);
  return main;
}

function loginShell() {
  const main = h('main', { class: 'login-wrap' });
  clear(root).appendChild(main);
  return main;
}

function isTyping(main) {
  const active = document.activeElement;
  // A keyboard range selection lives in the chart until Enter or Escape.
  if (active?.matches?.('svg[data-selecting]')) return true;
  // An open filter menu stays mounted through a refresh (renderAround).
  return !!active && main.contains(active) && /^(INPUT|SELECT|TEXTAREA)$/.test(active.tagName) && !active.closest('.proj-pop');
}

// A refresh must leave a pressed control mounted until its click runs.
let pressed = false;
let releaseTimer;
document.addEventListener('pointerdown', () => {
  clearTimeout(releaseTimer);
  pressed = true;
}, true);
function releasePointer() {
  clearTimeout(releaseTimer);
  releaseTimer = setTimeout(() => {
    pressed = false;
    current?.ctx.flushRepaint?.();
  }, 0);
}
document.addEventListener('pointerup', releasePointer, true);
document.addEventListener('pointercancel', releasePointer, true);
window.addEventListener('blur', releasePointer);

let timer = null;
function schedule() {
  clearTimeout(timer);
  if (!current || !current.page.refreshMs) return;
  timer = setTimeout(tick, current.page.refreshMs);
}

async function tick() {
  if (!current) return;
  const ctx = current.ctx;
  if (document.hidden || pressed || ctx.paused || isTyping(ctx.main)) { schedule(); return; }
  await ctx.reload({ quiet: true });
  schedule();
}

document.addEventListener('visibilitychange', () => {
  if (!document.hidden && current && current.page.refreshMs) {
    clearTimeout(timer);
    tick();
  }
});

// The ticks of one visit to a filter menu are one history entry, pushed by the
// first. When the visit ends on the filter it began with, that entry shows the
// same page as the one before it, which a Back would seem to do nothing on:
// Back passes over it. from: the URL a visit began at; start: the entry it
// began on. unchanged is the URL of such an entry while it is the current one.
let unchanged = null;
const noteEntry = () => { unchanged = history.state?.from === location.hash ? location.hash : null; };
// Retain the page's zoom trail across filter changes and reloads. Shared
// links need only the current interval, which lives in the URL itself.
function writeFilterURL(url, replace, zoom) {
  if (replace || unchanged === location.hash) {
    history.replaceState({ from: history.state?.from, zoom }, '', url);
  } else {
    const from = location.hash || '#/overview';
    history.replaceState({ ...history.state, start: true }, '', from);
    history.pushState({ from, zoom }, '', url);
  }
  noteEntry();
}
window.addEventListener('popstate', () => {
  const same = unchanged !== null && location.hash === unchanged && history.state?.start;
  noteEntry();
  if (same) history.back();
});

async function route() {
  // With a newer build on the server, the next page comes with a full reload.
  const path = location.hash.split('?')[0], moved = shownPath !== null && path !== shownPath;
  shownPath = path;
  if (moved && build.pageLeft()) return;
  current?.ctx.openFilter?.close(false);
  announce('');
  const my = ++seq;
  // Every route change is a new navigation, even to the same URL: loads
  // from an earlier one write nothing (projects.js, SPEC §7.1).
  const nav = nextNavigation();
  clearTimeout(timer);
  const parsed = parseHash();
  const r = resolve(parsed);
  if (r.key === 'notfound') {
    const main = shell(null);
    document.title = 'Not found · AgentSmith';
    main.appendChild(kit.notFoundState());
    current = null;
    return;
  }
  const mod = await PAGES[r.key]();
  if (my !== seq) return;
  const main = r.key === 'login' ? loginShell() : shell(r.nav);
  const draw = (data, keep) => {
    const y = window.scrollY;
    const kept = keep ? kit.snapshot(main) : null;
    if (kept && ctx.openFilter?.node.contains(document.activeElement)) kept.focus = null; // it stays where it is
    const horizontal = keep ? [...main.querySelectorAll('.table-wrap')].map(e => e.scrollLeft) : [];
    // The floating chart tip belongs to the outgoing data, even if
    // the replacement has no chart (expired samples or a load error).
    hideSparkTip();
    renderAround(ctx, main, () => mod.view(ctx, data));
    if (keep) {
      window.scrollTo(0, y);
      kit.restore(main, kept);
      main.querySelectorAll('.table-wrap').forEach((e, i) => { e.scrollLeft = horizontal[i] || 0; });
    }
  };
  let repaintPending = false;
  let filtering = false; // a picked filter's data is on the way: no repaint of the old data
  let filterDue = false; // it is here, and waits only for a pressed control
  // The current hash with next's query params changed.
  const withQuery = next => {
    const q = new URLSearchParams(parsed.query);
    for (const [k, v] of Object.entries(next)) {
      if (v === null || v === undefined || v === '') q.delete(k); else q.set(k, v);
    }
    const base = location.hash.split('?')[0] || '#/overview';
    // repos=acme/web,acme/api reads better than escaped; '/' and ',' are fine in a query.
    const qs = q.toString().replace(/%2F/gi, '/').replace(/%2C/gi, ',');
    return qs ? `${base}?${qs}` : base;
  };
  const ctx = {
    main,
    params: r.params,
    query: parsed.query,
    nav,
    paused: false,
    data: null,
    // The header freshness stamp only belongs on pages that auto-refresh.
    page_refresh: !!mod.refreshMs,
    repaint() {
      repaintPending = true;
      ctx.flushRepaint();
    },
    flushRepaint() {
      if (!repaintPending || filtering || !isCurrent(ctx.nav) || !ctx.data || pressed) return;
      if (!filterDue && (ctx.paused || isTyping(main))) return;
      repaintPending = filterDue = false;
      const stale = main.querySelector('[data-stale]');
      draw(ctx.data, true);
      if (stale) main.prepend(stale);
    },
    // Re-run load() and view(). quiet: keep the current content while loading.
    // quiet: keep the current content while loading. force: an explicit
    // refresh after the user's own save, which skips the busy guard. filter:
    // a filter picked on this page (setFilter).
    async reload({ quiet = false, force = false, filter = false } = {}) {
      const mine = seq, asked = ctx.nav;
      const left = () => mine !== seq || asked !== ctx.nav || !isCurrent(asked);
      const settled = () => {
        filtering = false;
        // What paused the page goes with the old data, but not an open dialog.
        if (!document.querySelector('dialog[open]')) ctx.paused = false;
        main.removeAttribute('aria-busy');
      };
      if (!quiet) {
        ctx.openFilter?.close(false);
        clear(main).appendChild(ui.loading());
      }
      try {
        const data = await mod.load(ctx);
        if (left()) return;
        if (quiet && !force && (pressed || ctx.paused || isTyping(main))) return; // the user is busy; keep the page
        if (filter) settled();
        ctx.data = data;
        ctx.filterRetried = false;
        repaintPending = filterDue = false;
        ctx.updatedAt = Date.now();
        if (filter && pressed) { // drawn once the pressed control has had its click
          filterDue = true;
          ctx.repaint();
          return;
        }
        draw(data, quiet);
      } catch (e) {
        if (left()) return;
        if (e instanceof ApiError && e.status === 401) return; // redirect handles it
        // The project filter names a repo no longer watched (unwatched in
        // another tab, say): read the watched list afresh and load once more;
        // the filter then drops the repo with a notice. Once only, never a loop.
        if (e instanceof ApiError && e.code === 'unwatched_repo' && !ctx.filterRetried) {
          ctx.filterRetried = true;
          forgetWatched();
          return ctx.reload({ quiet, force, filter });
        }
        if (filter) {
          settled();
          ctx.data = null; // of the filter before: never shown as this one's
        }
        // What the page shows was removed: it says so, unless the user is busy.
        const gone = kit.isNotFound(e) && !(pressed || ctx.paused || isTyping(main));
        if (quiet && ctx.data && gone) ctx.data = null;
        if (quiet && ctx.data) {
          ui.flashStale(main, e);
          return;
        }
        hideSparkTip();
        renderAround(ctx, main, () => {
          // No freshness stamp: nothing was loaded.
          if (mod.title) main.appendChild(ui.pageHead({ ...ctx, page_refresh: false }, mod.title(ctx)));
          // A page may export notFound(ctx) → { text, action } for its 404
          // state (e.g. 'Machine not found.' + 'Back to Machines').
          main.appendChild(ui.errorBox(e, () => ctx.reload(), {
            what: mod.title ? mod.title(ctx) : undefined,
            notFound: mod.notFound ? mod.notFound(ctx) : NOT_FOUND[r.key],
          }));
          // A page may export loadFailed(ctx, e) → a node for what must
          // stay in reach without its data (Settings: switching the start
          // and stop of machines off).
          const rest = mod.loadFailed ? mod.loadFailed(ctx, e) : null;
          if (rest) main.appendChild(rest);
        });
      }
    },
    // Update query params on the current route without a full navigation.
    setQuery(next) {
      if (!isCurrent(ctx.nav)) return;
      location.hash = withQuery(next);
    },
    // Show the page with another filter, in place: the page stays, dimmed,
    // until the new data is here, and so does an open filter menu. Each call
    // is a navigation of its own, so the load of an earlier one draws and
    // writes nothing: the last filter picked wins, however slow the loads.
    async setFilter(next, { replace = false, said = '', zoom = history.state?.zoom } = {}) {
      if (!isCurrent(ctx.nav)) return;
      const url = withQuery(next);
      for (const [k, v] of Object.entries(next)) {
        if (v) ctx.query.set(k, v); else ctx.query.delete(k);
      }
      if (url !== location.hash) writeFilterURL(url, replace, zoom);
      const asked = ctx.nav = nextNavigation();
      filtering = true;
      hideSparkTip();
      main.setAttribute('aria-busy', 'true');
      clearTimeout(timer);
      await ctx.reload({ quiet: true, force: true, filter: true });
      if (my !== seq || asked !== ctx.nav) return;
      if (ctx.data && said) announce(said);
      schedule();
    },
  };
  current = { key: r.key, page: mod, ctx };
  if (mod.title) document.title = `${mod.title(ctx)} · AgentSmith`;
  await ctx.reload();
  if (my === seq) schedule();
}

window.addEventListener('hashchange', route);
window.addEventListener('as:unauthorized', () => {
  if (!location.hash.startsWith('#/login')) {
    const back = location.hash && !location.hash.startsWith('#/login') ? location.hash.slice(1) : '/overview';
    location.hash = `#/login?next=${encodeURIComponent(back)}`;
  }
});

// Resize redraws charts only; page state (loaded pages, drafts, armed
// buttons, the stale banner) stays as it is.
let resizeT = null;
window.addEventListener('resize', () => {
  clearTimeout(resizeT);
  resizeT = setTimeout(redrawCharts, 150);
});

// ?mock=createtoken and ?mock=created open on Settings (Create token).
if ((api.mode === 'createtoken' || api.mode === 'created') && !location.hash) location.replace('#/settings');
route();
