// GitHub sync paused (SPEC.md §3.1 "Rate limits", #303): one plain line
// saying until when, why and whose limit it is. stale.js words the numbers.
import { h, fmtNum, isNum } from './dom.js';
import { icon } from './status.js';
import * as kit from './kit/index.js';
import { CONNECT_HREF } from './ghstate.js';
import { clock } from './clock.js';

// What AgentSmith itself used of its two hourly caps, as facts of the sync
// details; none when not known.
export function requestsUsed(g) {
  const u = g.requests_used;
  if (!u) return [];
  return [
    ['Sync requests, last hour', `${fmtNum(u.sync)} of ${fmtNum(u.sync_cap)}`],
    ['Queue read requests, last hour', `${fmtNum(u.queue)} of ${fmtNum(u.queue_cap)}`],
  ];
}

const left = g => (isNum(g.rate_remaining) ? fmtNum(g.rate_remaining) : 'few');

// The reason, in one sentence; null when GitHub sync is not paused.
export function pauseWhy(g) {
  if (!g || !g.configured || !g.pause_reason) return null;
  switch (g.pause_reason) {
    case 'github_reserve':
      if (g.source === 'app_token') return `The GitHub App AgentSmith polls with has ${left(g)} requests left this hour${g.rate_remaining === 0 ? '' : ', and AgentSmith leaves them to whatever else uses the App'}.`;
      return `The GitHub user AgentSmith signs in as has ${left(g)} requests left this hour${g.rate_remaining === 0 ? '' : ', and AgentSmith leaves them to other tools'}. The limit is that user's, shared with every other tool using the account; a separate GitHub user for AgentSmith has its own.`;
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

// "Sync slowed to save GitHub requests: next in 4 min" while the next sync
// comes later than the interval in effect; '' otherwise, and in a pause.
export function slowedWords(g, now = Date.now()) {
  if (!g || !g.slowed_by || !g.next_sync_at || g.pause_reason) return '';
  const min = Math.ceil((Date.parse(g.next_sync_at) - now) / 60000);
  return `Sync slowed to save GitHub requests: next ${min > 0 ? `in ${min} min` : 'due now'}`;
}

// Whose requests they are, for the tip.
export const slowedWhy = g => (g.slowed_by === 'budget'
  ? 'AgentSmith is near its own hourly request cap (Settings).'
  : g.source === 'app_token' && g.queue && g.queue.read_at && !g.queue.pause_reason ? 'The GitHub App\'s requests are shared: the queue read comes first, and full syncs are spread over what is left this hour.'
  : g.source === 'app_token' ? 'GitHub has few requests left this hour for the GitHub App AgentSmith polls with.'
  : 'GitHub has few requests left this hour for the account AgentSmith uses, and other tools share them.');

// The banner: not dismissible, since open jobs are only last known until it
// clears.
export function pauseBanner(g) {
  const why = pauseWhy(g);
  if (!why) return null;
  const since = g.last_success_at ? ` Last sync ${clock(g.last_success_at)}: open jobs are shown as they were then. Runners and machines stay live, from the agents.` : '';
  return h('div', { class: 'statusline', role: 'status', 'data-scope': 'github-paused' },
    icon('warn'), h('span', { class: 'statusline-text' }, h('strong', null, pausedUntil(g)), ` · ${why}${since}`),
    kit.action({ label: 'GitHub settings', href: CONNECT_HREF, small: true }));
}
