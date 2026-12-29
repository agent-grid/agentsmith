// DOM helpers. All dynamic text goes in as text nodes; attributes go through
// setAttribute; links are only rendered for internal hash routes,
// https://github.com/ URLs, the dashboard's own diagram files
// (/docs/diagrams/NN-name.light|dark.svg), the link that adds a Telegram bot to
// a group (SPEC.md §3.11) and the fixed help pages in HELP_LINKS. Never use innerHTML with data.

import { stamp } from './clock.js';

const SVG_NS = 'http://www.w3.org/2000/svg';

export function isGitHubURL(u) {
  return typeof u === 'string' && u.startsWith('https://github.com/');
}

// The pre-rendered diagrams the How it works page opens full size: one fixed,
// same-origin path shape, nothing else under /.
const DIAGRAM_PATH = /^\/docs\/diagrams\/\d\d-[a-z0-9-]+\.(light|dark)\.svg$/;

// Fixed help pages outside GitHub, matched exactly: Add machine's tailnet
// setup (Linux install docs, macOS download).
export const HELP_LINKS = new Set([
  'https://tailscale.com/kb/1031/install-linux',
  'https://tailscale.com/download/mac',
]);

const TELEGRAM_GROUP = /^https:\/\/t\.me\/[A-Za-z0-9_]{3,64}\?startgroup=[A-Z0-9]{20,64}$/;

export function safeHref(v) {
  if (typeof v !== 'string') return null;
  if (v.startsWith('#/')) return v;
  if (isGitHubURL(v)) return v;
  if (DIAGRAM_PATH.test(v)) return v;
  if (HELP_LINKS.has(v) || TELEGRAM_GROUP.test(v)) return v;
  return null;
}

function apply(el, attrs) {
  if (!attrs) return;
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith('on') && typeof v === 'function') {
      el.addEventListener(k.slice(2).toLowerCase(), v);
    } else if (k === 'class') {
      el.setAttribute('class', Array.isArray(v) ? v.filter(Boolean).join(' ') : v);
    } else if (k === 'href') {
      const h = safeHref(v);
      if (h) el.setAttribute('href', h);
    } else if (k === 'value' && 'value' in el) {
      el.value = v;
    } else if (k === 'checked' || k === 'disabled' || k === 'selected') {
      el[k] = !!v;
    } else if (k.startsWith('on')) {
      // never set inline handlers from strings
    } else {
      el.setAttribute(k, v === true ? '' : String(v));
    }
  }
}

function append(el, children) {
  for (const c of children) {
    if (c === null || c === undefined || c === false) continue;
    if (Array.isArray(c)) append(el, c);
    else if (c instanceof Node) el.appendChild(c);
    else el.appendChild(document.createTextNode(String(c)));
  }
}

// h('div', {class: 'x'}, 'text', child, [more])
export function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  if (attrs && (attrs instanceof Node || typeof attrs !== 'object' || Array.isArray(attrs))) {
    children.unshift(attrs);
  } else {
    apply(el, attrs);
  }
  append(el, children);
  return el;
}

export function s(tag, attrs, ...children) {
  const el = document.createElementNS(SVG_NS, tag);
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v === undefined || v === null || k.startsWith('on')) continue;
      el.setAttribute(k, String(v));
    }
  }
  append(el, children);
  return el;
}

export function clear(el) {
  while (el.firstChild) el.removeChild(el.firstChild);
  return el;
}

// External link to GitHub only; otherwise plain text.
export function ghLink(url, text) {
  if (isGitHubURL(url)) {
    return h('a', { href: url, target: '_blank', rel: 'noopener noreferrer' }, text);
  }
  return h('span', null, text);
}

// ---------------------------------------------------------------------------
// Formatting. Nullable numbers render as NA, never 0. NA is a quiet en dash,
// never the letters "n/a"; na() adds "not available" for screen readers.

export const NA = '–';

