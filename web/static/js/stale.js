// Open jobs while no GitHub sync is current (SPEC.md §3.1 "Current or last
// known", #507): the one place that words an outdated number. The server
// decides (GitHubStatus.stale, WaitingNow.stale); a page never states a zero,
// "No job is waiting" or "Nothing is running" from an old sync. Runner and
// machine states come from the agents and stay live, which the words say.
import { h, fmtAgo } from './dom.js';
import { icon } from './status.js';
import { clockOrStamp } from './clock.js';
import { pausedUntil, pauseWhy, slowedWords } from './syncpause.js';

// Why no sync is current: "GitHub sync paused until 00:04 PST".
function whyStale(g) {
  if (!g.configured) return 'GitHub is not connected';
  if (g.pause_reason || g.next_retry_at) return pausedUntil(g);
  if (g.last_error && !pauseWhy(g)) return 'GitHub sync is failing';
  const slowed = slowedWords(g);
  return slowed ? `sync${slowed.slice('Sync'.length)}` : 'GitHub sync is late';
}

// null while a sync is current, else { asOf, why }; asOf is '' when GitHub
// never synced, and then nothing is known of open jobs.
export function staleSync(g) {
  return g && g.stale ? { asOf: g.last_success_at || '', why: whyStale(g) } : null;
}

// "as of 23:21 PST, 8m ago"
export const asOf = t => `as of ${clockOrStamp(t)}, ${fmtAgo(t)}`;

// "As of 23:21 PST, 8m ago; GitHub sync paused until 00:04 PST."
export function staleLine(st) {
  return st.asOf ? `As of ${clockOrStamp(st.asOf)}, ${fmtAgo(st.asOf)}; ${st.why}.` : `Not known: ${st.why}, and no sync has succeeded yet.`;
}

// The outdated mark: a shape and words, never colour alone.
export function staleMark(st) {
  return h('span', { class: 'stale-mark', 'data-scope': 'stale' }, icon('warn'), h('span', null, staleLine(st)));
}

export const LIVE_NOTE = 'Runners and machines are live: the agents report them.';

// Words that say GitHub is about to start a job hold only for a current sync:
// since an old one it may have started it already.
export const sinceThen = t => (typeof t === 'string' ? t.replace(/should start one soon/g, 'may have started one since') : t);

const jobsWere = n => (n === 1 ? '1 job was' : `${n} jobs were`);

// The Busy runners tile's sentence: the runners now, against the jobs last
// known to wait. n: that count in words ("133", "200+"); w: Overview.waiting,
// null under a runner filter.
export function staleRunnersSentence(st, w, { idle, waiting, n }) {
  const now = `${idle ? `${idle} ${idle === 1 ? 'runner is' : 'runners are'} idle` : 'Every runner is busy'} (live, from the agents).`;
  if (!st.asOf) return `${now} Waiting jobs are not known.`;
  if (!waiting) return `${now} No job was waiting ${asOf(st.asOf)}.`;
  const were = `${n === String(waiting) ? jobsWere(waiting) : `${n} jobs were`} waiting ${asOf(st.asOf)}`;
  if (!idle || !w || !w.jobs) return `${now} ${were}.`;
  const them = waiting === 1 ? 'it' : 'them';
  if (w.idle_can_take > 0) return `${now} ${were}: ${w.idle_can_take} of the idle can take some of ${them}, so they may have started since.`;
  if (w.idle_possible > 0) return `${now} ${were}: no idle runner is sure to take ${them}.`;
  // Jobs that name no labels: whether an idle runner can take them is unknown.
  const bare = (w.groups || []).some(g => !g.hosted && !(g.labels || []).length);
  return `${now} ${were}${w.idle_cant_take > 0 && !bare ? `: ${idle === 1 ? "the idle one can't" : 'none of the idle can'} take ${them}` : ''}.`;
}

// A capability row's state: [shape, words], without a claim about now for its
// waiting jobs.
export function staleCapability(c, state) {
  return c.waiting && c.idle_can_take > 0 ? [state[0], 'Runner idle: its jobs may have started since'] : state;
}
