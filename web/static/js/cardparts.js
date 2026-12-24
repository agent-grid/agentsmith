// The parts the Overview's cards are made of (SPEC.md §7), one look for the
// Live now and Last hour rows.
import { h, na } from './dom.js';

export const mono = t => h('span', { class: 'mono' }, t);
// The parts that are there, with a dot between them.
export const dots = parts => parts.filter(Boolean).flatMap((p, i) => (i ? [' · ', p] : [p]));
export const line = (...kids) => h('div', { class: 'stat-line' }, kids);

// A small figure over its label; null is a dash. shade: 'low', 'high', 'muted'.
// href: the list the figure counts, which makes it a link; a dash is none.
export const fig = (key, value, label, shade, href) => h(href && value !== null ? 'a' : 'div', { class: ['stat-fig', shade || null], 'data-scope': key, href: (value !== null && href) || null },
  h('span', { class: 'mono' }, value === null ? na() : value), h('span', null, label));
export const figures = list => (list.some(Boolean) ? h('div', { class: 'stat-ladder' }, list) : null);

// In the info button: one row per fact, its name and its value.
export const row = (key, what, value) => h('div', { class: 'stat-fact', 'data-scope': `fact-${key}` }, h('dt', null, what), h('dd', null, value));
export const facts = list => (list.some(Boolean) ? h('dl', { class: 'stat-facts' }, list) : null);
