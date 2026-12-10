// Overview Warnings (SPEC.md §7): the attention rows under one heading with
// a count and a severity summary, collapsible, each row dismissible.
//
// A dismissal is kept in this browser (localStorage) by the row's key and its
// signature (`sig`, else its kind). It holds across refreshes while the row
// stays the same. It is dropped, so the row shows again, when:
//   - the row comes back with another signature (worse severity, a new count
//     that matters), or
//   - the row has been absent for GONE_MS on the pages that drew the
//     Overview (resolved): if it comes back later, it shows again.
// A short absence (one failed fetch, a filter switched and back) keeps it.
import { h } from './dom.js';
import { icon } from './status.js';
import { lucide } from './icons/lucide.js';
import * as kit from './kit/index.js';

export const STORE_KEY = 'agentsmith.warnings.v1';
export const GONE_MS = 2 * 60e3;

// Severity words, worst first; kinds come from status.js shapes.
const SEVERITY = [['fail', 'critical', 'critical'], ['warn', 'warning', 'warnings'], ['offline', 'offline', 'offline'], ['queued', 'waiting', 'waiting']];

// Whether the dismissed rows are listed: per page view, never stored.
let showDismissed = false;
// Where focus goes after a click redraws the page: data-keys to try in
// order. The clicked button is often gone (its row moved), and the page's
// own fallback would land on the h1.
let pendingFocus = null;
// Storage off or full: the state lives here until the page reloads.
let mem = null;

function empty() {
  return { dismissed: {}, collapsed: false };
}

const copy = st => JSON.parse(JSON.stringify(st));

export function readState() {
  if (mem) return copy(mem);
  try {
    const raw = JSON.parse(localStorage.getItem(STORE_KEY) || 'null');
    if (!raw || typeof raw !== 'object') return empty();
    const dismissed = raw.dismissed && typeof raw.dismissed === 'object' && !Array.isArray(raw.dismissed) ? raw.dismissed : {};
    return { dismissed, collapsed: raw.collapsed === true };
  } catch {
    return empty();
  }
}

export function writeState(st) {
  try {
    if (!Object.keys(st.dismissed).length && !st.collapsed) localStorage.removeItem(STORE_KEY);
    else localStorage.setItem(STORE_KEY, JSON.stringify(st));
    mem = null; // storage works (again): it is the source of truth
  } catch {
    mem = copy(st); // storage off: kept for this page load
  }
}

// Applies one change to the freshly read state (another tab may have
// changed it since this section was drawn), saves it and redraws.
function change(fn, focus, repaint) {
  const st = readState();
  fn(st);
  writeState(st);
  pendingFocus = focus;
  if (repaint) repaint();
}

// The data-keys to focus after acting on row it in list (in order): the
// next row's control, the previous one's, then the fallbacks.
export function focusAfter(list, it, prefix, ...fallbacks) {
  const i = list.indexOf(it);
  const near = [list[i + 1], list[i - 1]].filter(x => x && x.key && !x.sticky).map(x => `${prefix}${x.key}`);
  return [...near, ...fallbacks];
}

function findKey(node, key) {
  if (node.getAttribute && node.getAttribute('data-key') === key) return node;
  for (const c of node.children || []) {
    const hit = findKey(c, key);
    if (hit) return hit;
  }
  return null;
}

export const sigOf = it => String(it.sig ?? it.kind ?? '');

// Splits the rows into active and dismissed and updates st in place: drops
// dismissals whose row changed or has been gone for GONE_MS. Returns whether
// st changed.
export function reconcile(st, items, now = Date.now()) {
  const byKey = new Map(items.filter(it => it.key).map(it => [it.key, it]));
  let changed = false;
  for (const [key, d] of Object.entries(st.dismissed)) {
    const it = byKey.get(key);
    if (!d || typeof d !== 'object') {
      delete st.dismissed[key]; changed = true;
    } else if (it && sigOf(it) !== d.sig) {
      delete st.dismissed[key]; changed = true;
    } else if (it) {
      if (d.missingSince) { delete d.missingSince; changed = true; }
    } else if (!d.missingSince) {
      d.missingSince = now; changed = true;
    } else if (now - d.missingSince >= GONE_MS) {
      delete st.dismissed[key]; changed = true;
    }
  }
  const active = [], dismissed = [];
  for (const it of items) {
    if (it.key && !it.sticky && st.dismissed[it.key]) dismissed.push(it);
    else active.push(it);
  }
  return { active, dismissed, changed };
}

export function dismiss(st, items, now = Date.now()) {
  for (const it of items) {
    if (!it.key || it.sticky) continue;
    st.dismissed[it.key] = { sig: sigOf(it), at: now };
  }
}

export function restore(st, keys) {
  for (const k of keys) delete st.dismissed[k];
}

// "1 critical · 2 warnings · 1 waiting" for the active rows.
export function severityWords(items) {
  return SEVERITY.map(([kind, one, many]) => {
    const n = items.filter(it => it.kind === kind).length;
    return n ? `${n} ${n > 1 ? many : one}` : null;
  }).filter(Boolean).join(' · ');
}

function edge(items) {
  for (const [kind] of SEVERITY) if (items.some(it => it.kind === kind)) return kind;
  return 'none';
}

