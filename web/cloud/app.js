import {
  h, div, icon, button, select, link, tag, alert, notify,
  api, problem, closeDialog, now,
} from './ui.js';
import { accountPage, authMode, authUnavailable, login, planPanel, reauth, teamPage } from './account.js';
import { devicePage, devicesPage, overview } from './fleet.js';
import { githubError, githubPage, jobsPage } from './github.js';
import { setupPage } from './setup.js';

const app = document.getElementById('app');
const pages = new Map([
  ['overview', ['Overview', 'layout-dashboard']],
  ['devices', ['Devices', 'server']],
  ['jobs', ['Jobs', 'list-checks']],
  ['github', ['GitHub', 'folder-git-2']],
  ['workspaces', ['Workspaces', 'settings']],
  ['account', ['Account', 'log-in']],
]);
const titles = new Map([['device', 'Device details'], ['setup', 'Add device']]);
const livePages = new Set(['overview', 'devices', 'device', 'jobs']);
const name = 'AgentSmith Cloud';
let current;
let refreshTimer;
let expiryTimer;

// Persist only the appearance preference and a single same-tab return route.
// No form inputs, codes, response bodies or workspace data go into storage.
function returnRoute() {
  try {
    const route = sessionStorage.getItem('cloud.return');
    sessionStorage.removeItem('cloud.return');
    return route?.startsWith('#/') ? route : '';
  } catch {
    return '';
  }
}

function remember() {
  try { sessionStorage.setItem('cloud.return', location.hash); } catch { /* storage blocked */ }
}

function themeSwitch() {
  const group = div('themes');
  group.setAttribute('role', 'group');
  group.setAttribute('aria-label', 'Appearance');
  for (const [value, glyph] of [['Light', 'sun'], ['Dark', 'moon'], ['System', 'monitor']]) {
    const mode = value.toLowerCase();
    group.append(h('button', { title: value, 'aria-label': value,
      'aria-pressed': String((document.documentElement.dataset.theme || 'system') === mode),
      onclick() {
        document.documentElement.dataset.theme = mode;
        try { localStorage.setItem('cloud.theme', mode); } catch { /* optional */ }
        group.replaceChildren(...themeSwitch().childNodes);
        group.querySelector('[aria-pressed=true]').focus();
      },
    }, icon(glyph)));
  }
  return group;
}

function brand() {
  return div('brand', h('img', { src: '/brand/favicon.svg', width: 26, height: 26, alt: '' }),
    h('strong', {}, 'AgentSmith'), tag('Cloud'));
}

function reset() {
  clearTimeout(refreshTimer);
  clearTimeout(expiryTimer);
  current?.controller.abort();
  current = null;
  closeDialog();
  notify('');
  app.inert = false;
}

function beginPage() {
  reset();
  app.replaceChildren(h('p', { class: 'center', role: 'status' }, 'Opening dashboard…'));
  const ctx = { controller: new AbortController(), active: () => current === ctx };
  current = ctx;
  return ctx;
}

async function logout(message) {
  const ctx = beginPage();
  returnRoute();
  history.replaceState(null, '', '/');
  document.title = name;
  const mode = await authMode(ctx.controller.signal);
  if (!ctx.active()) return;
  app.replaceChildren(mode ?
    login(brand(), mode, message, () => openPage('Recovered. Check your sign-in methods.', '#/account')) :
    authUnavailable(brand(), () => openPage(null, null, message)));
  app.querySelector('h1').focus();
}

function route(workspaces) {
  const [, wid, section, id] = location.hash.split('/');
  if (wid === 'account') return { page: 'account' };
  if (!workspaces.length) return { page: 'workspaces' };
  if (!wid || wid === 'workspaces') {
    return { ws: workspaces[0], page: wid ? 'workspaces' : 'overview' };
  }
  const ws = workspaces.find(w => w.id === wid);
  if (!ws) return { page: 'workspaces', unavailable: true };
  let page = section;
  if (page === 'device' && /^[a-f0-9]{32}$/.test(id)) return { ws, page, id };
  if (!(pages.has(page) || (page === 'setup' && ws.role === 'owner'))) page = 'overview';
  return { ws, page };
}

