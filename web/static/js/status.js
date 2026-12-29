// Status pills: every status has its own shape and a word, never colour alone.
import { h, s, fmtDur } from './dom.js';
import { providerName, jobProvider, OWN_NO_AGENT, OWN_NO_AGENT_ONE } from './providers.js';
import { clockOrStamp } from './clock.js';

// Shapes from the brand kit (BRAND.md "Job statuses"), 12x12, drawn with
// currentColor: check in a circle, cross in a square, half-filled ring,
// hollow circle, dash in a square, triangle with a bang.
const SW = { stroke: 'currentColor', 'stroke-width': 1.4, fill: 'none' };
const SHAPES = {
  pass: () => [
    s('circle', { cx: 6, cy: 6, r: 5.2, ...SW }),
    s('path', { d: 'M3.6 6.2 L5.3 7.9 L8.5 4.4', ...SW, 'stroke-linecap': 'round', 'stroke-linejoin': 'round' }),
  ],
  fail: () => [
    s('rect', { x: 0.9, y: 0.9, width: 10.2, height: 10.2, rx: 1.5, ...SW }),
    s('path', { d: 'M4 4 L8 8 M8 4 L4 8', ...SW, 'stroke-linecap': 'round' }),
  ],
  running: () => [
    s('circle', { cx: 6, cy: 6, r: 5.2, ...SW }),
    s('path', { d: 'M6 2.2 A3.8 3.8 0 0 1 6 9.8 Z', fill: 'currentColor' }),
  ],
  queued: () => [s('circle', { cx: 6, cy: 6, r: 5.2, ...SW })],
  offline: () => [
    s('rect', { x: 0.9, y: 0.9, width: 10.2, height: 10.2, rx: 1.5, ...SW }),
    s('path', { d: 'M3.5 6 H8.5', ...SW, 'stroke-linecap': 'round' }),
  ],
  warn: () => [
    s('path', { d: 'M6 1 L11.2 10.6 H0.8 Z', ...SW, 'stroke-linejoin': 'round' }),
    s('path', { d: 'M6 4.4 V7.2', ...SW, 'stroke-linecap': 'round' }),
    s('circle', { cx: 6, cy: 8.9, r: 0.75, fill: 'currentColor' }),
  ],
  // Not in the brand set; muted colour plus their own word.
  cancelled: () => [
    s('rect', { x: 0.9, y: 0.9, width: 10.2, height: 10.2, rx: 1.5, ...SW }),
    s('path', { d: 'M3.5 8.5 L8.5 3.5', ...SW, 'stroke-linecap': 'round' }),
  ],
  skipped: () => [
    s('circle', { cx: 6, cy: 6, r: 5.2, ...SW, 'stroke-dasharray': '2 1.6' }),
  ],
  neutral: () => [s('path', { d: 'M6 0.9 L11.1 6 L6 11.1 L0.9 6 Z', ...SW })],
};

export function icon(kind) {
  const make = SHAPES[kind] || SHAPES.neutral;
  return s('svg', { width: 12, height: 12, viewBox: '0 0 12 12', 'aria-hidden': 'true' }, make());
}

export function pill(kind, word, title) {
  return h('span', { class: ['pill', kind], title: title || word }, icon(kind), h('span', { class: 'word' }, word));
}

// The statuses of a job no runner has started.
export const WAITING = new Set(['queued', 'waiting', 'pending', 'requested']);

// Job status → [kind, word]. Status and conclusion are GitHub's values.
// Unconfirmed jobs (SPEC.md §3.1): open locally, but GitHub has not
// confirmed them in its last three syncs, their run has finished or was read
// without them since, or GitHub is not syncing.
// They may have finished, so they never show an open-ended elapsed time.
const confirmedWhen = job => clockOrStamp(job.confirmed_at);

// Why, while GitHub sync is current, for the n jobs a line is about.
export const unconfirmedWhy = n => (n === 1
  ? 'Either its run is over and was not read again yet, or the last syncs did not see the job.'
  : 'Either their run is over and was not read again yet, or the last syncs did not see the jobs.');

// The full sentence, for the tooltip.
export function unconfirmedSince(job) {
  return job.confirmed_at ? `not confirmed since ${confirmedWhen(job)}` : 'never confirmed by GitHub';
}

