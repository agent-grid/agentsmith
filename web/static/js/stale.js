// Open jobs while no GitHub sync is current (SPEC.md §3.1 "Current or last
// known", #507): the one place that words an outdated number. The server
// decides (GitHubStatus.stale, WaitingNow.stale); a page never states a zero,
// "No job is waiting" or "Nothing is running" from an old sync. Runner and
// machine states come from the agents and stay live, which the words say.
import { h, fmtAgo } from './dom.js';
import { icon } from './status.js';
import { clockOrStamp } from './clock.js';
import { pausedUntil, pauseWhy, slowedWords } from './syncpause.js';

// Why no sync is current: "GitHub sync paused until 00:04 PT".
function whyStale(g) {
  if (!g.configured) return g.token_source ? 'there is no working GitHub App token' : 'GitHub is not connected';
  if (g.pause_reason || g.next_retry_at) return pausedUntil(g);
  if (g.last_error && !pauseWhy(g)) return 'GitHub sync is failing';
  const slowed = slowedWords(g);
  return slowed ? `sync${slowed.slice('Sync'.length)}` : 'GitHub sync is late';
}

// null while a sync is current, else { asOf, why }; asOf is '' when GitHub
// never synced, and then nothing is known of open jobs.
// While only the full sync is held back (slowed), the queue read goes on: open
// jobs are then as of that read.
export function staleSync(g) {
  if (!g || !g.stale) return null;
  const last = g.last_success_at || '', read = g.queue && g.queue.read_at;
  const later = read && last && !g.last_error && slowedWords(g) && Date.parse(read) > Date.parse(last);
  return { asOf: later ? read : last, why: whyStale(g) };
}

// Why the queue read is behind (GitHubStatus.queue, SPEC.md §3.1 "Queue read").
const QUEUE_PAUSE = { github_reserve: 'few GitHub requests are left', budget: 'its hourly GitHub requests are used', github_retry: 'GitHub asked AgentSmith to wait' };
function whyQueue(q) {
  if (q.pause_reason) return `queue reads paused${q.paused_until ? ` until ${clockOrStamp(q.paused_until)}` : ''}${QUEUE_PAUSE[q.pause_reason] ? `: ${QUEUE_PAUSE[q.pause_reason]}` : ''}`;
  if (q.never_synced) return 'no full sync has succeeded yet with this GitHub connection';
  return q.failed ? 'the last queue read failed' : 'the queue read is late';
}

// The same for the waiting jobs alone, while the full sync is current but the
// queue read is not: the server's display_stale, never its stale, which is for
// what acts.
export function staleQueue(g) {
  const q = g && !g.stale && g.queue;
  return q && q.display_stale ? { asOf: q.read_at || g.last_success_at || '', why: whyQueue(q) } : null;
}

// "3 runs not read yet": open runs whose jobs the queue read does not know, so
// more may wait, and no machine is stopped meanwhile. '' for none. Lists that
// are old because the queue read fails are not named: staleQueue says that.
export function unreadRuns(g) {
  const q = (g && g.queue) || {}, n = q.runs_unread || 0;
  if (!n) return q.list_capped && !q.failed ? 'not all runs read yet' : '';
  return `${n}${q.list_capped ? '+' : ''} ${n === 1 && !q.list_capped ? 'run' : 'runs'} not read yet`;
}

// "as of 23:21 PT, 8m ago"
export const asOf = t => `as of ${clockOrStamp(t)}, ${fmtAgo(t)}`;

// "As of 23:21 PT, 8m ago; GitHub sync paused until 00:04 PT."
export function staleLine(st) {
  return st.asOf ? `As of ${clockOrStamp(st.asOf)}, ${fmtAgo(st.asOf)}; ${st.why}.` : `Not known: ${st.why}, and no sync has succeeded yet.`;
}

// The time waits are measured to (ms): the last sync while open jobs are only
// last known, else the last queue read (now, from a server that names none), so
// no wait grows into a warning with nothing new known.
export const waitsTo = (st, g) => (st && st.asOf ? Date.parse(st.asOf) : g && g.queue && g.queue.read_at ? Date.parse(g.queue.read_at) : Date.now());

// "as of 23:27 PT", after "had waited 2m 00s"; '' while a sync is current.
export const asOfClock = st => (st && st.asOf ? `as of ${clockOrStamp(st.asOf)}` : '');

// The outdated mark: a shape and words, never colour alone.
export function staleMark(st) {
  return h('span', { class: 'stale-mark', 'data-scope': 'stale' }, icon('warn'), h('span', null, staleLine(st)));
}

export const LIVE_NOTE = 'Runners and machines are live: the agents report them.';

// Words that say GitHub is about to start a job hold only for a current sync:
// since an old one it may have started it already.
export const sinceThen = t => (typeof t === 'string' ? t.replace(/should start one soon/g, 'may have started one since') : t);

// A capability row's state: [shape, words], without a claim about now for its
// waiting jobs.
export function staleCapability(c, state) {
  return c.waiting && c.idle_can_take > 0 ? [state[0], 'Runner idle: its jobs may have started since'] : state;
}
