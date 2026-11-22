// Copy controls (SPEC §7): one icon button that never changes size.
//
//   copyButton({ text, label, target, hint }) → <button class="copy-btn">
//     text    the string to copy, or a function returning it
//     label   accessible name, e.g. 'Copy command'
//     target  element whose text is selected when copying is impossible
//     hint    element shown ("Selected: press ⌘C or Ctrl+C") in that case
//     inline  true beside text in a row, instead of in a box's corner
//   On success the icon becomes a check with a "Copied" tooltip for 2 s.
//
//   commandBox({ text, label, id, title }) → <div class="copybox">
//     An optional title, then the text on one line that scrolls sideways
//     (a fade marks the side with more) and the copy button in its own
//     fixed column, the selection hint under it, and a live region that
//     announces "Copied".
import { h } from '../dom.js';
import { lucide } from '../icons/lucide.js';
import { copyText } from '../copy.js';

const COPIED_MS = 2000;

function selectText(el) {
  const r = document.createRange();
  r.selectNodeContents(el);
  const s = window.getSelection();
  s.removeAllRanges();
  s.addRange(r);
}

export function copyButton({ text, label = 'Copy', target, hint, inline = false, live } = {}) {
  const b = h('button', { class: ['copy-btn', inline ? 'inline' : null], type: 'button', 'aria-label': label, title: label }, lucide('copy'));
  let t = null;
  b.addEventListener('click', async () => {
    const value = typeof text === 'function' ? text() : text;
    const how = await copyText(value, { container: b.closest('dialog') || undefined });
    clearTimeout(t);
    if (how) {
      if (hint) hint.classList.add('hidden');
      b.replaceChildren(lucide('check'));
      b.classList.add('copied');
      b.title = 'Copied';
      if (live) live.textContent = 'Copied';
      t = setTimeout(() => {
        b.replaceChildren(lucide('copy'));
        b.classList.remove('copied');
        b.title = label;
        if (live) live.textContent = '';
      }, COPIED_MS);
      return;
    }
    // Neither the clipboard API nor execCommand: select it for the user.
    if (target) selectText(target);
    if (hint) hint.classList.remove('hidden');
  });
  return b;
}

// The fade on a side of the text means there is more to scroll to.
function watchOverflow(pre, frame) {
  const update = () => {
    const more = pre.scrollWidth - pre.clientWidth > 1;
    frame.classList.toggle('more-right', more && pre.scrollLeft + pre.clientWidth < pre.scrollWidth - 1);
    frame.classList.toggle('more-left', more && pre.scrollLeft > 1);
  };
  pre.addEventListener('scroll', update, { passive: true });
  if (typeof ResizeObserver === 'function') new ResizeObserver(update).observe(pre);
  requestAnimationFrame(update);
}

export function commandBox({ text, label = 'Copy command', id, title } = {}) {
  const pre = h('pre', { class: 'mono copybox-text', id: id || null, tabindex: '0' }, text);
  const hint = h('div', { class: 'small muted copybox-hint hidden', role: 'status' }, 'Selected: press ⌘C or Ctrl+C');
  const live = h('span', { class: 'vh', role: 'status', 'aria-live': 'polite' });
  const btn = copyButton({ text, label, target: pre, hint, live });
  if (id) btn.setAttribute('aria-describedby', id);
  const scroller = h('div', { class: 'copybox-scroll' }, pre);
  const frame = h('div', { class: 'copybox-frame' }, scroller, btn);
  watchOverflow(pre, scroller);
  return h('div', { class: 'copybox' }, title ? h('div', { class: 'copybox-title' }, title) : null, frame, hint, live);
}