function row(it, { dismissed, onDismiss, onRestore }) {
  const what = h('span', { class: 'att-what' }, it.what);
  const label = (what.textContent || '').replace(/\s+/g, ' ').trim() || 'warning';
  let control = null;
  if (dismissed) {
    control = h('button', { type: 'button', class: 'btn small', 'data-key': `warnings:restore:${it.key}`, 'aria-label': `Restore: ${label}`, onclick: () => onRestore(it) }, 'Restore');
  } else if (it.key && !it.sticky) {
    control = h('button', {
      type: 'button', class: 'btn small icon warn-dismiss', 'data-key': `warnings:dismiss:${it.key}`,
      'aria-label': `Dismiss: ${label}`, title: 'Dismiss', onclick: () => onDismiss(it),
    }, lucide('x', { size: 14 }));
  }
  return h('div', { class: ['attention-item', dismissed ? 'dismissed' : null], 'data-scope': it.key },
    h('span', { class: ['att-shape', it.kind] }, icon(it.kind)),
    what,
    it.meta ? h('span', { class: 'att-meta' }, it.meta) : null,
    it.info ? kit.infoTip(it.info, { label: 'Details', key: it.key }) : null,
    h('span', { class: 'spacer' }),
    (it.actions || [it.action]).filter(Boolean).map(a => kit.action(a)),
    control,
    // detail: the plain lines under the row. more: the rest (names, labels,
    // each idle runner's reason) behind a "Why" toggle.
    (it.detail || it.more) && !dismissed ? h('div', { class: 'att-detail', 'data-scope': `${it.key}:why` },
      (it.detail || []).map(l => h('div', null, l)),
      kit.fold({ key: `warn:${it.key}`, label: it.moreLabel || 'Details', about: label, body: (it.more || []).map(l => h('div', null, l)) })) : null);
}

// The Warnings section, or null with nothing active and nothing dismissed.
// repaint redraws the page after a click (ctx.repaint).
export function section(items, { repaint, now = Date.now() } = {}) {
  const st = readState();
  const { active, dismissed, changed } = reconcile(st, items, now);
  if (changed) writeState(st);
  if (!active.length && !dismissed.length) { pendingFocus = null; return null; }
  if (!dismissed.length) showDismissed = false;
  const dismissable = active.filter(it => it.key && !it.sticky);
  const onDismiss = it => change(s => dismiss(s, [it]),
    focusAfter(dismissable, it, 'warnings:dismiss:', 'warnings:toggle', 'warnings:show-dismissed'), repaint);
  const onRestore = it => change(s => restore(s, [it.key]),
    focusAfter(dismissed, it, 'warnings:restore:', 'warnings:show-dismissed', 'warnings:toggle'), repaint);
  const open = !st.collapsed && active.length > 0;
  const summary = severityWords(active);

  const toggle = active.length
    ? h('button', {
      type: 'button', class: 'warnings-toggle', 'data-key': 'warnings:toggle', 'aria-expanded': String(open),
      'aria-controls': open ? 'warnings-rows' : null, onclick: () => change(s => { s.collapsed = open; }, ['warnings:toggle'], repaint),
    }, h('span', { class: ['chev', open ? 'open' : null] }, lucide('chevron-right', { size: 14 })), `Warnings (${active.length})`)
    : h('span', { class: 'warnings-toggle' }, 'Warnings (0)');
  const head = h('div', { class: 'warnings-head' },
    h('h2', null, toggle),
    summary ? h('span', { class: 'warnings-sum', 'data-scope': 'warnings-summary' }, summary) : h('span', { class: 'warnings-sum' }, 'none active'),
    h('span', { class: 'spacer' }),
    dismissed.length ? h('button', {
      type: 'button', class: 'btn small ghost', 'data-key': 'warnings:show-dismissed', 'aria-pressed': String(showDismissed),
      onclick: () => { showDismissed = !showDismissed; if (repaint) repaint(); },
    }, `${dismissed.length} dismissed · ${showDismissed ? 'Hide' : 'Show'}`) : null,
    open && dismissable.length > 1 ? h('button', {
      type: 'button', class: 'btn small ghost', 'data-key': 'warnings:dismiss-all',
      onclick: () => change(s => dismiss(s, dismissable), ['warnings:show-dismissed', 'warnings:toggle'], repaint),
    }, 'Dismiss all') : null);

  const rows = open ? h('div', { id: 'warnings-rows', class: 'warnings-rows' }, active.map(it => row(it, { onDismiss, onRestore }))) : null;
  const gone = showDismissed && dismissed.length
    ? h('div', { class: 'warnings-dismissed', 'data-scope': 'warnings-dismissed', 'aria-label': 'Dismissed warnings', role: 'group' },
      dismissed.map(it => row(it, { dismissed: true, onDismiss, onRestore })),
      dismissed.length > 1 ? h('div', { class: 'warnings-restore-all' }, h('button', {
        type: 'button', class: 'btn small ghost', 'data-key': 'warnings:restore-all',
        onclick: () => { showDismissed = false; change(s => restore(s, dismissed.map(it => it.key)), ['warnings:toggle'], repaint); },
      }, 'Restore all')) : null)
    : null;

  const sec = h('section', { class: ['attention', 'warnings', `edge-${edge(active)}`, open ? null : 'closed'], 'aria-label': 'Warnings', 'data-scope': 'warnings' },
    head, rows, gone);
  if (pendingFocus) {
    const el = pendingFocus.map(k => findKey(sec, k)).find(Boolean);
    pendingFocus = null;
    // After the page has restored its own focus (kit.restore runs right
    // after view()).
    if (el) queueMicrotask(() => { if (el.isConnected) el.focus(); });
  }
  return sec;
}
