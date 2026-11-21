// Settings → GitHub panel (SPEC.md §4.1): Connect GitHub through the device
// flow, confirm the account, pick repos, disconnect. The pasted tokens are
// the fallback under "Use a token instead". Short labels and one-line
// states; details sit behind an InfoTip.
import { h } from '../dom.js';
import { api } from '../api.js';
import { pill } from '../status.js';
import * as ui from '../ui.js';
import { withIcon, setLabel } from '../icons/lucide.js';
import * as kit from '../kit/index.js';

const DEVICE_URL = 'https://github.com/login/device';
const REVOKE_URL = 'https://github.com/settings/apps/authorizations';
const INSTALLS_URL = 'https://github.com/settings/installations';
const SLUG_RE = /^[a-z0-9][a-z0-9-]{0,99}$/;

const SOURCE_WORD = { app: 'GitHub App', poll_token: 'poll token', provision_token: 'provision token', none: 'none' };

const REPO_ERRORS = {
  no_installations: 'The app is not installed on any account you can see.',
  incomplete: 'Some repos could not be listed.',
  sso_required: 'An org needs SSO authorization for this app.',
  forbidden: 'GitHub refused the listing.',
  suspended: 'The installation is suspended.',
  rate_limited: 'GitHub rate limit reached. Retry later.',
  reconnect_needed: 'Reconnect GitHub to list repos.',
  not_connected: 'Not connected.',
  unavailable: 'Could not reach GitHub.',
};

const DEVICE_ERRORS = {
  incorrect_client_credentials: 'The app client ID is wrong.',
  device_flow_disabled: 'Device flow is off for this app.',
  incorrect_device_code: 'GitHub did not recognise the code.',
  incomplete_token_response: 'GitHub sent an incomplete token.',
  identity_check_failed: 'Could not verify the GitHub account.',
  client_id_changed: 'The app changed. Connect again.',
};

// info(text, label): the kit InfoTip, shaped { btn, line } for this panel
// (line is always empty: the text lives in the tip's popover).
function info(text, label = 'More info') {
  return { btn: kit.infoTip(text, { label }), line: null };
}

function ghHref(url, text) {
  // Only fixed https://github.com/ links.
  return h('a', { href: url, target: '_blank', rel: 'noopener noreferrer' }, text);
}

function line(...kids) {
  return h('div', { class: 'row gh-line' }, ...kids);
}

function fmtLeft(ms) {
  if (ms <= 0) return 'expired';
  const s = Math.ceil(ms / 1000);
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
}

