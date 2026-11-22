// A machine that just joined: the Machines table highlights its row for a
// few seconds, and a toast says so when the Add machine dialog is closed.
import { h } from './dom.js';
import { pill } from './status.js';
import { lucide } from './icons/lucide.js';

const until = new Map(); // machine id → ms timestamp

// highlight(id, ms): the row of machine id is highlighted for ms from now.
export function highlight(id, ms) {
  until.set(id, Math.max(until.get(id) || 0, Date.now() + ms));
}

// isHighlighted(id) for the Machines table's row class.
export function isHighlighted(id) {
  const t = until.get(id);
  if (!t) return false;
  if (Date.now() < t) return true;
  until.delete(id);
  return false;
}

const TOAST_MS = 10000;

// toast(name, href): "<name> joined" with View, bottom right, for 10 s.
export function joinedToast(name, href) {
  const close = h('button', { class: 'btn icon', type: 'button', 'aria-label': 'Dismiss', title: 'Dismiss' }, lucide('x'));
  const t = h('div', { class: 'toast', role: 'status', 'aria-live': 'polite' },
    pill('pass', `${name} joined`),
    href ? h('a', { class: 'btn small primary', href }, 'View') : null,
    close);
  const remove = () => t.remove();
  close.addEventListener('click', remove);
  t.addEventListener('click', e => { if (e.target.closest('a')) remove(); });
  document.body.appendChild(t);
  setTimeout(remove, TOAST_MS);
  return t;
}