// "Running? · as of 22:18 PT" (a full date when not today): the short cell text
// for an unconfirmed job, in place of "Running 17h". It may wrap; the full
// sentence is the tooltip.
// A last known job shows the time it had by the last sync, on one line: "Had
// waited 2m 00s", "Had run 5m 00s". The line above its table says as of when;
// the cell says it in its tooltip and to screen readers.
// A probably finished job (SPEC.md §3.1) says when its runner went idle.
export function unconfirmedCell(job) {
  if (job.probably_finished_at) {
    return h('span', { class: 'muted probably-finished', title: 'The agent reported this job\'s runner idle after the job started, so it has probably finished. GitHub still shows it in progress; the next sync brings the result.' },
      `Runner went idle ${clockOrStamp(job.probably_finished_at)}, waiting for GitHub to confirm`);
  }
  const running = job.status === 'in_progress', since = running ? job.started_at : job.released_at || job.created_at;
  if (job.last_known && job.confirmed_at && since) {
    const s = Math.max(0, (Date.parse(job.confirmed_at) - Date.parse(since)) / 1000), when = `as of ${confirmedWhen(job)}`;
    return h('span', { class: 'muted nowrap', title: `${running ? 'Running' : 'Waiting'} ${when}. GitHub sync is not current, so it may have ${running ? 'finished' : 'started'} since.` },
      `Had ${running ? 'run' : 'waited'} ${fmtDur(s)}`, h('span', { class: 'vh' }, `, ${when}`));
  }
  const word = running ? 'Running?' : 'Waiting?';
  return h('span', { class: 'muted unconfirmed', title: `${word.slice(0, -1)} as last seen, ${unconfirmedSince(job)}: GitHub has not confirmed this job in its last three syncs, or its workflow run has finished since, so it may be over.` },
    `${word} · ${job.confirmed_at ? `as of ${confirmedWhen(job)}` : 'never confirmed'}`);
}

export function jobState(job) {
  const st = job.status;
  if (job.probably_finished_at && st !== 'completed') return ['neutral', 'probably finished'];
  if (job.unconfirmed && st !== 'completed') return ['warn', st === 'in_progress' ? 'running?' : 'waiting?'];
  if (st === 'in_progress') return ['running', 'running'];
  if (WAITING.has(st)) return ['queued', st === 'queued' ? 'queued' : st];
  if (st === 'completed') {
    switch (job.conclusion) {
      case 'success': return ['pass', 'success'];
      case 'failure': return ['fail', 'failure'];
      case 'timed_out': return ['fail', 'timed out'];
      case 'cancelled': return ['cancelled', 'cancelled'];
      case 'skipped': return ['skipped', 'skipped'];
      case 'startup_failure': return ['fail', 'startup failure'];
      case 'action_required': return ['warn', 'action required'];
      case 'neutral': return ['neutral', 'neutral'];
      default: return ['neutral', job.conclusion || 'completed'];
    }
  }
  return ['neutral', st || 'unknown'];
}

export function jobPill(job) {
  const [k, w] = jobState(job);
  return pill(k, w);
}

// A machine marked as stopped on purpose (Machine.stopped, SPEC.md §3.2):
// neutral, its tip says who marked it and when.
const STOPPED_BY = { user: 'by a user', runners: 'because every runner is stopped or held', scaler: 'by the scaler' };
export const stopMarkDetail = st => `${STOPPED_BY[st.by] || `by ${st.by}`}, ${clockOrStamp(st.at)}`;
export const stoppedPill = st => pill('neutral', 'stopped',
  `Stopped on purpose: marked ${stopMarkDetail(st)}.`);

export function machinePill(status) {
  if (status === 'busy') return pill('running', 'busy');
  if (status === 'online') return pill('pass', 'online');
  if (status === 'offline') return pill('offline', 'offline');
  return pill('neutral', status || 'unknown');
}

// An observed runner that is not running and whose service is disabled (the
// server's RunnerState.StoppedOnPurpose, SPEC.md §3.2). Why it stopped is not known.
export const stoppedOnPurpose = r => !r.managed && !r.listener && r.service_state === 'disabled';
export const STOPPED_RULE = 'Stopped on purpose: the runner is not running and its service is turned off on its machine.';

export function runnerPill(r, machineOnline = true) {
  if (stoppedOnPurpose(r)) return pill('neutral', 'Stopped on purpose', STOPPED_RULE);
  if (r.failing) return pill('fail', 'failing', 'the keeper gave up restarting this runner');
  if (!machineOnline || !r.listener) return pill('offline', 'offline');
  if (r.busy) return pill('running', 'busy');
  return pill('pass', 'idle');
}

export function hintPill(level) {
  if (level === 'bad') return pill('fail', 'bad');
  if (level === 'warn') return pill('warn', 'warn');
  return pill('pass', 'ok');
}

// A job that runs or ran, on a runner GitHub gave no name for (or not yet).
// A cancelled or skipped job may never have had one: GitHub stamps a start
// on a job cancelled while queued.
export function unknownRunner(job) {
  return !job.ran_on && (job.status === 'in_progress' ||
    (job.status === 'completed' && !!job.started_at && !['cancelled', 'skipped'].includes(job.conclusion)));
}

// The fleet machine's name, or the job's provider (SPEC.md §3.1.1).
export function ranOnWord(job) {
  if (job.ran_on === 'fleet') return job.machine_name || 'fleet';
  const p = jobProvider(job);
  if (p === OWN_NO_AGENT) return [job.runner_name, OWN_NO_AGENT_ONE].filter(Boolean).join(' · ');
  return providerName(p);
}