// githubPanel(ctx, store, tokenFields): tokenFields() builds the PAT inputs.
export function githubPanel(ctx, store, tokenFields) {
  const body = h('div', { class: 'gh-panel' });
  const conn = store.st.github_app || { state: 'not_configured', sources: {} };
  const timers = new Set();
  const stop = () => { for (const t of timers) clearInterval(t); timers.clear(); };
  // Stop polling once the panel leaves the page.
  const alive = () => body.isConnected;
  const every = (fn, ms) => { const t = setInterval(() => { if (!alive()) { stop(); return; } fn(); }, ms); timers.add(t); return t; };

  const reload = () => { stop(); ctx.reload({ quiet: true, force: true }); };

  const tokens = () => {
    const det = h('details', { class: 'gh-tokens' }, h('summary', null, 'Use a token instead'), tokenFields());
    if (conn.state === 'not_configured') det.open = true;
    return det;
  };

  function sourcesLine() {
    const s = conn.sources || {};
    const i = info('Polling and runner list use the app when connected. Only the provision token registers runners.', 'About sources');
    return [h('dl', { class: 'kv gh-sources' },
      h('dt', null, 'Polling'), h('dd', null, SOURCE_WORD[s.polling] || 'none'),
      h('dt', null, 'Runner list'), h('dd', null, SOURCE_WORD[s.runners] || 'none'),
      h('dt', null, 'Registration'), h('dd', null, h('span', null, SOURCE_WORD[s.registration] || 'none'), ' ', i.btn)), i.line];
  }

  function paintIdle(msgText) {
    stop();
    body.textContent = '';
    if (conn.state === 'demo_disabled') {
      body.append(line(pill('offline', 'Disabled in demo mode')));
      return;
    }
    if (conn.state === 'not_configured') {
      const off = h('button', { class: 'btn', type: 'button', disabled: true }, withIcon('plug', 'Connect GitHub'));
      const i = info(['No GitHub App client ID is set on this server yet.',
        'Set github_app_client_id and github_app_slug in server.json, or use a token below.'], 'About Connect GitHub');
      body.append(line(off, pill('offline', 'Not configured yet'), i.btn), tokens());
      return;
    }
    const connect = h('button', { class: 'btn primary', type: 'button' }, withIcon('plug', conn.state === 'reconnect_needed' ? 'Reconnect' : 'Connect GitHub'));
    const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' }, msgText || '');
    if (msgText) msg.classList.add('err');
    connect.addEventListener('click', async () => {
      connect.disabled = true;
      try {
        const start = await api.githubDeviceStart();
        paintCode(start);
      } catch (err) {
        msg.className = 'msg err';
        msg.textContent = err.status === 409 ? 'A connection is already pending. Cancel it first.' : err.message;
        connect.disabled = false;
        if (err.status === 409) offerCancel(msg);
      }
    });
    if (conn.state === 'reconnect_needed') {
      const why = conn.reason === 'client_id_changed'
        ? 'This connection was made with another app client ID.'
        : conn.reason === 'refresh_expired'
          ? 'The refresh token expired.'
          : 'GitHub rejected the refresh token: it may have been used elsewhere, or the server stopped mid-refresh. Reconnect, and revoke the grant on GitHub if you did not expect this.';
      const i = info(why, 'Why');
      body.append(line(pill('warn', 'Reconnect needed'), conn.login ? h('span', { class: 'mono' }, `@${conn.login}`) : null, i.btn), i.line,
        line(connect, disconnectButton()), msg, ...sourcesLine(), tokens());
      return;
    }
    const app = conn.app_slug ? h('span', { class: 'muted small' }, `App: ${conn.app_slug}`) : null;
    body.append(line(connect, app), msg, ...sourcesLine(), tokens());
  }

  function offerCancel(msg) {
    const cancel = h('button', { class: 'btn link small', type: 'button' }, 'Cancel pending');
    cancel.addEventListener('click', async () => {
      try { await api.githubDeviceCancel(); } catch { /* idempotent */ }
      reload();
    });
    msg.append(' ', cancel);
  }

  function paintCode(start) {
    stop();
    body.textContent = '';
    const exp = new Date(start.expires_at).getTime();
    const code = h('code', { class: 'gh-code mono', 'aria-label': 'Device code' }, start.user_code);
    const copy = h('button', { class: 'btn', type: 'button' }, withIcon('copy', 'Copy'));
    copy.addEventListener('click', async () => {
      try { await navigator.clipboard.writeText(start.user_code); setLabel(copy, 'Copied'); } catch { setLabel(copy, 'Select and copy'); }
      setTimeout(() => { setLabel(copy, 'Copy'); }, 2000);
    });
    const left = h('span', { class: 'mono' }, fmtLeft(exp - Date.now()));
    const cancel = h('button', { class: 'btn', type: 'button' }, withIcon('x', 'Cancel'));
    cancel.addEventListener('click', async () => {
      cancel.disabled = true;
      try { await api.githubDeviceCancel(); } catch { /* idempotent */ }
      reload();
    });
    const owner = start.app_owner ? `${start.app_slug} by ${start.app_owner}` : start.app_slug;
    const status = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' }, 'Waiting for GitHub…');
    body.append(
      line(h('span', { class: 'flabel' }, 'Code'), code, copy),
      line(h('span', { class: 'flabel' }, 'Enter at'), ghHref(DEVICE_URL, DEVICE_URL)),
      h('dl', { class: 'kv' },
        h('dt', null, 'App'), h('dd', null, owner || 'n/a'),
        h('dt', null, 'Expires in'), h('dd', null, left)),
      h('p', { class: 'gh-warn small' }, pill('warn', 'Enter only a code you just requested here. Never enter a code someone sends you.')),
      line(cancel), status);
    every(() => { left.textContent = fmtLeft(exp - Date.now()); }, 1000);
    const poll = async () => {
      let st;
      try { st = await api.githubDeviceStatus(); } catch (err) { status.textContent = err.message; return; }
      if (!alive()) return;
      if (st.state === 'pending') return;
      if (st.state === 'awaiting_confirmation') { paintConfirm(st); return; }
      paintEnded(st);
    };
    every(poll, Math.max(2, Math.min(start.interval_s || 5, 5)) * 1000);
  }

  function paintConfirm(st) {
    stop();
    body.textContent = '';
    const ok = h('button', { class: 'btn primary', type: 'button' }, withIcon('check', 'Confirm'));
    const no = h('button', { class: 'btn', type: 'button' }, 'Not me');
    const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
    ok.addEventListener('click', async () => {
      ok.disabled = no.disabled = true;
      try {
        await api.githubDeviceConfirm();
        reload();
      } catch (err) {
        msg.className = 'msg err';
        msg.textContent = err.message;
        ok.disabled = no.disabled = false;
      }
    });
    no.addEventListener('click', async () => {
      try { await api.githubDeviceCancel(); } catch { /* idempotent */ }
      reload();
    });
    body.append(
      line(h('span', null, 'Connect as'), h('strong', { class: 'mono' }, `@${st.login}`), h('span', { class: 'faint small mono' }, `id ${st.user_id}`)),
      line(ok, no), msg);
  }

  function paintEnded(st) {
    const text = {
      denied: 'Denied on GitHub.',
      expired: 'The code expired.',
      cancelled: 'Cancelled.',
      connected: '',
      other_session: 'Another session is connecting.',
      none: '',
      error: DEVICE_ERRORS[st.error] || `Failed (${st.error || 'error'}).`,
    }[st.state];
    if (st.state === 'connected') { reload(); return; }
    paintIdle(text || '');
  }

  function disconnectButton() {
    let armed = false, armT = null;
    const b = h('button', { class: 'btn danger', type: 'button' }, withIcon('trash-2', 'Disconnect'));
    b.addEventListener('click', async () => {
      if (!armed) {
        armed = true;
        b.classList.add('armed');
        setLabel(b, 'Click again to disconnect');
        armT = setTimeout(() => { armed = false; b.classList.remove('armed'); setLabel(b, 'Disconnect'); }, 6000);
        return;
      }
      clearTimeout(armT);
      b.disabled = true;
      try {
        await api.githubDisconnect();
        paintDisconnected();
      } catch (err) {
        armed = false;
        b.classList.remove('armed');
        setLabel(b, 'Disconnect');
        b.disabled = false;
        b.title = err.message;
      }
    });
    return b;
  }

  function paintDisconnected() {
    stop();
    body.textContent = '';
    const s = store.st;
    const next = s.github_token_set ? 'poll token' : 'nothing';
    const i = info('Local only. The grant stays on GitHub until you revoke it there.', 'About disconnect');
    const done = h('button', { class: 'btn', type: 'button' }, 'Done');
    done.addEventListener('click', reload);
    body.append(
      line(pill('offline', 'Disconnected here'), i.btn), i.line,
      line(h('span', { class: 'muted small' }, `Polling now uses: ${next}`)),
      line(ghHref(REVOKE_URL, 'Revoke on GitHub'), h('span', { class: 'faint' }, '·'), ghHref(INSTALLS_URL, 'Uninstall the app')),
      line(done));
  }

  function paintConnected() {
    stop();
    body.textContent = '';
    const when = conn.connected_at ? new Date(conn.connected_at).toLocaleDateString('en-GB') : '';
    body.append(
      line(pill('pass', 'Connected'), h('span', null, 'as'), h('strong', { class: 'mono' }, `@${conn.login}`),
        when ? h('span', { class: 'faint small' }, `since ${when}`) : null, h('span', { style: 'flex:1' }), disconnectButton()),
      ...sourcesLine(),
      repoPicker(),
      tokens());
  }

  function repoPicker() {
    const wrap = h('div', { class: 'gh-repos' });
    const head = h('div', { class: 'row' }, h('span', { class: 'flabel' }, 'Repos to watch'));
    const list = h('div', { class: 'gh-repo-list' }, ui.loading('Loading repos…'));
    const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
    const save = store.button(h('button', { class: 'btn primary', type: 'button', disabled: true }, withIcon('save', 'Save')));
    const retry = h('button', { class: 'btn small', type: 'button', 'aria-label': 'Reload the repo list' }, withIcon('refresh-cw', 'Retry'));
    head.append(h('span', { style: 'flex:1' }), retry);
    wrap.append(head, list, h('div', { class: 'row' }, save, msg));
    let boxes = [];
    let shown = [];
    const load = async () => {
      list.textContent = '';
      list.append(ui.loading('Loading repos…'));
      msg.textContent = '';
      let res;
      try { res = await api.githubRepos(); } catch (err) {
        list.textContent = '';
        list.append(h('div', { class: 'msg err' }, err.message));
        return;
      }
      list.textContent = '';
      const watched = new Set((store.st.watched_repos || []).map(r => r.toLowerCase()));
      shown = res.items || [];
      boxes = shown.map(r => {
        const cb = h('input', { type: 'checkbox', value: r.full_name, checked: watched.has(r.full_name) });
        return { cb, row: h('label', { class: 'row gh-repo' }, cb, h('span', { class: 'mono' }, r.full_name), r.private ? h('span', { class: 'faint small' }, 'private') : null) };
      });
      for (const b of boxes) list.append(b.row);
      if (res.error) {
        const err = h('div', { class: 'row msg err' }, REPO_ERRORS[res.error] || res.error);
        if (res.error === 'no_installations' && res.install_url && /^https:\/\/github\.com\/apps\/[a-z0-9-]+\/installations\/new$/.test(res.install_url)) {
          err.append(ghHref(res.install_url, 'Install on GitHub'));
        }
        list.append(err);
      }
      const others = [...watched].filter(r => !shown.some(s => s.full_name === r));
      if (others.length) {
        const i = info(`Watched but not visible to the app: ${others.join(', ')}. Saving keeps them.`, 'Other watched repos');
        list.append(line(h('span', { class: 'faint small' }, `${others.length} other watched`), i.btn), i.line);
      }
      if (!shown.length && !res.error) list.append(h('div', { class: 'muted small' }, 'No repos.'));
      save.disabled = store.busy || !shown.length;
    };
    retry.addEventListener('click', load);
    save.addEventListener('click', async () => {
      const shownNames = new Set(shown.map(r => r.full_name));
      const keep = (store.st.watched_repos || []).filter(r => !shownNames.has(r.toLowerCase()));
      const ticked = boxes.filter(b => b.cb.checked).map(b => b.cb.value);
      if (keep.length + ticked.length > 50) { msg.className = 'msg err'; msg.textContent = 'At most 50 repos.'; return; }
      try {
        await store.write({ watched_repos: [...keep, ...ticked] });
        msg.className = 'msg ok';
        msg.textContent = 'Saved.';
      } catch (err) {
        msg.className = 'msg err';
        msg.textContent = err.message;
      }
    });
    load();
    return wrap;
  }

  const resume = async () => {
    // A flow this session started survives a page reload as status only (the
    // code is never stored in the browser).
    try {
      const st = await api.githubDeviceStatus();
      if (st.state === 'awaiting_confirmation') { paintConfirm(st); return; }
      if (st.state === 'pending') {
        stop();
        body.textContent = '';
        const cancel = h('button', { class: 'btn', type: 'button' }, 'Cancel');
        cancel.addEventListener('click', async () => { try { await api.githubDeviceCancel(); } catch { /* idempotent */ } reload(); });
        body.append(line(pill('running', 'Waiting for GitHub'), cancel));
        every(async () => {
          const s = await api.githubDeviceStatus().catch(() => null);
          if (s && s.state !== 'pending') { if (s.state === 'awaiting_confirmation') paintConfirm(s); else paintEnded(s); }
        }, 3000);
      }
    } catch { /* keep the idle view */ }
  };

  if (conn.app_slug && !SLUG_RE.test(conn.app_slug)) conn.app_slug = '';
  if (conn.state === 'connected') paintConnected();
  else paintIdle('');
  if (conn.state === 'disconnected' || conn.state === 'reconnect_needed') resume();
  const p = ui.panel('GitHub', body);
  p.querySelector('.panel-head h2').after(kit.infoTip(['Connect GitHub: a read-only GitHub App (Actions, Administration and Metadata: read), through the device flow.',
    'It never registers runners: only the provision token does.'], { label: 'About GitHub' }));
  return p;
}
