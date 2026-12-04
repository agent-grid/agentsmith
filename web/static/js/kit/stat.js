// Stat tiles: a short label, one big number with its unit, an optional
// one-line sub value, an optional meter, and the definition behind an InfoTip.
//
//   statTile({ id, label, value, unit, of, delta, flag, sub, info, infoLabel,
//              meter, href, title })               → <div class="stat">
//     id        stable tile id (default: label); keys its InfoTip so a
//               pinned tip survives a refresh.
//     label     short noun phrase: 'Median queue time'.
//     value     string | number | Node; null, undefined, '' or NaN render the
//               quiet dash (and hide the unit).
//     unit      short unit after the value: '%', 'min'.
//     of        denominator after the value: 'of 8 online'.
//     delta     optional chip { text, tone: 'good' | 'bad' | 'neutral' }.
//     flag      optional Node after the value (e.g. ui.flag('warn', why)).
//     sub       one short line under the value: string | Node | Array.
//     info      definition for an InfoTip next to the label.
//     infoLabel the InfoTip's accessible name (default 'About <label>').
//     meter     a gauge() or stackBar() pinned to the tile's bottom edge.
//     tag       a small word after the label, e.g. 'fleet-wide' (a Node).
//     href      makes the whole value a link to a filtered view; its
//               accessible name is '<label>: <value>'.
//
//   statRow({ title, info, right, tiles, label })      → <section class="stat-row">
//     One row of four tiles that share one time scope, named by title
//     ('Live now', 'Last 24h'). right holds the row's own control (e.g. the
//     window picker). Tiles keep the same label/value/sub/meter positions at
//     every desktop width; the grid is four columns, two below 900 px.
import { h, isNum } from '../dom.js';
import { infoTip } from './infotip.js';
import { dash } from './states.js';

function missing(v) {
  return v === null || v === undefined || v === '' || (typeof v === 'number' && !Number.isFinite(v));
}

export function statTile({ id, label, value, unit, of, delta, flag, sub, info, infoLabel, meter, href, hrefNote, title, tag } = {}) {
  const none = missing(value);
  const valueKids = none ? [dash()] : [
    isNum(value) ? String(value) : value,
    unit ? h('span', { class: 'stat-unit' }, unit) : null,
    of ? h('span', { class: 'stat-of' }, ` ${of}`) : null,
  ];
  const big = href && !none
    ? h('a', { class: 'stat-value', href }, valueKids)
    : h('div', { class: 'stat-value' }, valueKids);
  // A link's name carries the tile label too ("Machines online: 3 of 4"),
  // so a list of links still says where each one goes.
  // hrefNote says where the link goes when that is not the tile's own scope
  // ("opens the last 30 days"): in the name and as the link's title.
  if (big.tagName === 'A') {
    big.setAttribute('aria-label', `${label}: ${big.textContent.replace(/\s+/g, ' ').trim()}${hrefNote ? ` (${hrefNote})` : ''}`);
    if (hrefNote) big.setAttribute('title', hrefNote);
  }
  return h('div', { class: 'stat', title: title || null, 'data-scope': `tile:${id || label}` },
    h('div', { class: 'stat-label' }, h('span', null, label),
      info ? infoTip(info, { label: infoLabel || `About ${String(label).toLowerCase()}`, key: `tile:${id || label}` }) : null,
      tag || null),
    h('div', { class: 'stat-main' }, big,
      delta ? h('span', { class: ['stat-delta', delta.tone || 'neutral'] }, delta.text) : null,
      flag || null),
    h('div', { class: 'stat-sub' }, sub === undefined || sub === null ? null : sub),
    meter ? h('div', { class: 'stat-meter' }, meter) : null);
}

export function statRow({ title, info, right, tiles, label } = {}) {
  return h('section', { class: 'stat-row', 'aria-label': label || title || null, 'data-scope': `row:${title || label || ''}` },
    title || right ? h('div', { class: 'stat-row-head' },
      title ? h('h2', null, title) : null,
      info ? infoTip(info, { label: `About ${String(title).toLowerCase()}`, key: `row:${title}` }) : null,
      h('span', { class: 'spacer' }),
      right || null) : null,
    h('div', { class: 'stat-grid' }, tiles));
}
