// Preserve the reader's place across an auto-refresh re-render, so fresh data
// is always applied and nothing the reader opened is pulled away.
//
//   const state = snapshot(root)   before clearing root
//   restore(root, state)           after the page has rendered again
//
// What survives, matched by a stable key plus its position among elements
// with the same key:
//   - the open InfoTip (data-tip-key), pinned or hovered, re-anchored to the
//     new icon;
//   - open "View data" tables (data-disclosure-key) and their scroll offset;
//   - a focused chart's cursor position (svg.chart[data-chart-key]);
//   - keyboard focus: the element with the same data-key, or failing that the
//     same kind of control with the same text and href.
import { closeInfoTips, openInfoTip } from './infotip.js';

const FOCUSABLE = 'a[href], button, input, select, textarea, [tabindex]';

function nthOf(root, sel, el) {
  return [...root.querySelectorAll(sel)].indexOf(el);
}

function attrSel(name, value) {
  return `[${name}="${CSS.escape(value)}"]`;
}

function focusKey(el) {
  if (el.dataset && el.dataset.key) return { sel: attrSel('data-key', el.dataset.key) };
  const tip = el.closest('[data-tip-key]');
  if (tip && el.classList.contains('infotip-btn')) return { sel: `${attrSel('data-tip-key', tip.dataset.tipKey)} .infotip-btn` };
  const sig = `${el.tagName}|${el.getAttribute('href') || ''}|${(el.textContent || '').trim()}|${el.getAttribute('aria-label') || ''}`;
  return { sig };
}

function findFocus(root, key, n) {
  if (key.sel) return root.querySelectorAll(key.sel)[n] || null;
  const same = [...root.querySelectorAll(FOCUSABLE)].filter(el =>
    `${el.tagName}|${el.getAttribute('href') || ''}|${(el.textContent || '').trim()}|${el.getAttribute('aria-label') || ''}` === key.sig);
  return same[n] || null;
}

export function snapshot(root) {
  const st = { tip: null, disclosures: [], chart: null, focus: null };
  const t = openInfoTip();
  if (t && root.contains(t.wrap)) {
    const key = t.wrap.dataset.tipKey;
    st.tip = { key, n: nthOf(root, attrSel('data-tip-key', key), t.wrap), pinned: t.pinned };
  }
  for (const box of root.querySelectorAll('[data-disclosure-key]')) {
    if (box.hidden) continue;
    const key = box.dataset.disclosureKey;
    st.disclosures.push({ key, n: nthOf(root, attrSel('data-disclosure-key', key), box), scroll: box.scrollTop });
  }
  const a = document.activeElement;
  if (a && a !== document.body && root.contains(a)) {
    if (a.matches('svg.chart[data-chart-key]')) {
      const key = a.dataset.chartKey;
      st.chart = { key, n: nthOf(root, attrSel('data-chart-key', key), a), cursor: a.cursorIndex };
    } else {
      const key = focusKey(a);
      st.focus = { key, n: key.sel ? nthOf(root, key.sel, a) : [...root.querySelectorAll(FOCUSABLE)].filter(el => focusKey(el).sig === key.sig).indexOf(a) };
    }
  }
  closeInfoTips();
  return st;
}

export function restore(root, st) {
  if (!st) return;
  for (const d of st.disclosures) {
    const box = root.querySelectorAll(attrSel('data-disclosure-key', d.key))[d.n];
    if (box && box.show) { box.show(); box.scrollTop = d.scroll; }
  }
  if (st.chart) {
    const svg = root.querySelectorAll(attrSel('data-chart-key', st.chart.key))[st.chart.n];
    if (svg) {
      svg.focus({ preventScroll: true });
      if (typeof st.chart.cursor === 'number' && svg.showPoint) svg.showPoint(st.chart.cursor);
    }
  }
  if (st.focus && st.focus.n >= 0) {
    const el = findFocus(root, st.focus.key, st.focus.n);
    if (el) el.focus({ preventScroll: true });
  }
  if (st.tip && st.tip.n >= 0) {
    const wrap = root.querySelectorAll(attrSel('data-tip-key', st.tip.key))[st.tip.n];
    if (wrap && wrap.reopen) wrap.reopen(st.tip.pinned);
  }
}
