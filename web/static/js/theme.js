// Theme and wordmark. Dark is the default (data-theme on <html>); the choice
// persists in localStorage. The wordmark is the brand file, never retyped.
import { h } from './dom.js';

// Theme: dark by default (index.html), light on request; persisted.
const THEME_KEY = 'agentsmith.theme';
export function theme() {
  return document.documentElement.getAttribute('data-theme') === 'light' ? 'light' : 'dark';
}
export function setTheme(t) {
  document.documentElement.setAttribute('data-theme', t);
  try { localStorage.setItem(THEME_KEY, t); } catch { /* ignore */ }
  for (const img of document.querySelectorAll('img[data-wordmark]')) img.setAttribute('src', wordmarkSrc());
  window.dispatchEvent(new Event('resize')); // redraw charts
}
export function themeLabel() {
  return theme() === 'dark' ? 'Light theme' : 'Dark theme';
}
try {
  const saved = localStorage.getItem(THEME_KEY);
  if (saved === 'light' || saved === 'dark') document.documentElement.setAttribute('data-theme', saved);
} catch { /* ignore */ }
function wordmarkSrc() {
  return theme() === 'dark' ? 'brand/wordmark-compact-dark.svg' : 'brand/wordmark-compact-light.svg';
}
export function wordmark() {
  return h('img', { src: wordmarkSrc(), alt: 'Agent Smith', 'data-wordmark': '1' });
}
