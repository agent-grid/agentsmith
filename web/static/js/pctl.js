// Percentile labels, one style across the dashboard: "p5", "p10", "p95",
// "p99", each with what it means on hover. The median stays "median".
//
//   pctl(95)        → <abbr title="p95: 95% of jobs were at or below this.">p95</abbr>
//   pctlTip(95)     → that sentence
//   PCTL_ABOUT      → the line a card's info button shows
import { h } from './dom.js';

export const pctlTip = (n, noun = 'jobs') => `p${n}: ${n}% of ${noun} were at or below this.`;
export const pctl = (n, noun) => h('abbr', { class: 'pctl', title: pctlTip(n, noun) }, `p${n}`);
export const PCTL_ABOUT = 'p95: 95% of these jobs were at or below it. With few jobs, percentiles are rough.';
