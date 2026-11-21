// States: empty, error, not found and the quiet dash for missing values.
// The rule: one short line plus one action. No paragraphs, no internal codes.
//
//   emptyState({ text, action, inline })        → <div class="es">
//     text    one short line, fact first: 'No machines yet.'
//     action  optional; { label, href } (internal #/ route) or
//             { label, onClick }, plus optional icon (Lucide name) and
//             primary (bool). A ready-made Node is used as is.
//     inline  true for a compact row inside a panel or table body.
//
//   errorState({ what, err, retry, inline })    → <div class="es error">
//     Renders "Couldn't load <what>." and a Retry button. The status, code
//     and server message sit behind an InfoTip labelled "Error details",
//     never in the visible line. err: an ApiError (status, code, message) or
//     any Error. retry: the click handler; omit it to hide the button.
//
//   notFoundState({ text, action })             → <div class="es">
//     For missing items and routes: 'Machine not found.' + 'Back to
//     Machines'. Never a Retry: retrying a 404 does not help.
//
//   isNotFound(err)                             → bool (HTTP 404)
//   errorTip(err)                               → the InfoTip used above,
//                                                 for stale banners etc.
//   errorFacts(err)                             → its content, for tip.update()
//   action(spec)                                → the button/link from a spec
//   dash()                                      → a muted "–" that reads
//                                                 "not available" to screen
//                                                 readers. Use it, never "n/a".
import { h, na } from '../dom.js';
import { lucide } from '../icons/lucide.js';
import { infoTip, tipFacts } from './infotip.js';

// The same element as dom.js na(), which existing tables already use.
export function dash() {
  return na();
}

export function action(spec) {
  if (!spec) return null;
  if (spec instanceof Node) return spec;
  const kids = [spec.icon ? lucide(spec.icon) : null, h('span', { class: 'lbl' }, spec.label)];
  const cls = ['btn', spec.primary ? 'primary' : null, spec.small ? 'small' : null];
  if (spec.href) return h('a', { class: cls, href: spec.href }, kids);
  return h('button', { class: cls, type: 'button', onclick: spec.onClick }, kids);
}

export function emptyState({ text, action: act, inline = false, kind } = {}) {
  return h('div', { class: ['es', inline ? 'inline' : null, kind || null] },
    h('span', { class: 'es-text' }, text),
    action(act));
}

export function isNotFound(err) {
  return !!err && err.status === 404;
}

export function errorFacts(err) {
  const e = err || {};
  return tipFacts([
    e.status ? ['Status', String(e.status)] : e.status === 0 ? ['Status', 'no response'] : null,
    e.code ? ['Code', h('span', { class: 'mono' }, e.code)] : null,
    e.message ? ['Message', e.message] : null,
  ]);
}

export function errorTip(err) {
  return infoTip(errorFacts(err), { label: 'Error details' });
}

export function errorState({ what = 'this page', err, retry, inline = false } = {}) {
  const line = err && err.status === 0 ? "Can't reach the server." : `Couldn't load ${what}.`;
  return h('div', { class: ['es', 'error', inline ? 'inline' : null], role: 'alert' },
    h('span', { class: 'es-text' }, lucide('circle-alert'), h('span', null, line), errorTip(err)),
    retry ? action({ label: 'Retry', icon: 'refresh-cw', onClick: retry }) : null);
}

export function notFoundState({ text = 'Page not found.', action: act = { label: 'Go to Overview', href: '#/overview', icon: 'arrow-left' } } = {}) {
  return emptyState({ text, action: act, kind: 'notfound' });
}
