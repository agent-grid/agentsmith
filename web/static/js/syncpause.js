// GitHub sync paused (SPEC.md §3.1 "Rate limits", #303): one plain line
// saying until when, why and whose limit it is. stale.js words the numbers.
import { h, fmtNum, isNum } from './dom.js';
import { icon } from './status.js';
import * as kit from './kit/index.js';
import { CONNECT_HREF } from './ghstate.js';
import { clock } from './clock.js';

// The reason, in one sentence; null when GitHub sync is not paused.
export function pauseWhy(g) {
  if (!g || !g.configured || !g.pause_reason) return null;
  switch (g.pause_reason) {
    case 'github_reserve':
      return `The GitHub user AgentSmith signs in as has ${isNum(g.rate_remaining) ? fmtNum(g.rate_remaining) : 'few'} requests left this hour. The limit is that user's, shared with every other tool using the account; a separate GitHub user for AgentSmith has its own.`;
    case 'budget':
      return 'AgentSmith used its own hourly GitHub request budget.';
    case 'github_retry':
      return 'GitHub asked AgentSmith to wait (rate limited).';
  }
  return null;
}

export function pausedUntil(g) {
  return g && g.next_retry_at ? `GitHub sync paused until ${clock(g.next_retry_at)}` : 'GitHub sync paused';
}

// The banner: not dismissible, since open jobs are only last known until it
// clears.
export function pauseBanner(g) {
  const why = pauseWhy(g);
  if (!why) return null;
  const since = g.last_success_at ? ` Last sync ${clock(g.last_success_at)}: open jobs are shown as they were then. Runners and machines stay live, from the agents.` : '';
  return h('div', { class: 'statusline', role: 'status', 'data-scope': 'github-paused' },
    icon('warn'), h('span', null, h('strong', null, pausedUntil(g)), ` · ${why}${since}`),
    h('span', { class: 'spacer' }),
    kit.action({ label: 'GitHub settings', href: CONNECT_HREF, small: true }));
}
