import { h, s } from '/js/dom.js';
import { lucide as icon } from '/js/icons/lucide.js';

export { h, s, icon };
export const div = (cls, ...children) => h('div', { class: cls }, children);
export const muted = (...children) => h('span', { class: 'muted' }, children);
export const mono = value => h('span', { class: 'mono' }, value ?? '—');
export const tag = value => h('span', { class: 'badge' }, value);
export const link = (text, href, cls) => h('a', { href, class: cls }, text);
export const actions = (...items) => div('actions', items);
export const button = (text, onclick, cls = '', glyph) =>
  h('button', { type: 'button', class: cls, onclick }, glyph && icon(glyph), text);
export const submit = (text, cls = 'primary') => h('button', { type: 'submit', class: cls }, text);
export const field = (label, input, hint) =>
  h('label', { class: 'field' }, label, input, hint && muted(hint));
export const secretField = () => h('input', {
  type: 'password', required: true, autocomplete: 'off', spellcheck: 'false', autocapitalize: 'none',
});
export const form = (onSubmit, ...children) => h('form', {
  onsubmit(event) {
    event.preventDefault();
    onSubmit();
  },
}, children);
export const row = (title, description, ...controls) =>
  div('item', div('grow', h('strong', {}, title), description && div('muted', description)), actions(controls));
export const section = (title, ...children) =>
  h('section', { class: 'panel' }, h('h2', {}, title), ...children);
export const panel = (...children) => div('pad stack', children);
export const empty = (title, detail, ...controls) =>
  div('empty', h('strong', {}, title), div('muted', detail), controls.length && controls.some(Boolean) ? actions(controls) : null);
export const alert = (text, ...controls) =>
  h('div', { class: 'attention', role: 'alert' }, icon('circle-alert'), div('grow', text),
    controls.length > 1 ? actions(controls) : controls);
export const stat = (label, value, sub) =>
  div('stat', muted(label), div('figure', value), div('sub', sub));
export const status = (label, tone = 'offline') =>
  h('span', { class: 'state ' + tone }, tone === 'warn' ? icon('circle-alert') : h('i', { 'aria-hidden': 'true' }), label);

// Disabling a focused control or making its container inert can move focus
// to the body. Don't undo an intentional move while waiting on a request.
export function rememberFocus(scope) {
  const trigger = document.activeElement;
  return () => {
    if (document.activeElement === document.body && trigger?.isConnected && scope.contains(trigger)) {
      trigger.focus({ preventScroll: true });
    }
  };
}
export const count = (n, unit) => n + ' ' + unit + (n === 1 ? '' : 's');
export const now = () => Math.floor(Date.now() / 1000);
export const validVersion = value => typeof value === 'string' && value.trim().length > 0;

export function duration(seconds) {
  if (!Number.isFinite(seconds) || seconds < 0) return '—';
  const pad = n => String(n % 60).padStart(2, '0');
  if (seconds < 60) return seconds + 's';
  if (seconds < 3600) return Math.floor(seconds / 60) + 'm ' + pad(seconds) + 's';
  return Math.floor(seconds / 3600) + 'h ' + pad(Math.floor(seconds / 60)) + 'm';
}

const stamp = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' });
export const date = at => at > 0 ? stamp.format(at * 1000) : '—';
export function ago(at, asOf = now()) {
  if (!(at > 0)) return muted('Never');
  const elapsed = asOf - at;
  const text = elapsed < -60 || elapsed >= 86400 ? date(at) :
    elapsed < 5 ? 'Just now' : duration(elapsed) + ' ago';
  return h('time', { title: date(at), datetime: new Date(at * 1000).toISOString() }, text);
}

// Keep native headers and add visible field names to narrow, stacked rows.
export function table(name, columns, rows) {
  return h('table', { 'aria-label': name, role: 'table' },
    h('thead', { role: 'rowgroup' }, h('tr', { role: 'row' },
      columns.map(col => h('th', { scope: 'col', role: 'columnheader' }, col)))),
    h('tbody', { role: 'rowgroup' }, rows.map(cells =>
      h('tr', { role: 'row' }, cells.map((content, i) =>
        h('td', { role: 'cell', 'data-label': columns[i] }, div('value', content)))))));
}

export function select(label, options, selected, change) {
  return h('select', { 'aria-label': label, onchange: event => change(event.target.value) },
    options.map(([value, text]) => h('option', { value, selected: selected === value }, text)));
}

export function copyBox(value, name = 'Copy') {
  const result = h('span', { role: 'status', class: 'muted' });
  // Keep each command flag together without changing the copied text.
  const parts = value.split(/(\B--[a-z]+(?=\s))/g).map((part, i) =>
    i % 2 ? h('span', { class: 'flag' }, part) : part);
  return div('copy', h('code', {}, parts), actions(button(name, async () => {
    try {
      await navigator.clipboard.writeText(value);
      result.textContent = 'Copied';
    } catch {
      result.textContent = 'Select the text and copy it manually.';
    }
  }, '', 'copy'), result));
}

