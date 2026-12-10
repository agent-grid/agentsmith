// UI kit: the shared primitives every page uses instead of prose.
// Import from here: import * as kit from '../kit/index.js';
//
//   infoTip(content, { label, key })       definition/caveat behind an info icon
//   tipFacts([[term, value], …])           compact <dl> for InfoTip content
//   emptyState({ text, action, inline })   one short line + one action
//   errorState({ what, err, retry })       "Couldn't load X." + Retry; details in an InfoTip
//   notFoundState({ text, action })        missing item/route + a way back
//   isNotFound(err), errorTip(err), action(spec), dash()
//   statTile({ label, value, unit, of, say, sub, more, delta, flag, info, meter, href })
//   statRow({ title, info, note, right, tiles })  four tiles sharing one time scope
//   fold({ key, label, body })             detail behind a "Details" toggle
//   gauge({ value, max, threshold, label, format, tone, scale })
//   snapshot(root) / restore(root, st)     keep open tips, data tables, focus
//                                          and chart cursor across a refresh
//   stackBar({ segments, label, format, legend, minPct })
//   copyButton({ text, label, target, hint, inline })  icon-only, fixed size
//   commandBox({ text, label, id })        one-line text + copy in its corner
//
// Each module documents its API at the top. Styles live in css/kit.css.
export { infoTip, tipFacts, closeInfoTips, openInfoTip } from './infotip.js';
export { snapshot, restore } from './preserve.js';
export { emptyState, errorState, notFoundState, isNotFound, errorTip, errorFacts, action, dash } from './states.js';
export { statTile, statRow, fold } from './stat.js';
export { gauge, stackBar } from './gauge.js';
export { copyButton, commandBox } from './copybox.js';
