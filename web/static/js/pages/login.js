// Login: one admin password. Holds no data.
import { h } from '../dom.js';
import { api } from '../api.js';
import { wordmark } from '../theme.js';
import { withIcon } from '../icons/lucide.js';
import * as kit from '../kit/index.js';

export const refreshMs = 0;
export const title = () => 'Sign in';

export async function load() {
  return null;
}

function nextRoute(ctx) {
  const n = ctx.query.get('next') || '';
  // Only internal routes.
  return /^\/[a-z]/.test(n) ? `#${n}` : '#/overview';
}

export function view(ctx) {
  const main = ctx.main;
  const pw = h('input', { type: 'password', id: 'pw', autocomplete: 'current-password', required: true, autofocus: true });
  const msg = h('div', { class: 'msg', role: 'alert' });
  const btn = h('button', { class: 'btn primary', type: 'submit', style: 'width:100%;margin-top:4px' }, withIcon('log-in', 'Sign in'));
  // Recovery lives behind the info button: the form shows only the task.
  const reset = kit.infoTip([
    h('p', null, 'Reset it on the server: ', h('code', null, 'agentsmith server passwd')),
    h('p', null, 'Printed once by ', h('code', null, 'agentsmith server init'), '.'),
  ], { label: 'Reset password' });
  const form = h('form', { class: 'login', 'aria-labelledby': 'login-title' },
    h('div', { class: 'brand' }, wordmark()),
    h('h1', { id: 'login-title' }, 'Sign in'),
    h('div', { class: 'field' },
      h('div', { class: 'login-label' }, h('label', { for: 'pw' }, 'Admin password'), reset),
      pw),
    btn, msg,
    api.mode ? h('p', { class: 'small faint', style: 'margin:10px 0 0' }, 'Mock mode: any password works except "wrong".') : null);
  form.addEventListener('submit', async e => {
    e.preventDefault();
    if (!pw.value) { msg.className = 'msg err'; msg.textContent = 'Enter the password.'; return; }
    btn.disabled = true;
    msg.textContent = '';
    try {
      await api.login(pw.value);
      pw.value = '';
      location.hash = nextRoute(ctx);
    } catch (err) {
      msg.className = 'msg err';
      msg.textContent = err.status === 429 ? 'Too many attempts. Wait a few minutes and try again.' : err.message;
      btn.disabled = false;
      pw.select();
    }
  });
  main.appendChild(form);
  pw.focus();
}