function shell(ctx) {
  const { ws, workspaces, page, owner, href } = ctx;
  const selected = page === 'setup' || page === 'device' ? 'devices' : page;
  const title = pages.get(page)?.[0] || titles.get(page);
  document.title = title + ' · ' + name;
  const workspace = workspaces.length ? select('Workspace', workspaces.map(w => [w.id, w.name]),
    ws?.id || '', id => { location.hash = '#/' + id + '/overview'; }) : null;
  if (workspace && !ws) workspace.prepend(h('option', { value: '', selected: true, disabled: true }, 'Choose workspace'));
  const nav = h('nav', { 'aria-label': 'Dashboard' },
    [...pages].map(([key, [label, glyph]]) => {
      if (!ws && !['account', 'workspaces'].includes(key) && !workspaces.length) return null;
      const address = key === 'account' ? '#/account' : ws ? href(key) :
        key === 'workspaces' ? '#/workspaces' : '#/' + workspaces[0].id + '/' + key;
      return h('a', { href: address, 'aria-current': selected === key ? 'page' : null }, icon(glyph), label);
    }));
  const side = h('aside', {}, brand(), workspace && div('switcher', workspace, ws && tag(ws.role)),
    nav, div('foot', themeSwitch(), button('Sign out', ctx.signout, 'quiet', 'log-out')));
  const heading = h('h1', { tabindex: '-1', class: 'grow' }, title);
  ctx.updated = h('span', { class: 'updated', role: 'status' });
  ctx.refreshButton = button('Refresh', ctx.refresh, '', 'refresh-cw');
  ctx.content = div('stack');
  ctx.content.append(h('p', { role: 'status' }, 'Loading…'));
  const add = owner && ['overview', 'devices'].includes(page);
  const plan = ctx.authMode === 'agentgrid' && (add || page === 'account' || page === 'setup');
  ctx.canPair = ctx.authMode === 'direct';
  app.replaceChildren(div('shell', side, h('main', {},
    h('header', {}, heading, livePages.has(page) && ctx.updated,
      livePages.has(page) && ctx.refreshButton, add && link('Add device', href('setup'), 'button primary')),
    ctx.problem, plan && planPanel(ctx), ctx.content)));
  heading.focus({ preventScroll: true });
  window.scrollTo(0, 0);
}

async function load(ctx) {
  const get = suffix => api(ctx.path + '/' + suffix, 'GET', {}, ctx.controller.signal);
  switch (ctx.page) {
    case 'account': return () => accountPage(ctx);
    case 'setup': return () => setupPage(ctx);
    case 'workspaces': {
      const data = ctx.owner ? await get('members') : null;
      return () => teamPage(ctx, data);
    }
    case 'github': {
      const github = await get('github');
      return () => githubPage(ctx, github);
    }
    case 'devices': {
      const data = await get('devices');
      return () => devicesPage(ctx, data.devices || []);
    }
    default: {
      const [data, gh, detail] = await Promise.all([
        get('devices'), get('github').catch(error => {
          if (ctx.page === 'jobs' || error.status === 401) throw error;
          return null;
        }),
        ctx.id && get('devices/' + ctx.id),
      ]);
      const devices = data.devices || [];
      if (ctx.page === 'device') return () => devicePage(ctx, detail, devices, gh);
      if (ctx.page === 'jobs') return () => jobsPage(ctx, gh, devices);
      return () => overview(ctx, devices, gh);
    }
  }
}

function render(ctx) {
  const focus = document.activeElement;
  const readings = ctx.content.querySelector('details[open]');
  const nodes = ctx.view().flat(Infinity).filter(Boolean);
  ctx.content.replaceChildren(...nodes);
  if (readings) ctx.content.querySelector('details')?.setAttribute('open', '');
  if (focus.matches('select') && !focus.isConnected) {
    for (const select of ctx.content.querySelectorAll('select')) {
      if (select.ariaLabel === focus.ariaLabel) select.focus({ preventScroll: true });
    }
  }
}