export function na() {
  return h('span', { class: 'na', title: 'Not available' },
    h('span', { 'aria-hidden': 'true' }, NA), h('span', { class: 'sr' }, 'not available'));
}

export function isNum(v) {
  return typeof v === 'number' && Number.isFinite(v);
}

// Round to the smallest unit shown first, then split, so 299.6 s is "5m 00s",
// never "4m 60s".
export function fmtDur(sec) {
  if (!isNum(sec)) return NA;
  const s = Math.max(0, Math.round(sec));
  if (s < 60) return `${s}s`;
  if (s < 3600) {
    return `${Math.floor(s / 60)}m ${String(s % 60).padStart(2, '0')}s`;
  }
  const mins = Math.round(s / 60);
  if (mins < 24 * 60) {
    return `${Math.floor(mins / 60)}h ${String(mins % 60).padStart(2, '0')}m`;
  }
  const hours = Math.round(s / 3600);
  return `${Math.floor(hours / 24)}d ${hours % 24}h`;
}

export function fmtPct(v, digits = 0) {
  if (!isNum(v)) return NA;
  return `${v.toFixed(digits)}%`;
}

export function fmtNum(v, digits = 0) {
  if (!isNum(v)) return NA;
  return v.toLocaleString('en-US', { minimumFractionDigits: digits, maximumFractionDigits: digits });
}

export function fmtBytes(b) {
  if (!isNum(b)) return NA;
  const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  while (b >= 1024 && i < u.length - 1) { b /= 1024; i++; }
  return `${b.toFixed(b >= 100 || i === 0 ? 0 : 1)} ${u[i]}`;
}

export function fmtMinutes(v) {
  if (!isNum(v)) return NA;
  if (v >= 1000) return `${fmtNum(v, 0)} min`;
  return `${fmtNum(v, v < 10 ? 1 : 0)} min`;
}

function parseTime(t) {
  if (!t) return null;
  const d = new Date(t);
  return Number.isNaN(d.getTime()) ? null : d;
}

export function fmtAgo(t, now = Date.now()) {
  const d = parseTime(t);
  if (!d) return NA;
  const sec = Math.max(0, (now - d.getTime()) / 1000);
  if (sec < 5) return 'just now';
  if (sec < 60) return `${Math.round(sec)}s ago`;
  if (sec < 3600) return `${Math.round(sec / 60)}m ago`;
  if (sec < 86400) return `${Math.round(sec / 3600)}h ago`;
  return `${Math.round(sec / 86400)}d ago`;
}

export function fmtTime(t) {
  return stamp(t) || NA;
}

export function fmtISO(t) {
  const d = parseTime(t);
  return d ? d.toISOString().replace('.000Z', 'Z') : '';
}

// A <span> with relative time and the absolute time as a tooltip.
export function ago(t) {
  const d = parseTime(t);
  if (!d) return na();
  return h('span', { class: 'mono nowrap', title: fmtISO(t) }, fmtAgo(t));
}

// Elapsed seconds since t (for running jobs).
export function elapsed(t) {
  const d = parseTime(t);
  if (!d) return null;
  return Math.max(0, (Date.now() - d.getTime()) / 1000);
}

// Cell with a number or the NA placeholder.
export function numCell(text, isNA) {
  return h('td', { class: 'num' }, isNA ? na() : text);
}

export function pbar(pct, kind) {
  const p = isNum(pct) ? Math.max(0, Math.min(100, pct)) : 0;
  return h('span', { class: ['pbar', kind], title: isNum(pct) ? `${pct.toFixed(1)}%` : NA },
    h('i', { style: `width:${p.toFixed(1)}%` }));
}

export function osLabel(os) {
  if (os === 'darwin') return 'macOS';
  if (os === 'linux') return 'Linux';
  if (os === 'windows') return 'Windows';
  return os || NA;
}

export function shortSHA(sha) {
  return typeof sha === 'string' ? sha.slice(0, 7) : '';
}
