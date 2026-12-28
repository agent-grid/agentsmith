// Settings → GitHub card (SPEC.md §4.1, §7). One card, one state at a time
// (ghstate.js cardState):
//   setup / connect  one Connect GitHub button. Without an app it opens the
//                    "Set up GitHub" step (github-setup.js).
//   connecting       the device-flow code, then the account to confirm.
//   connected        the account, the repo picker (the watch list), the sync
//                    interval and request cap, and Disconnect.
//   token            "Connected with a token", the watch list and the same two.
//   apptoken         only a GitHub App token source (server.json): the same.
//   reconnect, demo  one line each.
// With a token source every state says whether its token is in use.
// Tokens are CLI-only (the remembered runner token can be forgotten here);
// server facts are in `agentsmith server doctor`.
import { repoFleetHref } from '../fleetflow.js';
import { h } from '../dom.js';
import { api } from '../api.js';
import { clock } from '../clock.js';
import { confirmPassword } from '../confirmpw.js';
import { pill } from '../status.js';
import * as ui from '../ui.js';
import { withIcon, setLabel, lucide } from '../icons/lucide.js';
import * as kit from '../kit/index.js';
import { cardState, appConfigured, shouldResume, tokenAction, CLIENT_ID_RE } from '../ghstate.js';
import { setupStep } from './github-setup.js';
import { pauseWhy, pausedUntil, slowedWords } from '../syncpause.js';
import { copyNow } from '../opengh.js';
import { rowSaver } from '../ticks.js';
import { syncForm } from '../syncsettings.js';
import { canTryAgain, tokenWords } from '../tokensource.js';

// A pending retry is polled once a second, for two minutes at most.
const PENDING_MS = 120000;
const DEVICE_URL = 'https://github.com/login/device';
const REVOKE_URL = 'https://github.com/settings/apps/authorizations';
const INSTALLS_URL = 'https://github.com/settings/installations';
const SLUG_RE = /^[a-z0-9][a-z0-9-]{0,99}$/;
const REPO_RE = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/;
// The client-side shape check; the server parses the address strictly.
const APP_URL_RE = /^https:\/\/github\.com\/(?:apps|settings\/apps|organizations\/[A-Za-z0-9-]+\/settings\/apps)\/[a-z0-9-]+\/?$/;

// B4: one warning line when an installation grants more than read on
// Actions, Administration and Metadata. AgentSmith still only reads.
function permWarning(extra) {
  if (!extra || !extra.length) return null;
  return h('div', { class: 'row gh-line gh-perm-warn' }, pill('warn', 'This app can do more than AgentSmith needs'),
    kit.infoTip(['Granted beyond read-only:', h('span', { class: 'mono' }, extra.join(', ')), 'AgentSmith calls only read endpoints. Reduce the app\'s permissions on GitHub.'], { label: 'Extra permissions' }));
}

const SOURCE_WORD = { app_token: 'GitHub App token', app: 'GitHub App', poll_token: 'Poll token', provision_token: 'Provision token', none: 'None' };

