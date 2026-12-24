// Open jobs while no GitHub sync is current (SPEC.md §3.1 "Current or last
// known", #507): the one place that words an outdated number. The server
// decides (GitHubStatus.stale, WaitingNow.stale); a page never states a zero,
// "No job is waiting" or "Nothing is running" from an old sync. Runner and
// machine states come from the agents and stay live, which the words say.
import { h, fmtAgo } from './dom.js';
import { icon } from './status.js';
import { outOfReach, othersCan, cardWords } from './waiting.js';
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
export function staleSync(g) {
  return g && g.stale ? { asOf: g.last_success_at || '', why: whyStale(g) } : null;
}

// "as of 23:21 PT, 8m ago"
export const asOf = t => `as of ${clockOrStamp(t)}, ${fmtAgo(t)}`;

// "As of 23:21 PT, 8m ago; GitHub sync paused until 00:04 PT."
export function staleLine(st) {
  return st.asOf ? `As of ${clockOrStamp(st.asOf)}, ${fmtAgo(st.asOf)}; ${st.why}.` : `Not known: ${st.why}, and no sync has succeeded yet.`;
}

// The time waits are measured to (ms): now, or the last sync while open jobs
// are only last known, so no wait grows into a warning with nothing new known.
export const waitsTo = st => (st && st.asOf ? Date.parse(st.asOf) : Date.now());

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

const jobsWere = n => (n === 1 ? '1 job was' : `${n} jobs were`);

// The Busy runners tile's words ({ text, more }, waiting.js cardWords): the
// runners now, against the jobs last known to wait (waiting: their count); w:
// Overview.waiting, whose runners are those in the runner filter if there is
// one (w.scoped).
export function staleRunnersSentence(st, w, { idle, waiting }) {
  const here = w && w.scoped ? ' in this filter' : '';
  const now = `${idle ? `${idle} ${idle === 1 ? 'runner' : 'runners'}${here} ${idle === 1 ? 'is' : 'are'} idle` : `Every runner${here} is busy`} (live, from the agents).`;
  if (!st.asOf) return cardWords([now, 'Waiting jobs are not known.']);
  if (!waiting) return cardWords([now, `No job was waiting ${asOf(st.asOf)}.`]);
  const were = `${jobsWere(waiting)} waiting ${asOf(st.asOf)}`;
  // Under a filter: the jobs that none of its runners can take, said last, or
  // alone when that is all of them.
  const cant = outOfReach(w), nCant = cant.reduce((a, g) => a + g.jobs, 0), others = othersCan(cant);
  const none = nCant ? [`None of the online runners${here} can take ${nCant < waiting ? `${nCant} of them` : waiting === 1 ? 'it' : 'them'}${others ? `, but ${others}` : ''}.`] : [];
  const say = more => cardWords([now, `${were}${more}.`, ...none]);
  if (!idle || !w || !w.jobs || nCant >= waiting) return say('');
  const them = waiting === 1 ? 'it' : 'them';
  if (w.idle_can_take > 0) return say(`: ${w.idle_can_take} of the idle can take some of ${them}, so they may have started since`);
  if (w.idle_possible > 0) return say(`: no idle runner is sure to take ${them}`);
  // Jobs that name no labels: whether an idle runner can take them is unknown.
  const bare = (w.groups || []).some(g => !g.hosted && !(g.labels || []).length);
  return say(w.idle_cant_take > 0 && !bare ? `: ${idle === 1 ? "the idle one can't" : 'none of the idle can'} take ${them}` : '');
}

// A capability row's state: [shape, words], without a claim about now for its
// waiting jobs.
export function staleCapability(c, state) {
  return c.waiting && c.idle_can_take > 0 ? [state[0], 'Runner idle: its jobs may have started since'] : state;
}
