// Confirm it's you: the one dialog that asks for the admin password again
// before an action that needs it (Create token, Forget the runner token).
//
//   confirmPassword({ action, confirmLabel, why, detail, danger, opener, ctx })
//     → Promise: { value } (the action's result) once it succeeds, or null
//       on Cancel or Esc.
//
//   action(password)  async; sends the password on the same request that does
//                     the work. The server checks it (bcrypt, login rate
//                     limit); nothing is verified here first.
//   confirmLabel      the confirm button, e.g. 'Create token', 'Forget token'.
//   why               one line saying why the password is asked.
//   detail            optional line on what the action does.
//   danger            style the confirm button as destructive.
//   opener            focus returns here when the dialog closes.
//   ctx               page context; refreshes pause while it is open.
//   closeWhileBusy    Cancel (then "Close") and Esc also work while the
//                     request runs: the promise gives null and the request
//                     goes on, so action must say itself how it ended.
//                     For a caller whose page must stay in reach.
//
// A 401 wrong_password shows the error next to the field, clears and
// refocuses it, and keeps the dialog open; any other error shows in the
// dialog too. Cancel leaves the caller's form as it was. The password is
// cleared after every attempt and when the dialog closes; it is never kept.
import { h } from './dom.js';
import * as kit from './kit/index.js';

// The reset help, shared with the login page's "Reset password" tip so both
// say the same thing.
export function resetHelp() {
  return [
    h('p', null, 'Forgot it? Run ', h('code', null, 'agentsmith server passwd'), ' on the dashboard host.'),
    h('p', null, 'That signs everyone out and revokes every API token.'),
    h('p', null, 'The first password was printed once by ', h('code', null, 'agentsmith server init'), '.'),
  ];
}

// What a failed attempt says. A wrong password gets the reset help inline.
export function errorText(err) {
  if (err && err.status === 401 && err.code === 'wrong_password') {
    return 'Wrong admin password. Forgot it? Run `agentsmith server passwd` on the dashboard host. That signs everyone out and revokes every API token.';
  }
  // A pause that Telegram asked for says so itself, and for how long.
  if (err && err.status === 429 && err.code !== 'telegram_wait') return 'Too many attempts. Wait a few minutes and try again.';
  return (err && err.message) || 'Something went wrong. Try again.';
}

function isWrong(err) {
  return !!(err && err.status === 401 && err.code === 'wrong_password');
}

// A wrong password: only "Wrong admin password." is red; the reset help (the
// login page's words) is muted, since one typo is the usual cause.
function errorNode(err) {
  if (!isWrong(err)) return errorText(err);
  return [h('strong', { class: 'cpw-bad' }, 'Wrong admin password.'), ' ',
    h('span', { class: 'cpw-hint' }, 'Forgot it? Run ', h('code', null, 'agentsmith server passwd'),
      ' on the dashboard host. That signs everyone out and revokes every API token.')];
}

let seq = 0;

export function confirmPassword({ action, confirmLabel = 'Confirm', why = '', detail = '', danger = false, opener = null, ctx = null, closeWhileBusy = false } = {}) {
  const id = `cpw-${++seq}`;
  const pw = h('input', { id: `${id}-password`, type: 'password', autocomplete: 'current-password', required: true,
    'aria-describedby': `${id}-why ${id}-err` });
  const err = h('div', { class: 'msg cpw-err', id: `${id}-err`, role: 'alert' });
  const ok = h('button', { class: danger ? 'btn danger-solid' : 'btn primary', type: 'submit' }, confirmLabel);
  const cancel = h('button', { class: 'btn', type: 'button' }, 'Cancel');
  const form = h('form', { class: 'cpw-form', novalidate: true },
    detail ? h('p', { class: 'cpw-detail' }, detail) : null,
    h('div', { class: 'field' },
      h('div', { class: 'cpw-label' }, h('label', { for: pw.getAttribute('id'), class: 'flabel' }, 'Admin password'),
        kit.infoTip(resetHelp(), { label: 'Reset password' })),
      pw,
      err,
      why ? h('div', { class: 'small muted cpw-why', id: `${id}-why` }, why) : null),
    h('div', { class: 'dlg-actions' }, cancel, ok));
  const d = h('dialog', { class: 'dlg dlg-confirm', id: 'confirm-password', 'aria-labelledby': `${id}-title` },
    h('h2', { id: `${id}-title` }, "Confirm it's you"), form);

  const wasPaused = ctx ? ctx.paused : undefined;
  let busy = false, closed = false;
  let result = null;
  let settle;
  const done = new Promise(r => { settle = r; });

  function setBusy(on) {
    busy = on;
    ok.disabled = on;
    cancel.disabled = on && !closeWhileBusy;
    if (closeWhileBusy) cancel.textContent = on ? 'Close' : 'Cancel';
    pw.disabled = on;
    form.setAttribute('aria-busy', on ? 'true' : 'false');
    ok.textContent = on ? `${confirmLabel}…` : confirmLabel;
  }
  function showError(e) {
    err.className = isWrong(e) ? 'msg cpw-err' : 'msg err cpw-err';
    err.replaceChildren(...[].concat(errorNode(e)));
  }

  // held: the dialog stays until its request is over.
  const held = () => busy && !closeWhileBusy;
  cancel.addEventListener('click', () => { if (!held()) d.close(); });
  // Leaving the page closes it, like the dialogs it sits on.
  const onNav = () => { if (!held()) d.close(); };
  window.addEventListener('hashchange', onNav);
  // Esc: the browser's cancel. Ignored while the request runs.
  d.addEventListener('cancel', e => { e.preventDefault(); if (!held()) d.close(); });
  // Keep Tab inside the dialog.
  d.addEventListener('keydown', e => {
    if (e.key !== 'Tab') return;
    const els = [...d.querySelectorAll('button, input, select, textarea, a[href], [tabindex]:not([tabindex="-1"])')]
      .filter(el => !el.disabled && !el.hidden && el.offsetParent !== null);
    if (!els.length) return;
    const first = els[0], last = els[els.length - 1];
    if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last.focus(); }
    else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
  });
  form.addEventListener('submit', async e => {
    e.preventDefault();
    if (busy) return;
    if (!pw.value) { showError({ message: 'Enter the admin password.' }); pw.focus(); return; }
    const password = pw.value;
    pw.value = '';
    setBusy(true);
    try {
      const value = await action(password);
      setBusy(false);
      if (closed) return; // closed meanwhile (closeWhileBusy): the caller was told null
      result = { value };
      d.close();
    } catch (e2) {
      setBusy(false);
      if (closed) return;
      showError(e2);
      pw.focus();
    }
  });
  d.addEventListener('close', () => {
    closed = true;
    window.removeEventListener('hashchange', onNav);
    pw.value = '';
    d.remove();
    if (ctx) ctx.paused = wasPaused;
    if (opener && opener.isConnected) opener.focus();
    settle(result);
  });

  document.body.appendChild(d);
  if (ctx) ctx.paused = true;
  d.showModal();
  pw.focus();
  done.dialog = d;
  return done;
}
