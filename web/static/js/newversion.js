// A new server build under an open tab (SPEC §7 "New version"). The page loads
// its scripts once, so after a deploy a tab would run the old ones for days.
//
// The build that served this page is stamped into index.html by the server.
// The build that runs now is the version in GET /api/ui/me. When they differ
// the tab reloads itself if nobody is using it, and otherwise shows a bar.
// Without a stamp (an older server, a plain file server) nothing is checked.
import { h } from './dom.js';
import { api } from './api.js';
import * as kit from './kit/index.js';

export const CHECK_MS = 90_000;
export const IDLE_MS = 120_000;

const TRIED_KEY = 'agentsmith.reloaded';
const TRIED_MAX = 20;

// loadedBuild is the build that served this page, '' when it does not say.
export function loadedBuild() {
  return document.querySelector('meta[name="agentsmith-build"]')?.getAttribute('content') || '';
}

// buildLabel shortens `git describe` output to its commit: v0.4.0-12-g5563f2e
// is 5563f2e. A tag, a bare commit and a dev build stay as they are.
export function buildLabel(version) {
  const m = /-g([0-9a-f]{7,40})(-dirty)?$/.exec(version);
  return m ? m[1] + (m[2] || '') : version;
}

// The bar goes in the main column, above the page, and stays there through
// every route. Its status line is there, empty, from the start: a screen reader announces text
// that is put into a live region, and not again while it stays the same.
function makeBar() {
  const said = h('span', { role: 'status' });
  const bar = h('div', { class: 'newver', 'data-scope': 'new-version' }, said);
  let button = null;
  const show = on => {
    if (on === !!button) return;
    bar.classList.toggle('banner', on);
    if (!on) {
      said.textContent = '';
      button.remove();
      button = null;
      return;
    }
    said.textContent = 'New version: reload';
    button = kit.action({ label: 'Reload', icon: 'refresh-cw', primary: true, small: true, onClick: () => location.reload() });
    bar.appendChild(button);
  };
  return { bar, show };
}

// firstTry notes that this tab reloads itself for a build, and says whether it
// may: once per build. If the build still differs after that (two servers
// behind one address, a proxy that keeps index.html), the bar shows instead.
// Without storage to remember it in, never.
function firstTry(build) {
  try {
    const tried = JSON.parse(sessionStorage.getItem(TRIED_KEY) || '[]');
    if (tried.includes(build)) return false;
    sessionStorage.setItem(TRIED_KEY, JSON.stringify([...tried, build].slice(-TRIED_MAX)));
    return true;
  } catch {
    return false;
  }
}

const FIELD = /^(INPUT|SELECT|TEXTAREA)$/;
const NOT_TEXT = /^(checkbox|radio|button|submit|reset|range|file)$/;
const isField = el => !!el && FIELD.test(el.tagName);
const valueOf = el => (/^(checkbox|radio)$/.test(el.type) ? el.checked : el.value);

// trackEdits returns a function that says whether a field on the page holds
// input that was not there when it got the focus. A field that leaves the page
// (saved, cancelled, another page) no longer counts.
function trackEdits() {
  const before = new WeakMap();
  const edited = new Set();
  document.addEventListener('focusin', e => {
    if (isField(e.target) && !before.has(e.target)) before.set(e.target, valueOf(e.target));
  }, true);
  const note = e => { if (isField(e.target)) edited.add(e.target); };
  document.addEventListener('input', note, true);
  document.addEventListener('change', note, true);
  return () => {
    for (const el of edited) if (!el.isConnected) edited.delete(el);
    return [...edited].some(el => valueOf(el) !== before.get(el));
  };
}

// trackInput returns a function that says how long nobody has used the page.
// Not the scroll event: a refresh that puts the page back where it was can fire
// it. A pointermove counts only when the pointer moved, not the page under it.
function trackInput() {
  let last = Date.now(), at = '';
  const used = () => { last = Date.now(); };
  for (const type of ['pointerdown', 'keydown', 'wheel', 'touchmove']) {
    document.addEventListener(type, used, { capture: true, passive: true });
  }
  document.addEventListener('pointermove', e => {
    const now = `${e.screenX},${e.screenY}`;
    if (now !== at) { at = now; used(); }
  }, { capture: true, passive: true });
  return () => Date.now() - last;
}

// watchBuild starts the checks. paused says that the page holds its refresh
// back for something the user has open. Returns
//   bar         the bar's element, empty until there is something to say
//   check()     one check, as the timer runs it
//   pageLeft()  for the router, on a page change and before it draws the next
//               page: true when the tab reloads instead, onto that page
export function watchBuild({ paused = () => false } = {}) {
  const { bar, show } = makeBar();
  const off = { bar, check: async () => {}, pageLeft: () => false };
  if (api.mode) { // ?mock=newversion shows the bar; the mock has no other build
    show(api.mode === 'newversion');
    return off;
  }
  const loaded = loadedBuild();
  if (!loaded) return off;

  const edits = trackEdits(), idleFor = trackInput();
  const unsaved = () => !!document.querySelector('dialog[open]') || edits();
  const busy = () => {
    const el = document.activeElement;
    return (isField(el) && !NOT_TEXT.test(el.type)) || paused() || unsaved();
  };

  let asking = false, newer = '', reloading = -Infinity;
  // reload says whether the tab reloads itself for the build it knows of.
  const reload = build => {
    if (!firstTry(build)) return false;
    reloading = Date.now();
    location.reload();
    return true;
  };
  const check = async () => {
    // A reload takes a moment, and nothing else happens in it. Should it not
    // come through, a later check shows the bar.
    if (asking || Date.now() - reloading < CHECK_MS || location.hash.startsWith('#/login')) return;
    asking = true;
    let build = '';
    // No answer says nothing about the build: the next check asks again.
    try { build = await api.build(); } catch { /* restarting, offline, signed out */ }
    asking = false;
    if (!build) return;
    newer = build !== loaded ? build : '';
    // Right after an answer, so not into a server that is down.
    if (newer && !busy() && (document.hidden || idleFor() >= IDLE_MS) && reload(newer)) return;
    show(!!newer);
  };
  setInterval(check, CHECK_MS);
  document.addEventListener('visibilitychange', () => {
    // Back on the tab: is there a new build? Leaving it with the bar up: now
    // is the time to reload.
    if (!document.hidden || newer) check();
  });
  // Page files load on the first visit to their page: from here on that would
  // be a new file beside this tab's old shared code. The old page is still
  // there, so what was typed on it still counts.
  const pageLeft = () => !!newer && !unsaved() && reload(newer);
  return { bar, check, pageLeft };
}
