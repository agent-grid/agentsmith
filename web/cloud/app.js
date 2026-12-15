import {
  h, div, icon, button, select, link, tag, alert, notify,
  api, problem, closeDialog, now, sessionEnded, count, uncertain, rememberFocus,
} from './ui.js';
import { accountPage, authMode, authUnavailable, login, planPanel, reauth, teamPage, validInventory } from './account.js';
import { devicePage, devicesPage, overview } from './fleet.js';
import { connect, githubAccess, githubError, githubPage, jobsPage } from './github.js';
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
const accountChanged = 'Your account changed.';
const scopeChanged = () => openPage(null, '#/account',
  'Workspace list changed. Review the current list before deleting your account.');
const selectionChanged = () => openPage(null, null,
  'Repository selection changed. Review the current selection before making changes.');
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
    group.append(h('button', { type: 'button', title: value, 'aria-label': value,
      'aria-pressed': String((document.documentElement.dataset.theme || 'system') === mode),
      onclick() {
        document.documentElement.dataset.theme = mode;
        try { localStorage.setItem('cloud.theme', mode); } catch { /* optional */ }
        for (const child of group.children) child.setAttribute('aria-pressed', String(child === this));
        this.focus();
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
  const ctx = { controller: new AbortController(), active: () => current === ctx, check: 0, read: 0 };
  current = ctx;
  return ctx;
}

async function logout(message, resumeAccount = false) {
  const ctx = beginPage();
  returnRoute();
  // A signed-out Account deep link can survive login. The new session must
  // resolve the workspace and role again. Never resume on denial or sign-out.
  const pending = resumeAccount && /^#\/[a-f0-9]{32}\/account$/.test(location.hash) ? location.hash : null;
  if (pending) remember();
  history.replaceState(null, '', '/');
  document.title = name;
  const mode = await authMode(ctx.controller.signal);
  if (!ctx.active()) return;
  ctx.signedOut = true;
  ctx.pending = pending;
  app.replaceChildren(mode ?
    login(brand(), mode, message, unknown => openPage(unknown ? null : 'Recovered. Check your sign-in methods.',
      returnRoute() || '#/account', unknown && 'Cloud could not confirm recovery. Check your sign-in methods and sessions.')) :
    authUnavailable(brand(), () => openPage(null, pending, message)));
  app.querySelector('h1').focus();
}

function route(workspaces) {
  const [, wid, section, id] = location.hash.split('/');
  if (wid === 'account') return { ws: workspaces[0], page: 'account' };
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
      const address = ws ? href(key) : key === 'account' || key === 'workspaces' ?
        '#/' + key : '#/' + workspaces[0].id + '/' + key;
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
  const plan = add || page === 'account' || page === 'setup';
  app.replaceChildren(div('shell', side, h('main', {},
    h('header', {}, heading, livePages.has(page) && ctx.updated,
      livePages.has(page) && ctx.refreshButton, add && link('Add device', href('setup'), 'button primary')),
    ctx.problem, plan && planPanel(ctx), ctx.content)));
  heading.focus({ preventScroll: true });
  window.scrollTo(0, 0);
}

function transient(error) {
  return error.status == null || error.status === 429 || error.status >= 500;
}

function clearView(ctx) {
  closeDialog();
  const focus = document.activeElement;
  if (ctx.content.contains(focus) && focus.matches('select')) ctx.filterFocus = focus.getAttribute('aria-label');
  ctx.content.replaceChildren();
  ctx.view = null;
  ctx.filters.repo = '';
  ctx.githubRows = null;
  ctx.checkSelection = null;
}

// A successful GitHub read can narrow access while other requests are
// pending or failing. Discard the old render closure as well as the DOM.
function observeAccess(ctx, gh, read) {
  if (!ctx.active() || ctx.read !== read) return;
  const rows = new Set();
  if (gh?.connected === true) {
    for (const repo of gh.repos || []) if (repo.enabled) rows.add(repo.name.toLowerCase());
    for (const job of gh.jobs || []) rows.add(job.repo + ':' + job.id);
  }
  if (ctx.githubRows && [...ctx.githubRows].some(key => !rows.has(key))) {
    const selected = ctx.filters.repo;
    clearView(ctx);
    if (gh.jobs?.some(job => job.repo === selected)) ctx.filters.repo = selected;
  }
  return rows;
}

async function load(ctx, read) {
  const get = suffix => api(ctx.path + '/' + suffix, 'GET', {}, ctx.controller.signal, ctx.account.id);
  switch (ctx.page) {
    case 'account': return () => accountPage(ctx);
    case 'setup': return () => setupPage(ctx);
    case 'workspaces': {
      const data = ctx.owner ? await get('members') : null;
      return () => teamPage(ctx, data);
    }
    case 'github': {
      const github = githubAccess(await get('github'));
      return () => githubPage(ctx, github);
    }
    case 'devices': {
      const data = await get('devices');
      return () => devicesPage(ctx, data.devices || []);
    }
    default: {
      // Wait for sibling reads before retaining a stale snapshot. A fast
      // outage must not swallow a slower denial or account change.
      let failure;
      const required = path => get(path).catch(error => {
        if (!transient(error)) throw error;
        failure ||= error;
      });
      let githubRows;
      const github = get('github').then(githubAccess).then(gh => {
        githubRows = observeAccess(ctx, gh, read);
        return gh;
      }).catch(error => {
        if (!transient(error)) throw error;
        if (ctx.page === 'jobs') failure ||= error;
        return null;
      });
      const [data, gh, detail] = await Promise.all([
        required('devices'),
        github,
        ctx.id && required('devices/' + ctx.id),
      ]);
      if (failure) throw failure;
      const devices = data.devices || [];
      return () => {
        ctx.githubRows = githubRows;
        if (ctx.page === 'device') {
          const runners = detail.device.runners?.filter(r => githubRows?.has(r.repo.toLowerCase()));
          const device = { ...detail.device, runners };
          return devicePage(ctx, { ...detail, device }, devices, gh);
        }
        if (ctx.page === 'jobs') return jobsPage(ctx, gh, devices);
        return overview(ctx, devices, gh);
      };
    }
  }
}

function render(ctx) {
  const focus = document.activeElement;
  const open = new Set([...ctx.content.querySelectorAll('details[open][data-disclosure]')]
    .map(item => item.dataset.disclosure));
  const nodes = ctx.view().flat(Infinity).filter(Boolean);
  ctx.content.replaceChildren(...nodes);
  for (const item of ctx.content.querySelectorAll('details[data-disclosure]')) {
    item.open = open.has(item.dataset.disclosure);
  }
  const label = focus === document.body ? ctx.filterFocus :
    focus?.matches('select') && !focus.isConnected && focus.getAttribute('aria-label');
  ctx.filterFocus = null;
  if (label) {
    for (const select of ctx.content.querySelectorAll('select')) {
      if (select.getAttribute('aria-label') === label) {
        select.focus({ preventScroll: true });
        break;
      }
    }
  }
}

function scheduleExpiry(account) {
  clearTimeout(expiryTimer);
  const expires = account.sessions?.find(s => s.current)?.expires_at;
  if (expires > now()) {
    expiryTimer = setTimeout(() => openPage(), Math.min(2147483647, (expires - now() + 1) * 1000));
  }
}

function sessionFailure(error) {
  if (error.status === 403 && error.code === 'account_changed') openPage(accountChanged);
  else if (sessionEnded(error)) logout('Your session ended. Sign in again.');
  else return false;
  return true;
}

// Workspace endpoints deliberately use 403/404 for some lost sessions.
// Check the account separately so a revoked session returns to login and
// a removed membership cannot leave a previous workspace on screen.
async function checkSession(ctx, afterDenial = false) {
  if (!ctx) return;
  if (ctx.busy && !afterDenial) {
    ctx.checkOnReturn = true;
    return;
  }
  const check = ++ctx.check;
  const current = () => ctx.active() && check === ctx.check;
  if (ctx.signedOut) {
    try {
      await api('account', 'GET', {}, ctx.controller.signal);
      if (current()) openPage(null, returnRoute() || ctx.pending);
    } catch { /* Keep the login view and any recovery input until signed in. */ }
    return;
  }
  if (!ctx.account || !ctx.workspaces) return;
  ctx.checking = true;
  try {
    const read = path => api(path, 'GET', {}, ctx.controller.signal, ctx.account.id);
    const account = await read('account');
    if (!current()) return;
    if (account.id !== ctx.account.id) return openPage(accountChanged);
    const session = a => a.sessions?.find(s => s.current)?.id;
    if (session(account) !== session(ctx.account)) return openPage(null, null, ctx.page === 'setup' ?
      'Your Cloud session changed. Enter the pairing code again to check or withdraw an approval. Check Devices if pairing finished.' :
      'Your Cloud session changed. Review the current page.');
    if (JSON.stringify(account.providers) !== JSON.stringify(ctx.account.providers)) return openPage();
    // Keep the plan panel and its in-flight return check alive. Only the
    // account content needs redrawing. Still check workspace revocation.
    const changed = ctx.account.fresh !== account.fresh ||
      JSON.stringify(ctx.account.sessions) !== JSON.stringify(account.sessions);
    ctx.account = account;
    if (changed) {
      scheduleExpiry(account);
      if (ctx.page === 'account' && ctx.view) ctx.redraw();
    }
    if (ctx.ws || ctx.page === 'account') {
      const list = await read('workspaces');
      if (!current()) return;
      if (!validInventory(list.workspaces)) return openPage();
      if (ctx.page === 'account' && list.deletion_version !== ctx.deletionVersion) {
        return scopeChanged();
      }
      if (!ctx.ws) return;
      const ws = list.workspaces?.find(item => item.id === ctx.ws.id);
      if (ws?.role !== ctx.ws.role) return openPage('Workspace access changed.', '#/workspaces');
      if (afterDenial) return;
      if (ctx.page === 'github' && ctx.view) {
        const gh = githubAccess(await read(ctx.path + '/github'));
        if (current()) ctx.checkSelection(gh);
      } else if (livePages.has(ctx.page) || ctx.page === 'github') {
        refresh(ctx, false, true);
      }
    }
  } catch (error) {
    if (!current()) return;
    if (sessionFailure(error)) return;
    if (afterDenial || [403, 404].includes(error.status)) return openPage('Check your workspace access.', '#/workspaces');
    if (ctx.page === 'account') closeDialog();
    if (ctx.page === 'github') clearView(ctx);
    ctx.problem.replaceChildren(alert('Could not verify current access.', button('Retry', () => openPage())));
  } finally {
    if (current()) ctx.checking = false;
  }
}

async function refresh(ctx, automatic = false, foreground = false) {
  if (!ctx.active() || (ctx.loading && !foreground) || ctx.busy) return;
  const read = ++ctx.read;
  const live = livePages.has(ctx.page);
  clearTimeout(refreshTimer);
  ctx.loading = true;
  if (ctx.view && live) ctx.readPlan?.();
  const restore = rememberFocus(ctx.refreshButton);
  ctx.refreshButton.disabled = true;
  ctx.updated.setAttribute('aria-live', automatic ? 'off' : 'polite');
  const previous = ctx.updated.textContent;
  if (!automatic && ctx.view) ctx.updated.textContent = 'Loading…';
  try {
    const view = await load(ctx, read);
    if (!ctx.active() || read !== ctx.read) return;
    if (ctx.busy || (ctx.view && (automatic || foreground) && paused(ctx))) {
      ctx.updated.textContent = previous;
      return;
    }
    ctx.view = view;
    ctx.asOf = now();
    ctx.stamp = new Date(ctx.asOf * 1000).toLocaleString();
    ctx.problem.replaceChildren();
    render(ctx);
    ctx.updated.textContent = 'Updated ' + ctx.stamp;
  } catch (error) {
    if (!ctx.active() || read !== ctx.read) return;
    if (sessionFailure(error)) return;
    if (ctx.busy && transient(error)) {
      ctx.updated.textContent = previous;
      return;
    }
    if (!live || !transient(error)) clearView(ctx);
    if ([403, 404].includes(error.status)) checkSession(ctx, true);
    ctx.updated.textContent = ctx.view ? 'Update failed · Showing data as of ' + ctx.stamp : 'Update failed';
    problem(ctx.problem, error, ctx.refresh, !automatic);
  } finally {
    if (ctx.active() && read === ctx.read) {
      ctx.loading = false;
      ctx.refreshButton.disabled = false;
      restore();
      if (live) schedule(ctx);
    }
  }
}

// GitHub reads can revalidate permissions upstream. Do not poll in background
// tabs or replace a focused link or dialog. render restores a focused filter.
function paused(ctx) {
  const focus = document.activeElement;
  return document.hidden || ctx.busy || document.querySelector('dialog[open]') ||
    (ctx.content.contains(focus) && !focus.matches('select')) || !getSelection().isCollapsed;
}

function schedule(ctx) {
  refreshTimer = setTimeout(() => {
    if (!ctx.active()) return;
    if (paused(ctx)) {
      schedule(ctx);
    } else {
      refresh(ctx, true);
    }
  }, 60000);
}

function workspaceRateMessage(seconds) {
  const delay = !seconds ? '' : seconds % 3600 === 0 ? count(seconds / 3600, 'hour') :
    seconds >= 60 ? count(Math.ceil(seconds / 60), 'minute') : count(seconds, 'second');
  return 'Workspace creation is limited to 5 per minute and 30 per day for your account. ' +
    (delay ? 'Try again in ' + delay + '.' : 'Try again later.');
}

// Leave the old page (including every captured version, form and submit
// handler) before offering a new decision. Retry only the authoritative reads.
function reconcile(ctx, path) {
  const detail = path === 'account' ? 'Account deletion may have completed. Check your account before taking further action.' :
    path === 'recovery/codes' ? 'Previous codes may no longer work. Generate a new set and save it securely.' :
      path.endsWith('/invites') ? 'Check outstanding invitations. Revoke any unused invitation before creating another.' :
        'Review the current state before making another change.';
  const route = path.startsWith(ctx.path + '/devices/') ? ctx.href('devices') : null;
  return openPage(null, route, 'Cloud could not confirm the result. ' + detail);
}

async function mutate(ctx, method, path, body, done) {
  if (ctx.busy || !ctx.active()) return;
  const dialog = document.querySelector('dialog[open]');
  const scope = dialog || app;
  const restore = rememberFocus(scope);
  const where = dialog?.querySelector('.problem') || ctx.problem;
  where.replaceChildren();
  if (ctx.checking) {
    const notice = alert('Checking your Cloud session. Review the result before trying again.');
    where.append(notice);
    notice.scrollIntoView({ block: 'nearest' });
    return;
  }
  ctx.busy = true;
  scope.inert = true;
  scope.setAttribute('aria-busy', 'true');
  const preventClose = e => e.preventDefault();
  dialog?.addEventListener('cancel', preventClose);
  function release() {
    if (!scope.hasAttribute('aria-busy')) return;
    scope.inert = false;
    scope.removeAttribute('aria-busy');
    dialog?.removeEventListener('cancel', preventClose);
    restore();
  }
  try {
    const result = await api(path, method, body, ctx.controller.signal, ctx.account.id);
    if (!ctx.active()) return;
    // Return focus before opening a dialog so Escape has a native target.
    release();
    if (typeof done === 'function') done(result);
    else openPage(done);
  } catch (error) {
    if (!ctx.active()) return;
    if (error.status === 409 && error.code === 'deletion_scope_changed') return scopeChanged();
    if (error.status === 409 && error.code === 'selection_changed') return selectionChanged();
    if (error.status === 500 && error.code === 'cleanup_pending' && method === 'DELETE') {
      if (path === 'account') return logout('Cloud account deleted. Storage cleanup is pending.' +
        (ctx.authMode === 'agentgrid' ? ' Your AgentGrid account is unchanged.' : ''));
      if (ctx.owner && path === ctx.path) return openPage('Workspace deleted. Storage cleanup is pending.', '#/workspaces');
    }
    if (sessionFailure(error)) return;
    if (method !== 'GET' && uncertain(error) && !path.includes('/pair/')) {
      if (path !== 'logout') return reconcile(ctx, path);
      await checkSession(ctx, true);
      if (!ctx.active()) return;
      return problem(where, error);
    }
    if (ctx.page === 'github' && path.startsWith(ctx.path + '/github') &&
        (method === 'GET' || [403, 404].includes(error.status))) {
      clearView(ctx);
      // The provider and Cloud can both report reauth_required. Only a
      // fresh account read can tell us which proof needs renewing.
      await checkSession(ctx, true);
      if (!ctx.active()) return;
      const provider = error.code === 'reauth_required' && ctx.account.fresh === true;
      if (error.code === 'approval_pending') {
        ctx.problem.replaceChildren(alert(githubError(error.code), button('Connect GitHub', () => connect(ctx))));
      } else if (provider || error.code === 'permission_denied') {
        ctx.problem.replaceChildren(alert(githubError(error.code),
          button('Reconnect GitHub', () => connect(ctx)), button('Retry', ctx.refresh)));
      } else {
        problem(ctx.problem, error, ctx.refresh);
        if (['reauth_required', 'fresh_required'].includes(error.code)) reauth(ctx);
      }
      return;
    }
    if (ctx.authMode && (error.code === 'reauth_required' || error.code === 'fresh_required')) {
      ctx.account.fresh = false;
      if (ctx.page === 'account') ctx.redraw();
      return reauth(ctx);
    }
    if (error.status === 403 || error.status === 404) {
      // Object-level denials can also mean the workspace or session disappeared.
      await checkSession(ctx, true);
      if (!ctx.active()) return;
    }
    if (error.status === 409 && error.code === 'device_limit' && path.includes('/pair/')) {
      closeDialog();
      ctx.limitWarning = alert('Pairing stopped at the device limit. Check your plan and start a new pairing after you have space.');
      ctx.problem.replaceChildren(ctx.limitWarning);
      ctx.problem.scrollIntoView({ block: 'nearest' });
      ctx.readPlan?.();
      return;
    }
    if (path.endsWith('/pair/approve') || path.endsWith('/pair/deny')) return error;
    if (path === 'workspaces' && error.status === 429) {
      where.replaceChildren(alert(workspaceRateMessage(error.retryAfter)));
    } else if (dialog && path === 'workspaces' && error.code === 'invalid_name') {
      dialog.querySelector('input').value = '';
      where.replaceChildren(alert(error.message));
    } else if (path.includes('/pair/') && [404, 410].includes(error.status)) {
      where.replaceChildren(alert('This code is invalid, expired or already used. Start pairing again.'));
    } else if (path === 'invites/accept' && error.status === 404) {
      where.replaceChildren(alert('This invitation is invalid, expired or already used. Ask the owner for a new one.'));
    } else if (path.includes('/github') && error.code && !['selection_changed', 'internal', 'forbidden', 'invalid_request'].includes(error.code)) {
      where.replaceChildren(alert(githubError(error.code)));
    } else {
      problem(where, error);
    }
    where.scrollIntoView({ block: 'nearest' });
  } finally {
    ctx.busy = false;
    release();
    if (ctx.active() && ctx.checkOnReturn) {
      ctx.checkOnReturn = false;
      checkSession(ctx);
    }
  }
}

async function openPage(message, hash, callback) {
  const ctx = beginPage();
  if (hash) history.replaceState(null, '', '/' + hash);
  try {
    const read = path => api(path, 'GET', {}, ctx.controller.signal, ctx.account?.id);
    const account = await read('account');
    if (!ctx.active()) return;
    ctx.account = account;
    ctx.problem = div('problem');
    ctx.sessionFailure = sessionFailure;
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
    const list = await read('workspaces');
    const workspaces = list.workspaces;
    if (!ctx.active()) return;
    if (!validInventory(workspaces)) {
      app.replaceChildren(alert('Could not verify the workspace list.', button('Retry', () => openPage(null, null, callback))));
      return;
    }
    Object.assign(ctx, route(workspaces), { account, workspaces });
    ctx.deletionVersion = list.deletion_version;
    ctx.selectionChanged = selectionChanged;
    ctx.owner = ctx.ws?.role === 'owner';
    ctx.path = ctx.ws && 'workspaces/' + ctx.ws.id;
    ctx.href = page => '#/' + ctx.ws.id + '/' + page;
    ctx.filters = { kind: 'all', repo: '', range: '86400' };
    ctx.reload = openPage;
    ctx.remember = remember;
    ctx.logout = logout;
    ctx.fresh = fn => ctx.account.fresh === true ? fn() : reauth(ctx);
    ctx.refresh = () => refresh(ctx);
    ctx.redraw = () => render(ctx);
    if (ctx.ws) history.replaceState(null, '', '/' + ctx.href(ctx.id ? 'device/' + ctx.id : ctx.page));
    shell(ctx);
    if (message) notify(message);
    for (const warning of [ctx.unavailable && 'That workspace is no longer available. Choose another workspace.', callback]) {
      if (!warning) continue;
      ctx.content.before(alert(warning));
    }
    scheduleExpiry(account);
    await refresh(ctx);
  } catch (error) {
    if (!ctx.active()) return;
    if (error.code === 'account_changed') {
      if (message !== accountChanged) return openPage(accountChanged);
      return problem(app, error, () => openPage());
    }
    if (sessionEnded(error)) return logout(callback, error.status === 401);
    problem(app, error, () => openPage(null, null, callback));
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
