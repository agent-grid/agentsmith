// InfoTip: an info-icon button that opens a small popover with a definition,
// caveat or diagnostic. Definitions live here, never as prose on the page.
//
//   infoTip(content, { label })        → <span class="infotip">
//     content  string | Node | Array<string|Node>; each array item is a line.
//     label    accessible name of the button, e.g. 'About median queue time'
//              (default 'More info').
//   tipFacts([[term, value], …])       → a compact <dl> for use as content,
//                                         e.g. error details or sync stats.
//
// Behaviour: click, Enter or Space toggles it (pinned); pointer hover opens it
// until the pointer leaves. Esc closes it and returns focus to the button;
// focus or a click moving elsewhere closes it; scrolling closes it. One tip is
// open at a time. The popover is position: fixed, so tables and other
// overflow containers do not clip it. The button's aria-describedby points at
// the popover, so screen readers get the text without opening it.
//
// CSP: no inline scripts or handlers; positions are set through the CSSOM
// (el.style.*), which style-src does not restrict.
import { h } from '../dom.js';
import { lucide } from '../icons/lucide.js';

let seq = 0;
let openTip = null; // { close, wrap } of the tip that is open now

function lines(content) {
  if (Array.isArray(content)) return content.map(c => (c instanceof Node ? c : h('p', null, c)));
  return content instanceof Node ? content : h('p', null, content);
}

export function tipFacts(pairs) {
  return h('dl', { class: 'tip-facts' }, pairs.filter(Boolean).flatMap(([k, v]) => [h('dt', null, k), h('dd', null, v)]));
}

export function infoTip(content, { label = 'More info' } = {}) {
  const id = `infotip-${++seq}`;
  const pop = h('div', { class: 'infotip-pop', id, hidden: true }, lines(content));
  const btn = h('button', {
    type: 'button', class: 'infotip-btn', 'aria-label': label,
    'aria-expanded': 'false', 'aria-controls': id, 'aria-describedby': id,
  }, lucide('info'));
  const wrap = h('span', { class: 'infotip' }, btn, pop);
  let pinned = false;

  function place() {
    const r = btn.getBoundingClientRect();
    const vw = document.documentElement.clientWidth;
    const vh = document.documentElement.clientHeight;
    pop.style.left = '0px';
    pop.style.top = '0px';
    const pw = pop.offsetWidth, ph = pop.offsetHeight;
    let left = Math.min(Math.max(8, r.left - 8), vw - pw - 8);
    let top = r.bottom + 6;
    if (top + ph > vh - 8 && r.top - ph - 6 > 8) top = r.top - ph - 6;
    pop.style.left = `${Math.max(8, left)}px`;
    pop.style.top = `${top}px`;
  }

  function onDocDown(e) { if (!wrap.contains(e.target)) close(); }
  function onScroll(e) { if (!pop.contains(e.target)) close(); }

  function open(pin) {
    pinned = pinned || pin;
    if (!pop.hidden) return;
    if (openTip) openTip.close();
    pop.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    wrap.classList.add('open');
    place();
    openTip = { close, wrap };
    document.addEventListener('pointerdown', onDocDown, true);
    window.addEventListener('scroll', onScroll, true);
    window.addEventListener('resize', close);
  }

  function close() {
    pinned = false;
    if (pop.hidden) return;
    pop.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    wrap.classList.remove('open');
    if (openTip && openTip.close === close) openTip = null;
    document.removeEventListener('pointerdown', onDocDown, true);
    window.removeEventListener('scroll', onScroll, true);
    window.removeEventListener('resize', close);
  }

  btn.addEventListener('click', () => {
    if (!pop.hidden && pinned) close(); else open(true);
  });
  wrap.addEventListener('mouseenter', e => { if (e.pointerType !== 'touch') open(false); });
  wrap.addEventListener('mouseleave', () => { if (!pinned) close(); });
  wrap.addEventListener('keydown', e => {
    if (e.key === 'Escape' && !pop.hidden) {
      e.stopPropagation();
      close();
      btn.focus();
    }
  });
  wrap.addEventListener('focusout', e => {
    if (!e.relatedTarget || !wrap.contains(e.relatedTarget)) close();
  });
  return wrap;
}

// Close whatever tip is open (e.g. before a page re-render).
export function closeInfoTips() {
  if (openTip) openTip.close();
}

// True while a tip is open and still on the page; the auto-refresh waits so a
// definition is not pulled away mid-read.
export function infoTipOpen() {
  if (openTip && !openTip.wrap.isConnected) openTip.close();
  return !!openTip;
}