let noticeTimer;
export function notify(message) {
  clearTimeout(noticeTimer);
  const notice = document.getElementById('notice');
  // Keep feedback in the page flow, clear of data and controls.
  if (message) document.querySelector('main header')?.after(notice);
  else document.body.append(notice);
  notice.textContent = message;
  if (message) noticeTimer = setTimeout(() => { notice.textContent = ''; }, 5000);
}

export function closeDialog() {
  document.querySelector('dialog[open]')?.close();
}

export function dialog(title, ...children) {
  closeDialog();
  const dlg = h('dialog', { 'aria-labelledby': 'dialog-title', onclose: () => dlg.remove() },
    div('item', h('h2', { id: 'dialog-title', class: 'grow' }, title),
      h('button', { 'aria-label': 'Close', type: 'button', onclick: closeDialog }, icon('x'))),
    panel(children, h('div', { class: 'problem', 'aria-live': 'assertive' })));
  document.body.append(dlg);
  dlg.showModal();
  return dlg;
}

export function confirmAction(label, detail, action, requireText) {
  const input = requireText && h('input', { required: true, autocomplete: 'off', spellcheck: 'false' });
  const proceed = submit(label, 'danger');
  if (input) {
    proceed.disabled = true;
    input.oninput = () => { proceed.disabled = input.value !== requireText; };
  }
  dialog(label + '?', detail, form(() => {
    if (!input || input.value === requireText) action();
  }, input && field(h('span', {}, 'Type ', h('code', {}, requireText), ' to confirm'), input),
  actions(button('Cancel', closeDialog), proceed)));
}

// The API sends machine-readable codes. Never echo provider errors, request data or URLs.
const errors = {
  last_provider: 'Link another sign-in method before removing this one.',
  identity_in_use: 'This sign-in method is already linked to an account.',
  already_member: 'You already have access to this workspace.',
  invalid_code: 'This code is invalid or has expired. Request a new one.',
  invalid_invite: 'This invitation is no longer valid. Ask the owner for a new one.',
  expired: 'This request expired. Start again with a new code.',
  denied: 'Approval was denied. Start again to retry.',
  invalid_name: 'Choose a different workspace name. Use up to 80 printable characters and leave out credentials, tokens and keys. ' +
    'To protect secrets, Cloud also blocks runs of 43 or more letters, digits, underscores or dashes.',
  device_limit: 'Device limit reached. Remove a device before trying to pair another.',
};

export const sessionEnded = error =>
  error.status === 401 || (error.status === 403 && error.code === 'account_denied');

// Only an explicit rejection rules out a commit. This includes treating
// unreadable success responses and gateway timeouts as uncertain.
export const uncertain = error =>
  !(error.status >= 400 && error.status < 500 && error.status !== 408);

export class APIError extends Error {
  constructor(status, code, retryAfter) {
    const message = Object.hasOwn(errors, code) ? errors[code] : ({
      400: 'Check the details and try again. Codes must be unused and unexpired.',
      401: 'Your session ended. Sign in again.',
      403: 'Access denied. Check your workspace and permissions.',
      404: 'This item is no longer available. Refresh and try again.',
      409: 'This request conflicts with a recent change. Refresh and try again.',
      410: 'This request has expired. Start again.',
      429: 'Too many requests. Wait a moment and try again.',
      502: 'The provider is unavailable. Try again later.',
      503: 'The service is temporarily unavailable. Try again later.',
    })[status];
    super(message || 'Could not complete the request. Check your connection and try again.');
    this.status = status;
    this.code = code;
    if (status === 429 && /^[1-9]\d{0,4}$/.test(retryAfter)) this.retryAfter = Number(retryAfter);
  }
}

export async function api(path, method = 'GET', body = {}, signal, expectedAccount) {
  const options = { method, signal, credentials: 'same-origin', redirect: 'error', cache: 'no-store' };
  if (method !== 'GET') {
    options.headers = { 'Content-Type': 'application/json' };
    options.body = JSON.stringify(body);
  }
  if (expectedAccount) {
    options.headers ||= {};
    options.headers['X-Cloud-Account'] = expectedAccount;
  }
  let response;
  try {
    response = await fetch('/api/' + path, options);
    // Keep the original history bytes for the offline reader. In particular,
    // don't round large IDs or increase the file size through pretty printing.
    if (response.ok && path.endsWith('/export')) return await response.blob();
    const data = response.status === 204 ? {} : await response.json();
    if (response.ok && data && typeof data === 'object' && !Array.isArray(data)) return data;
    throw new APIError(response.status, data?.error, response.headers.get('Retry-After'));
  } catch (error) {
    if (error instanceof APIError || signal?.aborted) throw error;
    throw new APIError(response?.status, undefined, response?.headers.get('Retry-After'));
  }
}

export function problem(where, error, retry, scroll = true) {
  const message = error instanceof APIError ? error.message : 'Could not display this view. Try again.';
  const el = alert(message, retry && button('Retry', retry));
  where.replaceChildren(el);
  if (scroll) el.scrollIntoView({ block: 'nearest' });
}
