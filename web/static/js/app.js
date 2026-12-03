// App shell: hash router, page lifecycle, auto-refresh that pauses when the tab
// is hidden, and the 401 → login redirect.
import { h, clear } from './dom.js';
import { api, ApiError } from './api.js';
import * as ui from './ui.js';
import { themeSwitch, wordmark } from './theme.js';
import { lucide } from './icons/lucide.js';
import { redrawCharts } from './charts.js';
import * as kit from './kit/index.js';
import { forgetWatched } from './projects.js';
import { isCurrent, nextNavigation } from './navstate.js';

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
  repos: { text: 'Not found.', action: back('Repos', '#/repos') },
};

const root = document.getElementById('app');

let current = null; // { key, page, ctx }
let seq = 0;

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
    case 'jobs': return { key: 'jobs', nav: 'jobs', params: {} };
    case 'repos': return { key: 'repos', nav: 'repos', params: { owner: rest[0], repo: rest[1], workflow: rest[2] } };
    case 'benchmarks': return { key: 'benchmarks', nav: 'benchmarks', params: {} };
    case 'capacity': return { key: 'capacity', nav: 'capacity', params: {} };
    case 'settings': return { key: 'settings', nav: 'settings', params: {} };
    case 'docs': return { key: 'docs', nav: 'docs', params: {} };
    case 'login': return { key: 'login', nav: null, params: {} };
    default: return { key: 'notfound', nav: null, params: {} };
  }
}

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
    outMsg);
  const side = h('aside', { class: 'side' },
    h('a', { class: 'brand', href: '#/overview', 'aria-label': 'Agent Smith, overview' }, wordmark()),
    h('nav', { class: 'nav', 'aria-label': 'Main' }, NAV.map(([k, label, ico]) => h('a', {
      href: `#/${k}`, class: k === navKey ? 'active' : null, 'aria-current': k === navKey ? 'page' : null,
    }, lucide(ico), h('span', null, label)))),
    foot);
  clear(root).appendChild(h('div', { class: 'shell' }, side, main));
  return main;
}

function loginShell() {
  const main = h('main', { class: 'login-wrap' });
  clear(root).appendChild(main);
  return main;
}

function isTyping(main) {
  const active = document.activeElement;
  return !!active && main.contains(active) && /^(INPUT|SELECT|TEXTAREA)$/.test(active.tagName);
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

async function route() {
  current?.ctx.closeHeaderFilter?.(false);
  const my = ++seq;
  // Every route change is a new navigation, even to the same URL: loads
  // from an earlier one write nothing (projects.js, SPEC §7.1).
  const nav = nextNavigation();
  clearTimeout(timer);
  const parsed = parseHash();
  const r = resolve(parsed);
  if (r.key === 'notfound') {
    const main = shell(null);
    document.title = 'Not found · Agent Smith';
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
    const horizontal = keep ? [...main.querySelectorAll('.table-wrap')].map(e => e.scrollLeft) : [];
    clear(main);
    mod.view(ctx, data);
    if (keep) {
      window.scrollTo(0, y);
      kit.restore(main, kept);
      main.querySelectorAll('.table-wrap').forEach((e, i) => { e.scrollLeft = horizontal[i] || 0; });
    }
  };
  let repaintPending = false;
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
      if (!repaintPending || !isCurrent(nav) || !ctx.data || pressed || ctx.paused || isTyping(main)) return;
      repaintPending = false;
      const stale = main.querySelector('[data-stale]');
      draw(ctx.data, true);
      if (stale) main.prepend(stale);
    },
    // Re-run load() and view(). quiet: keep the current content while loading.
    // quiet: keep the current content while loading. force: an explicit
    // refresh after the user's own save, which skips the busy guard.
    async reload({ quiet = false, force = false } = {}) {
      const mine = seq;
      if (!quiet) {
        clear(main).appendChild(ui.loading());
      }
      try {
        const data = await mod.load(ctx);
        if (mine !== seq || !isCurrent(nav)) return;
        if (quiet && !force && (pressed || ctx.paused || isTyping(main))) return; // the user is busy; keep the page
        ctx.data = data;
        ctx.filterRetried = false;
        repaintPending = false;
        ctx.updatedAt = Date.now();
        draw(data, quiet);
      } catch (e) {
        if (mine !== seq || !isCurrent(nav)) return;
        if (e instanceof ApiError && e.status === 401) return; // redirect handles it
        // The project filter names a repo no longer watched (unwatched in
        // another tab, say): read the watched list afresh and load once more;
        // the filter then drops the repo with a notice. Once only, never a loop.
        if (e instanceof ApiError && e.code === 'unwatched_repo' && !ctx.filterRetried) {
          ctx.filterRetried = true;
          forgetWatched();
          return ctx.reload({ quiet, force });
        }
        if (quiet && ctx.data) {
          ui.flashStale(main, e);
          return;
        }
        clear(main);
        // No freshness stamp: nothing was loaded.
        if (mod.title) main.appendChild(ui.pageHead({ ...ctx, page_refresh: false }, mod.title(ctx)));
        // A page may export notFound(ctx) → { text, action } for its 404
        // state (e.g. 'Machine not found.' + 'Back to Machines').
        main.appendChild(ui.errorBox(e, () => ctx.reload(), {
          what: mod.title ? mod.title(ctx) : undefined,
          notFound: mod.notFound ? mod.notFound(ctx) : NOT_FOUND[r.key],
        }));
      }
    },
    // Update query params on the current route without a full navigation.
    setQuery(next) {
      if (!isCurrent(nav)) return;
      const q = new URLSearchParams(parsed.query);
      for (const [k, v] of Object.entries(next)) {
        if (v === null || v === undefined || v === '') q.delete(k); else q.set(k, v);
      }
      const base = location.hash.split('?')[0] || '#/overview';
      // repos=acme/web,acme/api reads better than escaped; '/' and ',' are fine in a query.
      const qs = q.toString().replace(/%2F/gi, '/').replace(/%2C/gi, ',');
      location.hash = qs ? `${base}?${qs}` : base;
    },
  };
  current = { key: r.key, page: mod, ctx };
  if (mod.title) document.title = `${mod.title(ctx)} · Agent Smith`;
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
