// Theme and wordmark. The preference is light, dark or system (the default);
// system follows prefers-color-scheme live. The choice persists in
// localStorage. With no data-theme attribute, brand/tokens.css follows the OS
// on its own, so the default needs no script before first paint. The
// wordmark is the brand file, never retyped, and swaps with the effective
// theme.
import { h } from './dom.js';
import { lucide } from './icons/lucide.js';

const THEME_KEY = 'agentsmith.theme';
export const PREFS = ['light', 'dark', 'system'];
const dark = window.matchMedia ? window.matchMedia('(prefers-color-scheme: dark)') : null;

let pref = 'system';
try {
  const saved = localStorage.getItem(THEME_KEY);
  if (PREFS.includes(saved)) pref = saved;
} catch { /* ignore */ }

// The stored preference: light | dark | system.
export function themePref() {
  return pref;
}

// The theme in effect now: light | dark.
export function theme() {
  if (pref !== 'system') return pref;
  return dark && dark.matches ? 'dark' : 'light';
}

function apply() {
  const root = document.documentElement;
  if (pref === 'system') root.removeAttribute('data-theme');
  else root.setAttribute('data-theme', pref);
  for (const img of document.querySelectorAll('img[data-wordmark]')) img.setAttribute('src', wordmarkSrc());
  for (const fn of listeners) fn();
}

const listeners = new Set();

export function setThemePref(p) {
  if (!PREFS.includes(p)) return;
  pref = p;
  try { localStorage.setItem(THEME_KEY, p); } catch { /* ignore */ }
  apply();
}

if (dark) {
  const onOS = () => { if (pref === 'system') apply(); };
  if (dark.addEventListener) dark.addEventListener('change', onOS);
  else if (dark.addListener) dark.addListener(onOS);
}
apply();

function wordmarkSrc() {
  return theme() === 'dark' ? 'brand/wordmark-compact-dark.svg' : 'brand/wordmark-compact-light.svg';
}
export function wordmark() {
  return h('img', { src: wordmarkSrc(), alt: 'Agent Smith', 'data-wordmark': '1' });
}

// Segmented light / dark / system switch: a radio group of icon buttons.
// Arrow keys move and select; Tab enters at the checked option.
const OPTS = [
  ['light', 'sun', 'Light'],
  ['dark', 'moon', 'Dark'],
  ['system', 'monitor', 'System'],
];
export function themeSwitch() {
  const btns = OPTS.map(([p, ico, label]) => h('button', {
    type: 'button', role: 'radio', 'data-pref': p,
    'aria-label': `${label} theme`, title: p === 'system' ? 'System theme (follows your OS)' : `${label} theme`,
  }, lucide(ico)));
  const group = h('div', { class: 'theme-switch', role: 'radiogroup', 'aria-label': 'Theme' }, btns);
  const paint = () => {
    for (const b of btns) {
      const on = b.getAttribute('data-pref') === pref;
      b.setAttribute('aria-checked', on ? 'true' : 'false');
      b.tabIndex = on ? 0 : -1;
      b.classList.toggle('on', on);
    }
  };
  btns.forEach((b, i) => {
    b.addEventListener('click', () => setThemePref(b.getAttribute('data-pref')));
    b.addEventListener('keydown', e => {
      let j = null;
      if (e.key === 'ArrowRight' || e.key === 'ArrowDown') j = (i + 1) % btns.length;
      else if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') j = (i + btns.length - 1) % btns.length;
      else if (e.key === 'Home') j = 0;
      else if (e.key === 'End') j = btns.length - 1;
      if (j === null) return;
      e.preventDefault();
      setThemePref(btns[j].getAttribute('data-pref'));
      btns[j].focus();
    });
  });
  // The shell re-renders per route: a switch no longer on the page drops its
  // listener the next time the theme changes.
  const onChange = () => { if (!group.isConnected) { listeners.delete(onChange); return; } paint(); };
  listeners.add(onChange);
  paint();
  return group;
}