const REPO_ERRORS = {
  no_installations: 'The app is not installed on any account you can see.',
  incomplete: 'Some repos could not be listed.',
  sso_required: 'An org needs SSO authorization for this app.',
  forbidden: 'GitHub refused the listing.',
  suspended: 'The installation is suspended.',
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

function ghHref(url, text) {
  // Only fixed https://github.com/ links.
  return h('a', { href: url, target: '_blank', rel: 'noopener noreferrer' }, text);
}

function line(...kids) {
  return h('div', { class: 'row gh-line' }, ...kids);
}

// Said once, before authorization: the account is chosen on GitHub next.
function accountHint() {
  return h('div', { class: 'small muted' },
    'We recommend a dedicated GitHub account for AgentSmith. Other tools signed in to the same account share its hourly request limit.');
}

const spacer = () => h('span', { class: 'spacer', style: 'flex:1' });

function msgEl() {
  return h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
}
function say(el, kind, text) {
  el.className = `msg ${kind}`;
  el.textContent = text;
}

// Move focus to el only if the user has not moved on while a request was
// pending: focus is nowhere, or still on a control that started the action.
function focusIfIdle(el, ...from) {
  const a = document.activeElement;
  if (!a || a === document.body || from.includes(a)) el.focus();
}

// The effective credential per operation (SPEC §4.1 step 7).
export function sourcesFacts(st) {
  const s = (st.github_app && st.github_app.sources) || {};
  return [
    ['Polling', SOURCE_WORD[s.polling] || SOURCE_WORD.none],
    ['Runner list', SOURCE_WORD[s.runners] || SOURCE_WORD.none],
    ['Runner registration', SOURCE_WORD[s.registration] || SOURCE_WORD.none],
  ];
}

// The watch list as rows. editable: each row has a remove button; a removal
// is undone, not confirmed (the message offers Undo).
export function watchList(store, { editable, onEmpty } = {}) {
  const list = h('ul', { class: 'list-edit repo-list' });
  const msg = msgEl();
  const remove = async (r, rm) => {
    const repos = store.st.watched_repos || [];
    try {
      await store.write({ watched_repos: repos.filter(x => x !== r) });
    } catch (err) {
      say(msg, 'err', err.message);
      return;
    }
    // Undo stays offered after a failed retry, so a transient error can be
    // retried.
    const offerUndo = (kind, text) => {
      const undo = h('button', { class: 'btn link', type: 'button' }, 'Undo');
      undo.addEventListener('click', async () => {
        const now = store.st.watched_repos || [];
        try {
          if (!now.includes(r)) await store.write({ watched_repos: [...now, r] });
          say(msg, 'ok', `Watching ${r}.`);
        } catch (err) {
          offerUndo('err', `Couldn't restore ${r}: ${err.message}`);
        }
      });
      msg.className = `msg ${kind}`;
      msg.textContent = '';
      msg.append(`${text} `, undo);
      focusIfIdle(undo, rm);
    };
    offerUndo('', `Removed ${r}.`);
  };
  const paint = () => {
    const repos = store.st.watched_repos || [];
    list.textContent = '';
    if (!repos.length) list.appendChild(h('li', { class: 'repo-empty' }, kit.emptyState({ text: 'No repositories.', inline: true, action: onEmpty || null })));
    for (const r of repos) {
      let rm = null;
      if (editable) {
        rm = store.button(h('button', { class: 'btn icon danger-quiet', type: 'button', 'aria-label': `Remove ${r}`, title: `Remove ${r}` }, lucide('trash-2')));
        rm.addEventListener('click', () => remove(r, rm));
      }
      // Entry to "Run this repo on my fleet" (SPEC.md §3.5).
      const fleet = h('a', { href: repoFleetHref(r), class: 'small nowrap' }, 'Run on my fleet');
      list.appendChild(h('li', null, h('span', { class: 'mono' }, r), fleet, rm));
    }
  };
  paint();
  store.onChange(paint);
  return h('div', { class: 'gh-watch' }, list, msg);
}

// Type an owner/repo to watch, in the card, for token setups only: with
// an app connection the repo picker is the way to add repos.
export function repoAddForm(store) {
  const msg = msgEl();
  const input = h('input', { id: 'repo-add', type: 'text', class: 'mono', placeholder: 'owner/repo', 'aria-label': 'Repository to watch, as owner/repo', autocomplete: 'off', spellcheck: 'false' });
  const form = h('form', { class: 'row repo-add' }, input, store.button(h('button', { class: 'btn', type: 'submit' }, withIcon('plus', 'Add repository'))));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const repos = store.st.watched_repos || [];
    const v = input.value.trim().replace(/^https:\/\/github\.com\//, '').replace(/\.git$/, '').replace(/\/$/, '');
    if (!REPO_RE.test(v)) { say(msg, 'err', 'Use owner/repo, for example acme/web.'); return; }
    if (repos.includes(v)) { say(msg, 'err', `${v} is already watched.`); return; }
    // Clear at once so the next repo can be typed while this one saves; put
    // the value back only if the save fails and the box is still empty.
    const submitted = input.value;
    input.value = '';
    try {
      await store.write({ watched_repos: [...repos, v] });
      say(msg, 'ok', `Watching ${v}.`);
    } catch (err) {
      if (input.value === '') input.value = submitted;
      say(msg, 'err', err.message);
    }
  });
  return h('div', { class: 'field' }, h('label', { for: 'repo-add' }, 'Add repository'), form, msg);
}

