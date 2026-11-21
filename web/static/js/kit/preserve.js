// Preserve the reader's place across an auto-refresh re-render, so fresh data
// is always applied and nothing the reader opened is pulled away.
//
//   const state = snapshot(root)   before clearing root
//   restore(root, state)           after the page has rendered again
//   keyOf(el)                      the stable key of a focusable element
//
// Every focusable element has a stable key, derived automatically:
//   - its own data-key when a helper set one (window buttons: window:<w>,
//     View data toggles);
//   - otherwise its scope plus what it is. The scope is the nearest
//     [data-scope] ancestor, which the shared helpers stamp: stat tiles
//     (tile:<id>), tile rows, attention rows (machine:<id>, runner:<machine
//     id>:<root hash>, queue, …), table rows (job:<id>), panels
//     (panel:<title>) and the page header. What it is: a link's href, an
//     input's name, a chart's data-chart-key, a View data table's key, an
//     InfoTip's key, or a button's accessible name.
// Matching uses only that key, never position: after the refresh the element
// with the same key gets focus. If no single element has it, focus moves to
// the nearest heading (the section's h2, else the page's h1; pageHead
// always renders an h1).
//
// Also kept: open "View data" tables (data-disclosure-key) with their scroll
// offset, a focused chart's cursor, and a pinned InfoTip (data-tip-key).
// Restore order: tables, focus, then the pinned tip. Hover-opened tips are
// never restored.
import { closeInfoTips, openInfoTip } from './infotip.js';

const FOCUSABLE = 'a[href], button, input, select, textarea, [tabindex]';

export function keyOf(el) {
  if (el.dataset && el.dataset.key) return el.dataset.key;
  const scopeEl = el.closest('[data-scope]');
  const scope = scopeEl ? scopeEl.dataset.scope : '';
  let what;
  if (el.matches('svg.chart')) what = `chart:${el.dataset.chartKey || ''}`;
  else if (el.dataset.disclosureKey) what = `table:${el.dataset.disclosureKey}`;
  else if (el.classList.contains('infotip-btn') && el.closest('[data-tip-key]')) what = `tip:${el.closest('[data-tip-key]').dataset.tipKey}`;
  else if (el.tagName === 'A') what = `a:${el.getAttribute('href')}`;
  else if (/^(INPUT|SELECT|TEXTAREA)$/.test(el.tagName)) what = `${el.tagName}:${el.name || el.id || el.getAttribute('aria-label') || ''}`;
  else what = `${el.tagName}:${el.getAttribute('aria-label') || (el.textContent || '').trim()}`;
  return `${scope}|${what}`;
}

function findKey(root, key) {
  const hits = [...root.querySelectorAll(FOCUSABLE)].filter(el => keyOf(el) === key);
  return hits.length === 1 ? hits[0] : null;
}

function one(root, attr, key) {
  if (!key) return null;
  const all = root.querySelectorAll(`[${attr}="${CSS.escape(key)}"]`);
  return all.length === 1 ? all[0] : null;
}

function headingOf(el) {
  const sec = el.closest('section, .panel, .stat-row');
  const h2 = sec && sec.querySelector('h2');
  return h2 ? h2.textContent.trim() : null;
}

function focusHeading(root, text) {
  const el = (text ? [...root.querySelectorAll('h2')].find(x => x.textContent.trim() === text) : null) || root.querySelector('h1');
  if (!el) return;
  el.setAttribute('tabindex', '-1');
  el.focus({ preventScroll: true });
}

export function snapshot(root) {
  const st = { tables: [], focus: null, tip: null };
  for (const box of root.querySelectorAll('[data-disclosure-key]')) {
    if (!box.hidden) st.tables.push({ key: box.dataset.disclosureKey, scroll: box.scrollTop });
  }
  const a = document.activeElement;
  if (a && a !== document.body && root.contains(a)) {
    // A heading that took focus as a fallback keeps it.
    st.focus = a.matches('h1, h2')
      ? { key: null, heading: a.tagName === 'H2' ? a.textContent.trim() : null }
      : { key: keyOf(a), cursor: a.cursorIndex, heading: headingOf(a) };
  }
  const t = openInfoTip();
  if (t && t.pinned && root.contains(t.wrap) && t.wrap.dataset.tipKey) st.tip = t.wrap.dataset.tipKey;
  closeInfoTips();
  return st;
}

export function restore(root, st) {
  if (!st) return;
  for (const tb of st.tables) {
    const box = one(root, 'data-disclosure-key', tb.key);
    if (box && box.show) { box.show(); box.scrollTop = tb.scroll; }
  }
  if (st.focus) {
    const el = st.focus.key ? findKey(root, st.focus.key) : null;
    if (el) {
      el.focus({ preventScroll: true });
      if (typeof st.focus.cursor === 'number' && el.showPoint) el.showPoint(st.focus.cursor);
    } else {
      focusHeading(root, st.focus.heading);
    }
  }
  if (st.tip) {
    const w = one(root, 'data-tip-key', st.tip);
    if (w && w.reopen) w.reopen(true);
  }
}
