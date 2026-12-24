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
//     say       one plain sentence under the value saying what the number
//               means and whether it is fine: string | Node | Array, or
//               { text, tone: 'ok' | 'warn' | 'fail' }. warn and fail get
//               a status edge; the sentence itself must say the problem
//               in words. ok has no decoration.
//     sub       one short line under the value: string | Node | Array.
//     more      detail kept behind a "Details" toggle (fold): breakdowns,
//               percentiles, names. Same shape as sub.
//     info      definition for an InfoTip next to the label.
//     infoLabel the InfoTip's accessible name (default 'About <label>').
//     bar       a gauge() or stackBar() right under the value.
//     meter     a gauge() or stackBar() pinned to the tile's bottom edge.
//     tag       a small word after the label, e.g. 'fleet-wide' (a Node).
//     href      makes the whole value a link to a filtered view; its
//               accessible name is '<label>: <value>'.
//
//   fold({ key, label, body })                         → <div class="fold">
//     A "Details" toggle with its body under it, closed by default. key
//     (required) keeps it open across an auto-refresh re-render, for this
//     page load. about names what the detail is of, for the button's
//     accessible name ("Details: Busy runners"), so toggles read apart.
//
//   statRow({ title, info, note, right, tiles, label }) → <section class="stat-row">
//     note      a short note after the title, said once instead of per
//               tile; it must name the tiles it is about when it is not all
//               of them ('Machines and runners: fleet-wide').
//     One row of four tiles that share one time scope, named by title
//     ('Live now', 'Last 24h'). right holds the row's own control (e.g. the
//     window picker). Tiles keep the same label/value/sub/meter positions at
//     every desktop width; the grid is four columns, two below 900 px.
//     five: a row of five instead: three and two on a narrower screen, one
//     below the other on a phone, never one tile alone in a line.
import { h, isNum } from '../dom.js';
import { infoTip } from './infotip.js';
import { dash } from './states.js';

function missing(v) {
  return v === null || v === undefined || v === '' || (typeof v === 'number' && !Number.isFinite(v));
}

// Folds the reader opened, by key: a refresh redraws the page, and what was
// open stays open.
const openFolds = new Set();

// Whether x holds anything to draw (h() drops null, false and undefined).
function hasContent(x) {
  if (Array.isArray(x)) return x.some(hasContent);
  return !(x === null || x === undefined || x === false || x === '');
}

export function fold({ key, label = 'Details', about, body, cls } = {}) {
  if (!key || !hasContent(body)) return null;
  const open = openFolds.has(key);
  const box = h('div', { class: ['fold-body', cls || null] }, body);
  box.hidden = !open;
  const btn = h('button', { type: 'button', class: 'fold-toggle', 'aria-expanded': String(open), 'aria-label': about ? `${label}: ${about}` : null },
    h('span', { class: 'fold-chev', 'aria-hidden': 'true' }, '›'), h('span', { class: 'fold-label' }, label));
  btn.addEventListener('click', () => {
    const now = box.hidden;
    box.hidden = !now;
    btn.setAttribute('aria-expanded', String(now));
    if (now) openFolds.add(key); else openFolds.delete(key);
  });
  return h('div', { class: 'fold' }, btn, box);
}

export function statTile({ id, label, value, unit, of, delta, flag, say, sub, more, info, infoLabel, bar, meter, href, hrefNote, title, tag, stale } = {}) {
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
  const toned = say && typeof say === 'object' && !Array.isArray(say) && !(say instanceof Node);
  const sayText = toned ? say.text : say;
  const sayTone = toned ? say.tone : null;
  // stale: a node saying the value is outdated and as of when (stale.js).
  return h('div', { class: ['stat', stale ? 'stale' : null], title: title || null, 'data-scope': `tile:${id || label}` },
    h('div', { class: 'stat-label' }, h('span', null, label),
      info ? infoTip(info, { label: infoLabel || `About ${String(label).toLowerCase()}`, key: `tile:${id || label}` }) : null,
      tag || null),
    h('div', { class: 'stat-main' }, big,
      delta ? h('span', { class: ['stat-delta', delta.tone || 'neutral'] }, delta.text) : null,
      flag || null),
    bar ? h('div', { class: 'stat-bar' }, bar) : null,
    stale ? h('p', { class: 'stat-stale' }, stale) : null,
    hasContent(say) ? h('p', { class: ['stat-say', sayTone || null] }, sayText) : null,
    h('div', { class: 'stat-sub' }, sub === undefined || sub === null ? null : sub),
    fold({ key: `tile:${id || label}`, about: String(label), body: more, cls: 'stat-sub' }),
    meter ? h('div', { class: 'stat-meter' }, meter) : null);
}

export function statRow({ title, info, note, right, tiles, label, five = false } = {}) {
  return h('section', { class: 'stat-row', 'aria-label': label || title || null, 'data-scope': `row:${title || label || ''}` },
    title || right ? h('div', { class: 'stat-row-head' },
      title ? h('h2', null, title) : null,
      info ? infoTip(info, { label: `About ${String(title).toLowerCase()}`, key: `row:${title}` }) : null,
      note || null,
      h('span', { class: 'spacer' }),
      right || null) : null,
    h('div', { class: ['stat-grid', five ? 'five' : null] }, tiles));
}