// Workspace endpoints deliberately use 403/404 for some lost sessions.
// Check the account separately so a revoked session returns to login and
// a removed membership cannot leave a previous workspace on screen.
async function checkSession(ctx) {
  if (!ctx?.account || ctx.busy) return;
  try {
    const account = await api('account', 'GET', {}, ctx.controller.signal);
    if (!ctx.active()) return;
    if (account.id !== ctx.account.id) return openPage('Your account changed.');
    if (JSON.stringify(account.providers) !== JSON.stringify(ctx.account.providers) ||
        (ctx.page === 'account' && ctx.account.fresh !== account.fresh)) return openPage();
    ctx.account.fresh = account.fresh;
    if (ctx.ws) {
      const list = await api('workspaces', 'GET', {}, ctx.controller.signal);
      const ws = list.workspaces?.find(item => item.id === ctx.ws.id);
      if (ctx.active() && ws?.role !== ctx.ws.role) openPage('Workspace access changed.', '#/workspaces');
    }
  } catch (error) {
    if (ctx.active() && error.status === 401) logout('Your session ended. Sign in again.');
  }
}

async function refresh(ctx, automatic = false) {
  if (!ctx.active() || ctx.loading || ctx.busy) return;
  const live = livePages.has(ctx.page);
  clearTimeout(refreshTimer);
  ctx.loading = true;
  if (ctx.view && live) ctx.readPlan?.();
  ctx.refreshButton.disabled = true;
  ctx.updated.textContent = 'Loading…';
  try {
    const view = await load(ctx);
    if (!ctx.active() || ctx.busy) return;
    ctx.view = view;
    ctx.problem.replaceChildren();
    render(ctx);
    ctx.updated.textContent = 'Updated ' + new Date().toLocaleTimeString();
  } catch (error) {
    if (!ctx.active() || ctx.busy) return;
    if (error.status === 401) return logout('Your session ended. Sign in again.');
    if (!automatic || [403, 404].includes(error.status)) ctx.content.replaceChildren();
    if ([403, 404].includes(error.status)) checkSession(ctx);
    ctx.updated.textContent = 'Update failed';
    problem(ctx.problem, error, ctx.refresh);
  } finally {
    ctx.loading = false;
    ctx.refreshButton.disabled = false;
    if (ctx.active() && live) schedule(ctx);
  }
}

// GitHub reads can revalidate permissions upstream. Do not poll in background
// tabs or replace a focused link, a dialog or an in-progress filter change.
function schedule(ctx) {
  refreshTimer = setTimeout(() => {
    if (!ctx.active()) return;
    if (document.hidden || ctx.busy || document.querySelector('dialog[open]') ||
        ctx.content.contains(document.activeElement) || !getSelection().isCollapsed) {
      schedule(ctx);
    } else {
      refresh(ctx, true);
    }
  }, 60000);
}

async function mutate(ctx, method, path, body, done) {
  if (ctx.busy || !ctx.active()) return;
  const dialog = document.querySelector('dialog[open]');
  const scope = dialog || app;
  const where = dialog?.querySelector('.problem') || ctx.problem;
  where.replaceChildren();
  ctx.busy = true;
  scope.inert = true;
  scope.setAttribute('aria-busy', 'true');
  const preventClose = e => e.preventDefault();
  dialog?.addEventListener('cancel', preventClose);
  try {
    const result = await api(path, method, body, ctx.controller.signal);
    if (!ctx.active()) return;
    if (typeof done === 'function') done(result);
    else openPage(done);
  } catch (error) {
    if (!ctx.active()) return;
    if (ctx.authMode && (error.code === 'reauth_required' || error.code === 'fresh_required')) {
      ctx.account.fresh = false;
      if (ctx.page === 'account') ctx.redraw();
      return reauth(ctx);
    }
    if (error.status === 401) return logout('Your session ended. Sign in again.');
    if (ctx.readPlan && error.status === 409 && error.code === 'device_limit' && path.includes('/pair/')) {
      closeDialog();
      ctx.limitWarning = alert('Pairing stopped at the device limit. Check your plan and start a new pairing after you have space.');
      ctx.problem.replaceChildren(ctx.limitWarning);
      ctx.problem.scrollIntoView({ block: 'nearest' });
      ctx.readPlan();
      return;
    }
    if (path.includes('/pair/') && [404, 410].includes(error.status)) {
      where.replaceChildren(alert('This code is invalid, expired or already used. Start pairing again.'));
    } else if (path === 'invites/accept' && error.status === 404) {
      where.replaceChildren(alert('This invitation is invalid, expired or already used. Ask the owner for a new one.'));
    } else if (path.includes('/github') && error.code && error.code !== 'selection_changed') {
      where.replaceChildren(alert(githubError(error.code)));
    } else {
      problem(where, error);
    }
    where.scrollIntoView({ block: 'nearest' });
  } finally {
    ctx.busy = false;
    scope.inert = false;
    scope.removeAttribute('aria-busy');
    dialog?.removeEventListener('cancel', preventClose);
  }
}

