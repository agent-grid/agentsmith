// Login: one admin password. Holds no data.
import { h } from '../dom.js';
import { api } from '../api.js';
import { wordmark } from '../theme.js';
import { withIcon } from '../icons/lucide.js';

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
  const form = h('form', { class: 'login' },
    h('div', { class: 'brand' }, wordmark()),
    h('div', { class: 'field' }, h('label', { for: 'pw' }, 'Admin password'), pw,
      h('div', { class: 'help' }, 'Printed once by agentsmith server init. Reset it with agentsmith server passwd.')),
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
