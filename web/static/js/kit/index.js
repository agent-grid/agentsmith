// UI kit: the shared primitives every page uses instead of prose.
// Import from here: import * as kit from '../kit/index.js';
//
//   infoTip(content, { label })            definition/caveat behind an info icon
//   tipFacts([[term, value], …])           compact <dl> for InfoTip content
//   emptyState({ text, action, inline })   one short line + one action
//   errorState({ what, err, retry })       "Couldn't load X." + Retry; details in an InfoTip
//   notFoundState({ text, action })        missing item/route + a way back
//   isNotFound(err), errorTip(err), action(spec), dash()
//   statTile({ label, value, unit, of, sub, delta, flag, info, meter, href })
//   statRow({ title, info, right, tiles }) four tiles sharing one time scope
//   gauge({ value, max, threshold, label, format, tone, scale })
//   stackBar({ segments, label, format, legend })
//
// Each module documents its API at the top. Styles live in css/kit.css.
export { infoTip, tipFacts, closeInfoTips, infoTipOpen } from './infotip.js';
export { emptyState, errorState, notFoundState, isNotFound, errorTip, action, dash } from './states.js';
export { statTile, statRow } from './stat.js';
export { gauge, stackBar } from './gauge.js';
