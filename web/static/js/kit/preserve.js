// Preserve the reader's place across an auto-refresh re-render, so fresh data
// is always applied and nothing the reader opened is pulled away.
//
//   const state = snapshot(root)   before clearing root
//   restore(root, state)           after the page has rendered again
//
// Matching is by explicit, stable key only, never by position. A key that is
// missing or no longer unique after the refresh counts as gone.
//   - "View data" tables: data-disclosure-key; restored first (open + scroll
//     offset). Restoring them never moves focus unless the table itself had
//     focus.
//   - A focused chart: data-chart-key; focus and cursor position.
//   - Focus: data-key on the focused element (dataToggle buttons and keyed
//     InfoTip buttons have one).
//   - A pinned InfoTip: data-tip-key, which callers set from the entity's id
//     (tile id, machine id + runner root hash). Hover-opened tips are never
//     restored. A tip without a key is not restored.
// When the focused element is gone, focus moves to the nearest stable heading
// (the section's h2, else the page's h1).
import { closeInfoTips, openInfoTip } from './infotip.js';

function one(root, attr, key) {
  if (!key) return null;
  const all = root.querySelectorAll(`[${attr}="${CSS.escape(key)}"]`);
  return all.length === 1 ? all[0] : null;
}

function headingOf(el) {
  const sec = el.closest('section, .panel, .stat-row');
  const h2 = sec && sec.querySelector('h2');
  return h2 ? { tag: 'H2', text: h2.textContent.trim() } : { tag: 'H1', text: null };
}

function focusHeading(root, hd) {
  const list = [...root.querySelectorAll(hd.tag === 'H2' ? 'h2' : 'h1')];
  const el = (hd.text ? list.find(x => x.textContent.trim() === hd.text) : null) || root.querySelector('h1');
  if (!el) return;
  el.setAttribute('tabindex', '-1');
  el.focus({ preventScroll: true });
}

export function snapshot(root) {
  const st = { tables: [], chart: null, focus: null, tip: null };
  for (const box of root.querySelectorAll('[data-disclosure-key]')) {
    if (!box.hidden) st.tables.push({ key: box.dataset.disclosureKey, scroll: box.scrollTop });
  }
  const a = document.activeElement;
  if (a && a !== document.body && root.contains(a)) {
    const tipWrap = a.closest('[data-tip-key]');
    st.focus = {
      chart: a.matches('svg.chart') ? a.dataset.chartKey || null : null,
      cursor: a.cursorIndex,
      table: a.dataset.disclosureKey || null,
      key: a.dataset.key || (tipWrap && a.classList.contains('infotip-btn') ? `tip:${tipWrap.dataset.tipKey}` : null),
      heading: headingOf(a),
    };
  }
  const t = openInfoTip();
  if (t && t.pinned && root.contains(t.wrap) && t.wrap.dataset.tipKey) st.tip = t.wrap.dataset.tipKey;
  closeInfoTips();
  return st;
}

export function restore(root, st) {
  if (!st) return;
  // 1. Tables: open and scroll; focus only if the table itself had it.
  for (const tb of st.tables) {
    const box = one(root, 'data-disclosure-key', tb.key);
    if (box && box.show) { box.show(); box.scrollTop = tb.scroll; }
  }
  // 2. Focus.
  const f = st.focus;
  if (f) {
    let el = null;
    if (f.chart) el = one(root, 'data-chart-key', f.chart);
    else if (f.table) el = one(root, 'data-disclosure-key', f.table);
    else if (f.key && f.key.startsWith('tip:')) { const w = one(root, 'data-tip-key', f.key.slice(4)); el = w && w.querySelector('.infotip-btn'); }
    else if (f.key) el = one(root, 'data-key', f.key);
    if (el) {
      el.focus({ preventScroll: true });
      if (f.chart && typeof f.cursor === 'number' && el.showPoint) el.showPoint(f.cursor);
    } else {
      focusHeading(root, f.heading);
    }
  }
  // 3. The pinned tip, last, so nothing above closes it.
  if (st.tip) {
    const w = one(root, 'data-tip-key', st.tip);
    if (w && w.reopen) w.reopen(true);
  }
}
