// Percentile labels, one style across the dashboard: "p5", "p10", "p95",
// "p99", each with what it means on hover. The median stays "median".
//
//   pctl(95)        → <abbr title="p95: 95% of jobs were at or below this.">p95</abbr>
//   pctlTip(95)     → that sentence
//   samplesFor(95) → 20, the fewest of which one can be past it
//   tooFew(95)      → a dash that says "Needs 20 jobs"
//   PCTL_ABOUT      → the line a card's info button shows
import { h } from './dom.js';

export const pctlTip = (n, noun = 'jobs') => `p${n}: ${n}% of ${noun} were at or below this.`;
export const pctl = (n, noun) => h('abbr', { class: 'pctl', title: pctlTip(n, noun) }, `p${n}`);
// The fewest jobs of which one can be past the percentile: 20 for p5 and p95,
// 100 for p99. With fewer it would be one job's value under a big name.
export const samplesFor = p => (p === 50 ? 1 : Math.ceil(100 / Math.min(p, 100 - p)));
export const tooFew = (p, noun = 'jobs') => h('span', { class: 'na', title: `Needs ${samplesFor(p)} ${noun}` },
  h('span', { 'aria-hidden': 'true' }, '–'), h('span', { class: 'sr' }, `needs ${samplesFor(p)} ${noun}`));
export const PCTL_ABOUT = 'p95: 95% of these jobs were at or below it. With few jobs, percentiles are rough.';
