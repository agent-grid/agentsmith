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
// with the same key gets focus. If a link disappears from a pinned tip,
// focus returns to its button. Otherwise the fallback is the nearest
// heading (the section's h2, else the page's h1).
//
// Also kept: open "View data" tables (data-disclosure-key) with their scroll
// offset, a focused chart's cursor, and a pinned InfoTip (data-tip-key).
// Reopen tables and the pinned tip before restoring focus. Hover-opened
// tips are never restored.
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
  if (t && t.pinned && root.contains(t.wrap) && t.wrap.dataset.tipKey) {
    st.tip = { key: t.wrap.dataset.tipKey, focused: t.wrap.contains(a), scroll: t.wrap.querySelector('.tip-list')?.scrollTop };
  }
  closeInfoTips();
  return st;
}

export function restore(root, st) {
  if (!st) return;
  for (const tb of st.tables) {
    const box = one(root, 'data-disclosure-key', tb.key);
    if (box && box.show) { box.show(); box.scrollTop = tb.scroll; }
  }
  const tip = st.tip && one(root, 'data-tip-key', st.tip.key);
  tip?.reopen(true);
  const list = tip?.querySelector('.tip-list');
  if (list) list.scrollTop = st.tip.scroll ?? 0;
  if (st.focus) {
    // Several tips can link to All machines, and a machine can change lists.
    const scope = st.tip?.focused ? tip : root;
    const el = scope && st.focus.key ? findKey(scope, st.focus.key) : null;
    if (el) {
      el.focus({ preventScroll: true });
      if (list?.contains(el)) el.scrollIntoView({ block: 'nearest' });
      if (typeof st.focus.cursor === 'number' && el.showPoint) el.showPoint(st.focus.cursor);
    } else if (tip && st.tip.focused) {
      tip.querySelector('.infotip-btn').focus({ preventScroll: true });
    } else {
      focusHeading(root, st.focus.heading);
    }
  }
}
