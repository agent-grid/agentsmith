// GitHub sync paused (SPEC.md §3.1 "Rate limits", #303): one plain line
// saying until when and why, shown wherever open jobs read "not confirmed".
import { h, fmtNum, isNum } from './dom.js';
import { icon } from './status.js';
import * as kit from './kit/index.js';
import { CONNECT_HREF } from './ghstate.js';

function clock(t) {
  return new Date(t).toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit', hour12: false });
}

// The reason, in one sentence; null when GitHub sync is not paused.
export function pauseWhy(g) {
  if (!g || !g.configured || !g.pause_reason) return null;
  switch (g.pause_reason) {
    case 'github_reserve':
      return `The GitHub account Agent Smith uses has ${isNum(g.rate_remaining) ? fmtNum(g.rate_remaining) : 'few'} requests left this hour; other tools signed in as that account share its limit.`;
    case 'budget':
      return 'Agent Smith used its own hourly GitHub request budget.';
    case 'github_retry':
      return 'GitHub asked Agent Smith to wait (rate limited).';
  }
  return null;
}

export function pausedUntil(g) {
  return g && g.next_retry_at ? `GitHub sync paused until ${clock(g.next_retry_at)}` : 'GitHub sync paused';
}

// The banner: not dismissible, since open jobs can't be confirmed until it
// clears.
export function pauseBanner(g) {
  const why = pauseWhy(g);
  if (!why) return null;
  const since = g.last_success_at ? ` Last sync ${clock(g.last_success_at)}; open jobs show as not confirmed until it resumes.` : '';
  return h('div', { class: 'statusline', role: 'status', 'data-scope': 'github-paused' },
    icon('warn'), h('span', null, h('strong', null, pausedUntil(g)), ` · ${why}${since}`),
    h('span', { class: 'spacer' }),
    kit.action({ label: 'GitHub settings', href: CONNECT_HREF, small: true }));
}
