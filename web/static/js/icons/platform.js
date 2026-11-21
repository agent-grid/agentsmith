// Platform glyphs for machines. Neutral Lucide shapes, not vendor logos:
// Apple's and Microsoft's trademark guidelines do not let third parties use
// their logos, so macOS is the ⌘ key, Linux a terminal and Windows an app
// window. The glyph always sits next to a machine name or the OS words.
import { h } from '../dom.js';
import { lucide } from './lucide.js';

// A Map, not an object: an OS string such as "constructor" must not find an
// inherited property. The agent reports any short string.
const GLYPHS = new Map([
  ['darwin', ['command', 'macOS']],
  ['linux', ['square-terminal', 'Linux']],
  ['windows', ['app-window', 'Windows']],
]);

// osIcon(os) → the glyph with role=img and an accessible label such as
// "macOS". labelled: false hides it from assistive tech where the same
// words are already visible beside it. Unknown or missing OS → null (no
// glyph; the OS words, where shown, still say what it is).
export function osIcon(os, { labelled = true } = {}) {
  const g = typeof os === 'string' ? GLYPHS.get(os) : undefined;
  if (!g) return null;
  const svg = lucide(g[0]);
  svg.classList.add('os-ico');
  if (labelled) {
    svg.removeAttribute('aria-hidden');
    svg.setAttribute('role', 'img');
    svg.setAttribute('aria-label', g[1]);
  }
  return h('span', { class: 'os', title: g[1] }, svg);
}

// Machine id → OS, filled from every machines/machine response the API
// client sees, so job "Ran on" cells and repo splits can show the glyph
// without a contract change.
const known = new Map();
const FRESH_MS = 5 * 60 * 1000;
let listedAt = 0;
let inflight = null;

export function noteMachines(res) {
  const isList = !!res && Array.isArray(res.items);
  const list = isList ? res.items : res ? [res] : [];
  for (const m of list) {
    if (m && m.id && m.host && typeof m.host.os === 'string') known.set(m.id, m.host.os);
  }
  if (isList) listedAt = Date.now();
  return res;
}

export function osOf(machineId) {
  return known.get(machineId) || null;
}

// Fill the cache without blocking a page: at most one request in flight,
// none while a list seen in the last 5 minutes is fresh. Never rejects.
export function ensureMachines(fetchList) {
  if (Date.now() - listedAt < FRESH_MS) return Promise.resolve();
  if (!inflight) {
    inflight = Promise.resolve().then(fetchList).then(() => {}, () => {}).finally(() => { inflight = null; });
  }
  return inflight;
}

// A glyph for a machine now if its OS is known, else an empty placeholder
// that fillOsSlots replaces once the cache has it.
export function osSlot(machineId) {
  return osIcon(osOf(machineId)) || h('span', { 'data-os-for': machineId });
}

export function fillOsSlots(root) {
  for (const el of root.querySelectorAll('[data-os-for]')) {
    const icon = osIcon(osOf(el.getAttribute('data-os-for')));
    if (icon) el.replaceWith(icon);
  }
}
