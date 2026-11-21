// Platform glyphs for machines. Neutral Lucide shapes, not vendor logos:
// Apple's and Microsoft's trademark guidelines do not let third parties use
// their logos, so macOS is the ⌘ key, Linux a terminal and Windows an app
// window. The glyph always sits next to a machine name or the OS words.
import { h } from '../dom.js';
import { lucide } from './lucide.js';

const GLYPHS = {
  darwin: ['command', 'macOS'],
  linux: ['square-terminal', 'Linux'],
  windows: ['app-window', 'Windows'],
};

// osIcon(os) → the glyph with role=img and an accessible label such as
// "macOS". labelled: false hides it from assistive tech where the same
// words are already visible beside it. Unknown OS → null.
export function osIcon(os, { labelled = true } = {}) {
  const g = GLYPHS[os];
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

export function noteMachines(res) {
  const list = res && Array.isArray(res.items) ? res.items : res ? [res] : [];
  for (const m of list) {
    if (m && m.id && m.host && m.host.os) known.set(m.id, m.host.os);
  }
  return res;
}

export function osOf(machineId) {
  return known.get(machineId) || null;
}