// githubCard(ctx, store, adv): adv.open(selector) scrolls to and focuses
// and focuses the element (the token fallback lives there).
export function githubCard(ctx, store, adv) {
  const body = h('div', { class: 'gh-panel' });
  const st = store.st;
  const conn = st.github_app || { state: 'not_configured', sources: {} };
  if (conn.app_slug && !SLUG_RE.test(conn.app_slug)) conn.app_slug = '';
  const timers = new Set();
  const stop = () => { for (const t of timers) clearInterval(t); timers.clear(); };
  // Stop polling once the card leaves the page.
  const alive = () => body.isConnected;
  const every = (fn, ms) => { const t = setInterval(() => { if (!alive()) { stop(); return; } fn(); }, ms); timers.add(t); return t; };
  const reload = () => { stop(); ctx.reload({ quiet: true, force: true }); };
  const fresh = () => { stop(); body.textContent = ''; };

  // Start the device flow from button b; errors go to msg.
  async function startFlow(b, msg) {
    b.disabled = true;
    try {
      paintCode(await api.githubDeviceStart());
    } catch (err) {
      b.disabled = false;
      say(msg, 'err', err.status === 409 ? 'A connection is already pending.'
        : err.status === 502 ? 'GitHub didn\'t start the connection. Try again in a moment.' : err.message);
      if (err.status === 409) offerCancel(msg);
    }
  }

  // Connect GitHub (or Reconnect). Without an app it opens the setup steps.
  function connectButton({ primary = true, label = 'Connect GitHub', msg }) {
    const b = h('button', { class: ['btn', primary ? 'primary' : null], type: 'button', id: 'gh-connect' }, withIcon('plug', label));
    b.addEventListener('click', () => {
      if (!appConfigured(st)) { paintSetup(); return; }
      startFlow(b, msg);
    });
    return b;
  }

  function paintIdle(msgText) {
    fresh();
    const msg = msgEl();
    if (msgText) say(msg, 'err', msgText);
    const view = cardState(st);
    if (view === 'demo') {
      body.append(line(pill('offline', 'Disabled in demo mode')), watchList(store, { editable: false }));
      return;
    }
    if (view === 'setup' || view === 'connect') {
      body.append(line(connectButton({ msg })), accountHint(), msg);
      return;
    }
    if (view === 'apptoken') {
      const add = connectButton({ primary: false, msg });
      body.append(
        statusLines().el,
        h('div', { class: 'row gh-repos-head' }, h('span', { class: 'flabel' }, 'Repositories')),
        watchList(store, { editable: true }),
        repoAddForm(store),
        syncForm(store),
        h('div', { class: 'gh-fallback-login' },
          line(h('span', { class: 'small muted' }, 'No GitHub login is connected. With one, sync goes on when the App token can\'t be renewed.'), spacer(), add), msg));
      return;
    }
    if (view === 'token') {
      // The token keeps polling until an app connection is confirmed.
      const upgrade = connectButton({ primary: false, label: tokenAction(st), msg });
      // A token setup types repos in as owner/repo, right here.
      body.append(
        line(pill('pass', 'Connected with a token'), spacer(), upgrade),
        msg,
        statusLines().el,
        h('div', { class: 'row gh-repos-head' }, h('span', { class: 'flabel' }, 'Repositories')),
        watchList(store, { editable: true }),
        repoAddForm(store),
        syncForm(store));
      return;
    }
    // reconnect
    const why = conn.reason === 'client_id_changed'
      ? 'Made with another app client ID.'
      : conn.reason === 'refresh_expired'
        ? 'The refresh token expired.'
        : ['GitHub rejected the refresh token.', 'The grant was revoked or the token used elsewhere, or the server stopped mid-refresh. Revoke the grant on GitHub if you did not expect this.'];
    body.append(
      line(pill('warn', 'Reconnect needed'), conn.login ? h('strong', { class: 'mono' }, `@${conn.login}`) : null, kit.infoTip(why, { label: 'Why' }),
        spacer(), connectButton({ label: 'Reconnect', msg }), disconnectButton()),
      msg,
      ...(st.github_token_source ? [statusLines().el] : []),
      watchList(store, { editable: false }));
  }

  function paintSetup() {
    fresh();
    body.append(setupStep({
      st,
      back: () => { paintIdle(''); const b = body.querySelector('#gh-connect'); if (b) b.focus(); },
      connect: startFlow,
      // Repaint from fresh Settings, straight back into the steps.
      saved: async () => {
        try { Object.assign(st, await api.settings()); } catch { /* keep */ }
        paintSetup();
      },
    }));
    const first = body.querySelector('#gh-setup-connect:not(:disabled), a.btn.primary, button.primary');
    if (first) first.focus();
  }

  function offerCancel(msg) {
    const cancel = h('button', { class: 'btn link small', type: 'button' }, 'Cancel pending');
    cancel.addEventListener('click', async () => {
      try { await api.githubDeviceCancel(); } catch { /* idempotent */ }
      reload();
    });
    msg.append(' ', cancel);
  }

  // The code screen: the code, large, and one button that copies it and
  // opens GitHub's device page in a new tab. GitHub has no prefilled link
  // (no verification_uri_complete, no documented user_code parameter), so
  // the code is pasted there. The anchor opens the tab natively, so no popup
  // blocker steps in; the copy runs synchronously in the same click.
  function paintCode(start) {
    fresh();
    const code = h('code', { class: 'gh-code mono', 'aria-label': 'Device code' }, start.user_code);
    const status = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
    const go = h('a', { class: 'btn primary', href: DEVICE_URL, target: '_blank', rel: 'noopener noreferrer', id: 'gh-go' }, withIcon('copy', 'Copy code and open GitHub'));
    // Some browsers never open the new tab (an embedded webview such as an
    // AgentGrid pane, a popup blocker), and that can't be detected reliably.
    // So after the click this quiet line always shows, beside the waiting
    // state: a plain link that opens GitHub in this page. A reload of
    // Settings brings the code back.
    const fallback = h('p', { class: 'gh-fallback small hidden', 'data-scope': 'gh-fallback' },
      'Didn\'t open? ', h('a', { href: DEVICE_URL, class: 'gh-open-link' }, 'Open github.com/login/device'));
    go.addEventListener('click', () => {
      // Nothing here waits: the link opens GitHub with the click itself.
      const how = copyNow(start.user_code);
      if (how) say(status, 'ok', 'Code copied. Paste it on GitHub.');
      else {
        // No way to copy here: select the code so ⌘C / Ctrl+C works.
        const r = document.createRange();
        r.selectNodeContents(code);
        const sel = getSelection();
        sel.removeAllRanges();
        sel.addRange(r);
        say(status, '', 'Copy the code above, then paste it on GitHub.');
      }
      fallback.classList.remove('hidden');
    });
    const cancel = h('button', { class: 'btn link small', type: 'button' }, 'Cancel');
    cancel.addEventListener('click', async () => {
      cancel.disabled = true;
      try { await api.githubDeviceCancel(); } catch { /* idempotent */ }
      reload();
    });
    body.append(
      h('div', { class: 'gh-connect' },
        h('div', { class: 'row gh-code-row' }, code, go),
        h('p', { class: 'gh-hint' }, 'Paste the code on GitHub, then come back here.'),
        h('p', { class: 'gh-phish small' }, 'Only use a code you started here, never one someone sent you.'),
        status,
        fallback,
        h('div', { class: 'row gh-wait' }, h('span', { class: 'muted small' }, 'Waiting for GitHub…'), cancel)));
    const poll = async () => {
      let s;
      try { s = await api.githubDeviceStatus(); } catch (err) { say(status, 'err', err.message); return; }
      if (!alive()) return;
      if (s.state === 'pending') return;
      if (s.state === 'awaiting_confirmation') { approved(s); return; }
      paintEnded(s);
    };
    every(poll, Math.max(2, Math.min(start.interval_s || 5, 5)) * 1000);
    go.focus();
  }

  // GitHub approved. The built-in or server's own app has nothing to choose,
  // so the connection is confirmed at once and the repo picker shows. Only a
  // Client ID set up from the ⋯ menu needs a person to confirm the account
  // first (security rule B2: a pasted ID never replaces anything unconfirmed).
  async function approved(s) {
    stop();
    if (s.confirm_required) { paintConfirm(s); return; }
    fresh();
    body.append(line(pill('running', 'Connecting…')));
    try {
      await api.githubDeviceConfirm(s.flow_id);
      reload();
    } catch (err) {
      paintBack(err.message);
    }
  }

  // Something syncs already: an app connection or a token.
  const hasConnection = () => ['connected', 'token', 'apptoken'].includes(cardState(st));

  // One more step (your own app, rule B2): GitHub approved, and nothing is
  // connected until you confirm it's you. Said plainly, so it never reads
  // as finished.
  function paintConfirm(s) {
    fresh();
    const ok = h('button', { class: 'btn primary', type: 'button' }, withIcon('check', `Yes, connect as @${s.login}`));
    const no = h('button', { class: 'btn link small', type: 'button' }, 'Not me');
    const uid = Number(s.user_id);
    const avatar = Number.isInteger(uid) && uid > 0
      ? h('img', { class: 'gh-avatar', src: `https://avatars.githubusercontent.com/u/${uid}?s=80`, alt: '', width: 40, height: 40 })
      : null;
    const msg = msgEl();
    ok.addEventListener('click', async () => {
      ok.disabled = no.disabled = true;
      try {
        await api.githubDeviceConfirm(s.flow_id);
        reload();
      } catch (err) {
        say(msg, 'err', err.message);
        ok.disabled = no.disabled = false;
      }
    });
    no.addEventListener('click', async () => {
      try { await api.githubDeviceCancel(); } catch { /* idempotent */ }
      reload();
    });
    body.append(h('div', { class: 'gh-confirm', 'data-scope': 'gh-confirm' },
      pill('warn', 'One more step: confirm it\'s you'),
      h('div', { class: 'row gh-confirm-who' }, avatar, h('strong', { class: 'mono' }, `@${s.login}`)),
      h('p', { class: 'small muted' }, hasConnection() ? 'Your current connection stays until you confirm.' : 'Not connected until you confirm.'),
      line(ok, no), msg));
    focusIfIdle(ok);
  }

  // A flow ended without a new connection: back to the card as it was. A
  // connection that still works keeps its card, never "Reconnect needed".
  function paintBack(text) {
    if (cardState(st) !== 'connected') { paintIdle(text); return; }
    paintConnected();
    if (text) body.insertBefore(h('div', { class: 'msg err', role: 'status' }, text), body.firstChild.nextSibling);
  }

  function paintEnded(s) {
    const text = {
      denied: 'Denied on GitHub.',
      expired: 'The code expired.',
      cancelled: 'Cancelled.',
      connected: '',
      other_session: 'Another session is connecting.',
      none: '',
      error: DEVICE_ERRORS[s.error] || `Failed (${s.error || 'error'}).`,
    }[s.state];
    if (s.state === 'connected') { reload(); return; }
    paintBack(text || '');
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

  // Disconnect is local only: the grant stays on GitHub until revoked there.
  function paintDisconnected() {
    fresh();
    const done = h('button', { class: 'btn', type: 'button' }, 'Done');
    done.addEventListener('click', reload);
    body.append(
      line(pill('offline', 'Disconnected here'), kit.infoTip('Local only. The grant stays on GitHub until you revoke it there.', { label: 'About disconnect' })),
      line(ghHref(REVOKE_URL, 'Revoke on GitHub'), h('span', { class: 'faint' }, '·'), ghHref(INSTALLS_URL, 'Uninstall the app'), spacer(), done));
    done.focus();
  }

  function paintConnected() {
    fresh();
    // A Client ID saved from the ⋯ menu while connected: connect with it from
    // here. The current connection stays until that new flow is confirmed.
    let own = null;
    if (conn.candidate) {
      const msg = msgEl();
      const go = h('button', { class: 'btn small', type: 'button', id: 'gh-connect' }, withIcon('plug', 'Connect with this app'));
      go.addEventListener('click', () => startFlow(go, msg));
      own = h('div', { class: 'gh-own' }, line(h('span', { class: 'small muted' }, 'Your own GitHub App is saved.'), go), msg);
    }
    const sync = statusLines();
    body.append(
      line(pill('pass', 'Connected'), h('strong', { class: 'mono' }, `@${conn.login}`), spacer(),
        h('span', { class: 'small muted' }, 'Not you?'), disconnectButton()),
      ...(own ? [own] : []),
      sync.el,
      repoPicker(sync),
      syncForm(store));
  }

  // The GitHub App token (SPEC §4.1.1): in use, or why it can't be renewed and
  // what syncs meanwhile, with a try at once. null without a token source.
  function tokenLine(retry) {
    if (!st.github_token_source) return null;
    const words = h('div', { role: 'status' });
    const again = h('button', { class: 'btn small', type: 'button' }, 'Try again now');
    again.addEventListener('click', retry);
    const el = h('div', { class: 'gh-token', 'data-scope': 'gh-token' }, words);
    let said = null;
    return {
      el,
      paint(src, busy) {
        const w = tokenWords(src);
        if (!w) return;
        const text = `${w.kind}\n${w.title}\n${w.detail}`;
        if (text !== said) {
          said = text;
          words.textContent = '';
          words.append(pill(w.kind, w.title), h('div', { class: 'small muted' }, w.detail));
        }
        again.disabled = busy;
        if (canTryAgain(src)) el.append(again); else again.remove();
      },
    };
  }

  // Two quiet status lines while connected: GitHub sync, and whether Add
  // machine can create runners without asking for a token.
  function statusLines() {
    // The words are a live region of their own, rewritten only when they
    // change, so a poll does not announce them again. The button stays the
    // same node beside them, so it keeps keyboard focus across repaints.
    const detail = h('span', { role: 'status' }, 'Sync: checking…');
    const sync = h('span', { class: 'small muted', 'data-scope': 'gh-sync' }, detail);
    const retry = h('button', { class: 'btn small', type: 'button' }, 'Retry sync');
    let status, list, recheck, seq = 0, said = null, retryShown = false;
    // refusal: why the last retry was not accepted, kept while it applies.
    // refocus: the retry button had focus when it was clicked.
    let refusal = '', refocus = false;
    // Keep the refresh due across a failed status read. Check status must
    // finish the same retry without posting another one.
    let busy = false, refreshDue = false, needsCheck = false;
    const token = tokenLine(() => { if (!busy) check(true); });
    function paint(error = refusal) {
      if (token) token.paint((status && status.token_source) || st.github_token_source, busy);
      const why = pauseWhy(status);
      const title = syncWords(status, Date.now());
      const words = `${title}\n${why || ''}\n${error}`;
      if (words !== said) {
        said = words;
        detail.textContent = '';
        if (why) detail.append(h('strong', null, title), why); else detail.append(title);
        if (error) detail.append(' ', h('span', { class: 'msg err' }, error));
      }
      // Retry sync is for the sync alone: a pause, a failed sync or a status
      // that could not be read. A rate-limited repository list is not one.
      const canRetry = status?.configured && (why || status.last_error || status.next_retry_at);
      const showAction = busy || needsCheck || !!canRetry;
      sync.classList.toggle('gh-sync-alert', showAction);
      retry.disabled = busy;
      const label = busy ? 'Retrying…' : needsCheck ? 'Check status' : 'Retry sync';
      if (retry.textContent !== label) retry.textContent = label;
      if (showAction && !retryShown) sync.append(retry);
      if (!showAction && retryShown) retry.remove();
      retryShown = showAction;
      // A disabled button loses focus. Give it back when the retry ends,
      // unless the user has moved on.
      if (refocus && !busy) {
        refocus = false;
        if (retryShown) focusIfIdle(retry);
      }
      // The list offers its own Retry only while the sync line asks for nothing.
      if (list) list.offer(!!status && !showAction);
      // Settings has no page refresh. Re-read local status while paused so
      // the reset or an early recovery can clear the warning in an open tab.
      // The same while slowed, for the minutes to the next sync.
      const slowed = !why && !!slowedWords(status);
      if ((why || slowed) && !busy && !needsCheck) {
        const until = Date.parse(why ? status.next_retry_at : status.next_sync_at) - Date.now();
        const delay = until > 0 ? Math.min(until + 1000, 60000) : 60000;
        recheck = setTimeout(() => { if (sync.isConnected) { refusal = ''; check(); } }, delay);
      }
    }

    // Discovery can set the first pause, even with no watched repos. Its
    // follow-up read supersedes any earlier one. A retry owns the reads
    // through completion and checks again after refreshing a limited list.
    async function check(manual = false) {
      clearTimeout(recheck);
      const mine = ++seq;
      const current = () => mine === seq && sync.isConnected;
      if (manual) {
        busy = true;
        refusal = '';
        paint();
        try { await api.retryGitHubSync(true); } catch (err) {
          if (!current()) return;
          busy = false;
          // The server words its refusals for the operator (cooldown, not
          // connected, development mode). Anything else gets one plain line.
          refusal = [403, 409, 429].includes(err.status) && err.message ? err.message : 'Could not retry GitHub sync.';
          paint();
          return;
        }
        if (!current()) return;
        refreshDue = true;
      }
      for (const deadline = Date.now() + PENDING_MS; ;) {
        let g;
        try { g = await api.githubSync(); } catch {
          if (!current()) return;
          busy = false;
          needsCheck = true;
          paint('Could not check GitHub sync.');
          return;
        }
        if (!current()) return;
        if (pauseWhy(status) && !pauseWhy(g)) refreshDue = true;
        status = g;
        needsCheck = false;
        if (!pauseWhy(g) && !g.last_error) refusal = '';
        if (g.retry_pending) {
          // The server bounds a retry. Stop asking after two minutes anyway.
          if (Date.now() >= deadline) {
            busy = false;
            needsCheck = true;
            paint('The retry is taking longer than expected.');
            return;
          }
          busy = refreshDue = true;
          paint();
          await new Promise(resolve => setTimeout(resolve, 1000));
        } else if (refreshDue && list && g.configured) {
          // Say where the sync stands before the list comes back.
          refreshDue = false;
          busy = !!pauseWhy(g);
          paint();
          await list.reload();
        } else {
          busy = false;
          // Until the first list answers, a refresh that is due stays due.
          if (list !== undefined) refreshDue = false;
          paint();
          return;
        }
        if (!current()) return;
      }
    }
    retry.addEventListener('click', () => {
      if (retry.disabled || !retryShown || !sync.isConnected) return;
      refocus = document.activeElement === retry;
      retry.disabled = true;
      check(!needsCheck);
    });
    if (token) token.paint(st.github_token_source, false);
    check();
    const runners = h('span', { class: 'small muted', 'data-scope': 'gh-runners' }, runnersWords(st));
    // A remembered runner token can be forgotten here (password again).
    if (((st.github_app || {}).sources || {}).registration === 'provision_token') {
      const forget = h('button', { class: 'btn link small', type: 'button', id: 'gh-forget' }, 'Forget');
      forget.addEventListener('click', () => forgetTokenDialog(ctx, forget));
      runners.append(' ', forget);
    }
    return {
      el: h('div', { class: 'gh-status' }, token ? token.el : null, sync, runners),
      // limited: null, or the rate-limited list's { reload, offer(on) }.
      listed(limited) {
        list = limited;
        if (!busy) check();
      },
    };
  }

  // The watch list as tick boxes over the app's installed repos. A tick
  // saves at once as a one-repo change merged on the server (PATCH), so it
  // never rewrites other settings or another tab's picks. Each row keeps
  // its latest intent: its saves run one at a time, each sends the intent
  // current when it starts, and only the newest completion updates the row.
  // A failure puts the tick back to what the server has and says why.
  function repoPicker(sync) {
    const wrap = h('div', { class: 'gh-repos' });
    const notice = h('div', null);
    const list = h('div', { class: 'gh-repo-list', role: 'group', 'aria-label': 'Repositories to watch' }, notice);
    const count = h('span', { class: 'muted small' });
    const live = h('div', { class: 'vh', role: 'status', 'aria-live': 'polite' });
    wrap.append(h('div', { class: 'row gh-repos-head' }, h('span', { class: 'flabel' }, 'Repositories'), count), list, live);
    let boxes = [];
    let shown = [];
    const watchedSet = () => new Set((store.st.watched_repos || []).map(r => r.toLowerCase()));
    const isWatched = name => watchedSet().has(name.toLowerCase());
    const paintCount = () => {
      const w = watchedSet();
      count.textContent = boxes.length ? `${boxes.filter(b => w.has(b.cb.value.toLowerCase())).length} of ${boxes.length} watched` : '';
    };
    const tickFor = b => rowSaver({
      name: b.cb.value,
      box: b.cb,
      isWatched,
      send: (repo, want) => store.watch(repo, want),
      show: ({ kind, want, err }) => {
        const name = b.cb.value;
        clearTimeout(b.t);
        if (kind === 'saving') {
          b.note.className = 'gh-repo-note muted small';
          b.note.textContent = 'Saving…';
          return;
        }
        paintCount();
        if (kind === 'ok') {
          b.note.className = 'gh-repo-note ok small';
          b.note.textContent = want ? 'Watching' : 'Stopped';
          live.textContent = want ? `Watching ${name}.` : `Stopped watching ${name}.`;
          b.t = setTimeout(() => { b.note.textContent = ''; }, 2500);
          return;
        }
        b.note.className = 'gh-repo-note err small';
        b.note.textContent = `Not saved: ${err.message}`;
        live.textContent = `${name} not saved: ${err.message}`;
      },
    });
    let generation = 0;
    const load = async () => {
      const mine = ++generation;
      const current = () => mine === generation && wrap.isConnected;
      // Keep cached checkboxes usable while refreshing and on network errors.
      notice.textContent = '';
      notice.append(ui.loading('Loading repos…'));
      let res;
      try { res = await api.githubRepos(); } catch (err) {
        if (!current()) return;
        notice.textContent = '';
        notice.append(kit.errorState({ what: 'repositories', err, retry: load, inline: true }));
        sync.listed(null);
        return;
      }
      if (!current()) return;
      notice.textContent = '';
      list.textContent = '';
      const watched = watchedSet();
      // Retain rowSaver's in-flight changes for repos still in the list.
      const existing = new Map(boxes.map(b => [b.cb.value, b]));
      if (res.items?.length || !['rate_limited', 'unavailable'].includes(res.error)) shown = res.items || [];
      boxes = shown.map(r => {
        const old = existing.get(r.full_name);
        // Same control and save queue; only its visibility tag can change.
        if (old) {
          old.tag.textContent = r.private ? 'private' : '';
          old.tag.classList.toggle('hidden', !r.private);
          return old;
        }
        const cb = h('input', { type: 'checkbox', value: r.full_name, checked: watched.has(r.full_name.toLowerCase()) });
        const note = h('span', { class: 'gh-repo-note small' });
        const tag = h('span', { class: ['faint small', r.private ? null : 'hidden'] }, r.private ? 'private' : '');
        const b = { cb, note, tag, row: h('label', { class: 'gh-repo' }, cb, h('span', { class: 'gh-repo-name' }, r.full_name), tag, note) };
        const tick = tickFor(b);
        cb.addEventListener('change', tick);
        return b;
      });
      for (const b of boxes) list.append(b.row);
      // B4: the installations' permissions are checked on every listing.
      const warn = wrap.querySelector('.gh-perm-warn');
      const pw = permWarning(res.extra_permissions) || h('span', { class: 'gh-perm-warn hidden' });
      if (warn) warn.replaceWith(pw); else wrap.prepend(pw);
      let limited = null;
      if (res.error === 'rate_limited') {
        // This Retry only reloads the list. The sync line shows it while it
        // has no Retry sync of its own, which reloads the list too.
        const again = h('button', { class: 'btn small', type: 'button' }, withIcon('refresh-cw', 'Retry'));
        again.addEventListener('click', load);
        const row = h('div', { class: 'row gh-repo-limited' },
          h('span', { class: 'small muted' }, shown.length ? 'Showing cached repositories.' : 'GitHub’s rate limit blocked the repository list.'));
        let offered = false;
        limited = {
          reload: load,
          offer(on) {
            if (on === offered) return;
            offered = on;
            if (on) row.append(again); else again.remove();
          },
        };
        notice.append(row);
      } else if (res.error === 'no_installations') {
        notice.append(installRow(res.install_url, load));
      } else if (res.error) {
        const retry = h('button', { class: 'btn small', type: 'button' }, withIcon('refresh-cw', 'Retry'));
        retry.addEventListener('click', load);
        notice.append(h('div', { class: 'row msg err gh-repo-err' }, REPO_ERRORS[res.error] || res.error, retry));
      }
      list.append(notice);
      const others = (store.st.watched_repos || []).filter(r => !shown.some(x => x.full_name.toLowerCase() === r.toLowerCase()));
      if (others.length) list.append(line(h('span', { class: 'faint small' }, `Also watching ${others.join(', ')}`)));
      if (!shown.length && !res.error) list.append(kit.emptyState({ text: 'No repositories.', inline: true }));
      paintCount();
      if (wrap.dataset.focus && boxes.length) { delete wrap.dataset.focus; boxes[0].cb.focus(); }
      sync.listed(limited);
    };
    store.onChange(paintCount);
    load();
    return wrap;
  }

  // Nothing installed yet: "Install on your repos". With a known slug that
  // is a link; a dashboard-created app without one asks for its address.
  function installRow(installURL, reload) {
    const retry = h('button', { class: 'btn small', type: 'button' }, withIcon('refresh-cw', 'Retry'));
    retry.addEventListener('click', reload);
    if (installURL && /^https:\/\/github\.com\/apps\/[a-z0-9-]+\/installations\/new$/.test(installURL)) {
      return h('div', { class: 'row gh-install' }, h('a', { class: 'btn primary', href: installURL, target: '_blank', rel: 'noopener noreferrer' }, withIcon('arrow-right', 'Install on your repos')), retry);
    }
    const input = h('input', { type: 'url', class: 'mono', placeholder: 'https://github.com/apps/…', 'aria-label': 'App address on GitHub', autocomplete: 'off', spellcheck: 'false', style: 'flex:1;min-width:200px' });
    const save = h('button', { class: 'btn primary', type: 'submit' }, 'Save');
    const msg = msgEl();
    const form = h('form', { class: 'row', novalidate: true }, input, save);
    form.addEventListener('submit', async e => {
      e.preventDefault();
      if (!APP_URL_RE.test(input.value.trim())) { say(msg, 'err', 'Paste https://github.com/apps/<name>.'); input.focus(); return; }
      save.disabled = true;
      try {
        await api.githubAppSave({ app_url: input.value.trim() });
        reload();
      } catch (err) {
        say(msg, 'err', err.message);
        save.disabled = false;
      }
    });
    return h('div', { class: 'gh-install' },
      h('div', { class: 'row gh-line' }, h('span', { class: 'gh-step-title' }, 'Install on your repos'),
        kit.infoTip(['Paste the app\'s address from github.com/settings/apps, then install it from there.', 'Then Retry.'], { label: 'About installing the app' }), spacer(), retry),
      form, msg);
  }

  // A flow this session started survives a page reload as status only (the
  // code is never stored in the browser).
  // A reload mid-flow: the server shows this session its code again (never
  // the device code), so the code screen comes back as it was. This includes
  // a flow started while an app is connected (Connect with this app): the
  // code screen or the confirm step comes back, and the old connection stays
  // active until the confirm. A flow whose code can't be shown (still
  // starting, or from an older server) is cancelled, and Connect GitHub (or
  // the connected card) shows instead of a dead waiting state.
  const resume = async () => {
    let s;
    try { s = await api.githubDeviceStatus(); } catch { return; /* keep the view as it is */ }
    if (!alive()) return;
    if (s.state === 'awaiting_confirmation') { approved(s); return; }
    if (s.state !== 'pending') return;
    if (!s.user_code) {
      // Give a flow that is still starting one moment to get its code.
      await new Promise(r => setTimeout(r, 1500));
      try { s = await api.githubDeviceStatus(); } catch { return; }
      if (!alive()) return;
      if (s.state === 'awaiting_confirmation') { approved(s); return; }
      if (s.state !== 'pending') return;
    }
    if (s.user_code) { paintCode(s); return; }
    try { await api.githubDeviceCancel(); } catch { /* idempotent */ }
    paintBack('');
  };

  const view = cardState(st);
  if (view === 'connected') paintConnected();
  else paintIdle('');
  if (shouldResume(st)) resume();

  // ⋯ menu, only while disconnected: Use your own GitHub App.
  const menuView = cardState(st);
  const right = ['setup', 'connect', 'apptoken'].includes(menuView) && conn.client_id_source !== 'server_json'
    ? cardMenu([['Use your own GitHub App…', () => ownAppDialog(ctx, st)]]) : null;
  const p = ui.panel('GitHub', body, { right });
  p.id = 'github';
  return p;
}

// Pauses use the same local resume time as Overview.
export function syncWords(g, now) {
  if (!g) return '';
  if (pauseWhy(g)) return pausedUntil(g);
  const at = g.last_success_at ? new Date(g.last_success_at).getTime() : 0;
  if (g.last_error || g.next_retry_at || (g.token_source && !g.configured)) return at ? `Not syncing since ${clock(at)}` : 'Not syncing';
  if (!at) return 'Not synced yet';
  const s = Math.max(0, Math.round((now - at) / 1000));
  const ago = s < 60 ? `${s}s` : s < 3600 ? `${Math.round(s / 60)}m` : `${Math.round(s / 3600)}h`;
  const slowed = slowedWords(g, now);
  return `Synced ${ago} ago${slowed ? `. ${slowed}` : ''}`;
}

// Whether Add machine can create runners without asking for a token.
export function runnersWords(st) {
  const reg = ((st.github_app || {}).sources || {}).registration;
  return reg && reg !== 'none' ? 'Can create runners: yes (remembered token)' : 'Can create runners: ask each time';
}

// The card's ⋯ menu: quiet items, one click each.
function cardMenu(items) {
  const menu = h('div', { class: 'menu-pop', role: 'menu', hidden: true });
  const btn = h('button', { type: 'button', class: 'btn icon', id: 'gh-menu', 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'aria-label': 'More GitHub options', title: 'More' }, lucide('ellipsis'));
  const wrap = h('div', { class: 'menu' }, btn, menu);
  const close = () => { menu.hidden = true; btn.setAttribute('aria-expanded', 'false'); };
  for (const [label, run] of items) {
    const it = h('button', { type: 'button', role: 'menuitem', class: 'menu-item' }, h('span', null, label));
    it.addEventListener('click', () => { close(); run(); });
    menu.appendChild(it);
  }
  btn.addEventListener('click', () => {
    menu.hidden = !menu.hidden;
    btn.setAttribute('aria-expanded', menu.hidden ? 'false' : 'true');
    if (!menu.hidden) menu.querySelector('button').focus();
  });
  wrap.addEventListener('keydown', e => { if (e.key === 'Escape') { close(); btn.focus(); } });
  wrap.addEventListener('focusout', e => { if (e.relatedTarget && !wrap.contains(e.relatedTarget)) close(); });
  return wrap;
}

// Use your own GitHub App: one sentence and a Client ID field. Connect
// GitHub then uses it; it replaces nothing until you connect and confirm.
export function ownAppDialog(ctx, st) {
  const app = st.github_app || {};
  const cand = app.candidate || null;
  const msg = msgEl();
  const input = h('input', { id: 'own-client-id', type: 'text', class: 'mono', placeholder: 'Iv23li…', autocomplete: 'off', spellcheck: 'false', maxlength: 66, value: cand ? cand.client_id : '' });
  const save = h('button', { class: 'btn primary', type: 'submit' }, 'Save');
  const cancel = h('button', { class: 'btn', type: 'button' }, 'Cancel');
  let drop = null;
  if (cand) drop = h('button', { class: 'btn link small', type: 'button' }, 'Use the built-in app');
  const form = h('form', { novalidate: true },
    h('p', null, 'Find the Client ID on your GitHub App\'s page, under About. ',
      h('a', { href: 'https://github.com/settings/apps', target: '_blank', rel: 'noopener noreferrer' }, 'Open your GitHub Apps')),
    h('div', { class: 'field' }, h('label', { for: 'own-client-id' }, 'Client ID'), input),
    msg,
    h('div', { class: 'dlg-actions row' }, drop, h('span', { class: 'spacer', style: 'flex:1' }), cancel, save));
  const d = h('dialog', { class: 'dlg', id: 'own-app', 'aria-label': 'Use your own GitHub App' }, h('h2', null, 'Use your own GitHub App'), form);
  const done = () => { d.close(); ctx.reload({ quiet: true, force: true }); };
  cancel.addEventListener('click', () => d.close());
  if (drop) drop.addEventListener('click', async () => {
    try { await api.githubAppClear(); done(); } catch (err) { say(msg, 'err', err.message); }
  });
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const v = input.value.trim();
    if (!CLIENT_ID_RE.test(v)) { say(msg, 'err', 'A Client ID starts with Iv.'); input.focus(); return; }
    save.disabled = true;
    try { await api.githubAppSave({ client_id: v }); done(); } catch (err) { say(msg, 'err', err.message); save.disabled = false; }
  });
  d.addEventListener('close', () => { ctx.paused = false; d.remove(); const b = document.querySelector('#gh-menu'); if (b) b.focus(); });
  document.body.appendChild(d);
  ctx.paused = true;
  d.showModal();
  input.focus();
}

// Forget the remembered runner token: "Confirm it's you" asks for the admin
// password, sent with the DELETE itself.
export async function forgetTokenDialog(ctx, opener) {
  const out = await confirmPassword({
    ctx, opener, danger: true, confirmLabel: 'Forget token',
    detail: 'Forget the remembered runner token. Add machine will ask for a token each time. To revoke it, delete it on GitHub too.',
    why: 'Asked again so a signed-in browser alone cannot change how runners are created.',
    action: password => api.clearToken('provision', password),
  });
  if (out) ctx.reload({ quiet: true, force: true });
}
