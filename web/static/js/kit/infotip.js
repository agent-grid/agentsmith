// InfoTip: an info-icon button that opens a small popover with a definition,
// caveat or diagnostic. Definitions live here, never as prose on the page.
//
//   infoTip(content, { label, key, face }) → <span class="infotip">
//     content  string | Node | Array<string|Node>; each array item is a line.
//     label    accessible name of the button, e.g. 'About median queue time'
//              (default 'More info').
//     key      stable id of the thing the tip describes (tile id, machine id
//              + runner root hash). Only keyed tips that were pinned open
//              (click/keyboard) are re-opened after a refresh; see
//              kit/preserve.js. No key: never restored.
//     face     what the button shows in place of the icon: a count that
//              opens its list. label is still its whole name.
//   tip.update(content)                → replace the text in place (the
//                                         button keeps focus and open state).
//   tipFacts([[term, value], …])       → a compact <dl> for use as content,
//                                         e.g. error details or sync stats.
//
// Behaviour: click, Enter or Space toggles it (pinned); pointer hover opens it
// and it closes shortly after the pointer leaves both the icon and the
// popover, so the pointer can travel into the text. Esc closes the open tip
// from anywhere (focus returns to its button when focus was inside it); focus
// or a click moving elsewhere closes it; scrolling anything that moves the
// icon closes it (an unrelated table scrolling does not). One tip is open
// at a time. The popover is position: fixed, so tables and other overflow
// containers do not clip it. The button's aria-describedby points at the
// popover, so screen readers get the text without opening it.
//
// CSP: no inline scripts or handlers; positions are set through the CSSOM
// (el.style.*), which style-src does not restrict.
import { h } from '../dom.js';
import { lucide } from '../icons/lucide.js';

// Hover-opened tips wait this long after the pointer leaves before closing.
const HOVER_CLOSE_MS = 250;

let seq = 0;
let openTip = null; // { close, wrap, pinned() } of the tip that is open now

function lines(content) {
  if (Array.isArray(content)) return content.map(c => (c instanceof Node ? c : h('p', null, c)));
  return content instanceof Node ? content : h('p', null, content);
}

export function tipFacts(pairs) {
  return h('dl', { class: 'tip-facts' }, pairs.filter(Boolean).flatMap(([k, v]) => [h('dt', null, k), h('dd', null, v)]));
}

export function infoTip(content, { label = 'More info', key, face } = {}) {
  const id = `infotip-${++seq}`;
  const pop = h('div', { class: 'infotip-pop', id, hidden: true }, lines(content));
  const btn = h('button', {
    type: 'button', class: ['infotip-btn', face ? 'text' : null], 'aria-label': label,
    'aria-expanded': 'false', 'aria-controls': id, 'aria-describedby': id,
  }, face || lucide('info'));
  const wrap = h('span', { class: 'infotip', 'data-tip-key': key || null }, btn, pop);
  let pinned = false;
  let leaveT = null;
  // After a click or Esc closes the tip, hover may not reopen it until the
  // pointer leaves the icon and comes back.
  let hoverBlocked = false;

  function place() {
    const r = btn.getBoundingClientRect();
    const vw = document.documentElement.clientWidth;
    const vh = document.documentElement.clientHeight;
    pop.style.left = '0px';
    pop.style.top = '0px';
    const pw = pop.offsetWidth, ph = pop.offsetHeight;
    const left = Math.min(Math.max(8, r.left - 8), vw - pw - 8);
    let top = r.bottom + 6;
    const up = top + ph > vh - 8 && r.top - ph - 6 > 8;
    if (up) top = r.top - ph - 6;
    pop.classList.toggle('up', up);
    pop.style.left = `${Math.max(8, left)}px`;
    pop.style.top = `${top}px`;
  }

  function onDocDown(e) { if (!wrap.contains(e.target)) close(); }
  function onScroll(e) {
    const t = e.target;
    if (t === document || t === document.documentElement || (t instanceof Node && t.contains(wrap) && !pop.contains(t))) close();
  }
  function onDocKey(e) {
    if (e.key !== 'Escape') return;
    const hadFocus = wrap.contains(document.activeElement);
    if (wrap.matches(':hover')) hoverBlocked = true;
    close();
    if (hadFocus) btn.focus();
  }

  function open(pin) {
    clearTimeout(leaveT);
    pinned = pinned || pin;
    if (!pop.hidden) return;
    if (openTip) openTip.close();
    pop.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    wrap.classList.add('open');
    place();
    openTip = { close, wrap, pinned: () => pinned };
    document.addEventListener('pointerdown', onDocDown, true);
    document.addEventListener('keydown', onDocKey, true);
    window.addEventListener('scroll', onScroll, true);
    window.addEventListener('resize', close);
  }

  function close() {
    clearTimeout(leaveT);
    pinned = false;
    if (pop.hidden) return;
    pop.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    wrap.classList.remove('open');
    if (openTip && openTip.close === close) openTip = null;
    document.removeEventListener('pointerdown', onDocDown, true);
    document.removeEventListener('keydown', onDocKey, true);
    window.removeEventListener('scroll', onScroll, true);
    window.removeEventListener('resize', close);
  }

  btn.addEventListener('click', () => {
    if (!pop.hidden && pinned) { hoverBlocked = true; close(); } else open(true);
  });
  // The popover is inside wrap in the DOM, so entering it counts as staying;
  // the short delay covers the gap between the icon and the popover (CSS
  // also bridges it with a transparent strip).
  // Hover opens on real pointer movement, not pointerenter: after a refresh
  // the browser fires enter events on the new icon under a still pointer,
  // and a hover tip must not come back by itself.
  wrap.addEventListener('pointermove', e => {
    if (!pop.hidden) clearTimeout(leaveT);
    else if (e.pointerType !== 'touch' && !hoverBlocked) open(false);
  });
  wrap.addEventListener('pointerleave', () => {
    hoverBlocked = false;
    if (pinned) return;
    clearTimeout(leaveT);
    leaveT = setTimeout(() => { if (!pinned) close(); }, HOVER_CLOSE_MS);
  });
  wrap.addEventListener('focusout', e => {
    if (!e.relatedTarget || !wrap.contains(e.relatedTarget)) close();
  });
  wrap.update = c => {
    while (pop.firstChild) pop.removeChild(pop.firstChild);
    const l = lines(c);
    if (Array.isArray(l)) pop.append(...l); else pop.append(l);
    if (!pop.hidden) place();
  };
  // Used by kit/preserve.js to re-open this tip after a page re-render.
  wrap.reopen = pin => open(pin);
  return wrap;
}

// Close whatever tip is open (e.g. before a page re-render).
export function closeInfoTips() {
  if (openTip) openTip.close();
}

// The open tip, for kit/preserve.js: { wrap, pinned } or null.
export function openInfoTip() {
  if (openTip && !openTip.wrap.isConnected) openTip.close();
  return openTip ? { wrap: openTip.wrap, pinned: openTip.pinned() } : null;
}
