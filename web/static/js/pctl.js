// Percentile labels, one style across the dashboard: "p5", "p10", "p95",
// "p99", each with what it means on hover. The median stays "median".
//
//   pctl(95)        → <abbr title="p95: 95% of jobs were at or below this.">p95</abbr>
//   pctlTip(95)     → that sentence
//   PCTL_ABOUT      → the paragraph a card's info button shows
import { h } from './dom.js';

export const pctlTip = (n, noun = 'jobs') => `p${n}: ${n}% of ${noun} were at or below this.`;
export const pctl = (n, noun) => h('abbr', { class: 'pctl', title: pctlTip(n, noun) }, `p${n}`);
export const PCTL_ABOUT = 'Average is the mean; the median is the middle job, less pulled up by a few long ones. '
  + 'p5 and p10 are the best cases: 5% and 10% of those jobs were at or below that time. '
  + 'p95 and p99 are the worst: 95% and 99% of those jobs were at or below that time. '
  + 'With only a few jobs these are read between the few values there are, so treat them as rough; with one job every number is that job.';