async function openPage(message, hash, callback) {
  const ctx = beginPage();
  if (hash) history.replaceState(null, '', '/' + hash);
  try {
    const read = path => api(path, 'GET', {}, ctx.controller.signal);
    const account = await read('account');
    if (!ctx.active()) return;
    ctx.problem = div('problem');
    ctx.mutate = (...args) => mutate(ctx, ...args);
    ctx.signout = () => ctx.mutate('POST', 'logout', {}, () => logout(
      ctx.authMode === 'agentgrid' ? 'Signed out of Cloud. Your AgentGrid session is unchanged.' : null));
    ctx.authMode = await authMode(ctx.controller.signal, account);
    if (!ctx.active()) return;
    if (!ctx.authMode) {
      document.title = name;
      app.replaceChildren(authUnavailable(brand(), () => openPage(), ctx.signout, ctx.problem));
      app.querySelector('h1').focus();
      return;
    }
    const workspaces = (await read('workspaces')).workspaces || [];
    if (!ctx.active()) return;
    Object.assign(ctx, route(workspaces), { account, workspaces });
    ctx.owner = ctx.ws?.role === 'owner';
    ctx.path = ctx.ws && 'workspaces/' + ctx.ws.id;
    ctx.href = page => '#/' + ctx.ws.id + '/' + page;
    ctx.filters = { kind: 'all', repo: '', range: '86400' };
    ctx.reload = openPage;
    ctx.remember = remember;
    ctx.logout = logout;
    ctx.fresh = fn => account.fresh === true ? fn() : reauth(ctx);
    ctx.refresh = () => refresh(ctx);
    ctx.redraw = () => render(ctx);
    if (ctx.ws) history.replaceState(null, '', '/' + ctx.href(ctx.id ? 'device/' + ctx.id : ctx.page));
    shell(ctx);
    if (message) notify(message);
    if (ctx.unavailable) ctx.content.before(alert('That workspace is no longer available. Choose another workspace.'));
    if (callback) ctx.content.before(alert(callback));
    const expires = account.sessions?.find(s => s.current)?.expires_at;
    if (expires > now()) {
      expiryTimer = setTimeout(() => openPage(), Math.min(2147483647, (expires - now() + 1) * 1000));
    }
    await refresh(ctx);
  } catch (error) {
    if (!ctx.active()) return;
    if (error.status === 401) return logout(callback);
    problem(app, error, () => openPage());
  }
}

function start() {
  try {
    const theme = localStorage.getItem('cloud.theme');
    if (theme === 'light' || theme === 'dark') document.documentElement.dataset.theme = theme;
  } catch { /* follow the system */ }
  const params = new URLSearchParams(location.search);
  const github = params.get('github');
  const route = returnRoute();
  const auth = params.get('auth');
  let error;
  if (github && github !== 'connected') error = githubError(github);
  if (params.has('error') || auth) {
    error = new Map([
      ['invalid', 'This sign-in request expired or was already used. Start again.'],
      ['cancelled', 'Sign-in cancelled. You can try again when ready.'],
      ['failed', 'The provider could not verify your sign-in. Try again later.'],
      ['conflict', 'That identity can’t be used here. Try again with the account you used to sign in.'],
      ['reauth', 'Verification expired. Verify your identity and try again.'],
    ]).get(auth) || 'Sign-in could not be completed. Start again with your provider.';
  }
  const hash = location.hash || route;
  history.replaceState(null, '', '/' + hash);
  openPage(github === 'connected' ? 'GitHub connected.' : null, hash, error);
}

window.addEventListener('hashchange', () => openPage());
document.addEventListener('visibilitychange', () => {
  if (!document.hidden) checkSession(current);
});
window.addEventListener('pageshow', event => { if (event.persisted) openPage(); });
window.addEventListener('pagehide', () => { reset(); app.replaceChildren(); });
start();
