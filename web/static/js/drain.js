// Drain (SPEC.md §3.4, §7): one line per state, a chip with a shape and a
// word, and the runner lines of the Drain panel. Shared by Machines, machine
// detail and Overview. Only `drained` (fresh) ever says "safe to reboot".
// Every string is written with textContent.
import { h, fmtISO, ghLink } from './dom.js';
import { pill } from './status.js';
import { clock } from './clock.js';

// The one fixed line about running jobs (§3.4 "What the UI must say").
export const WAITS_LINE = 'Waits for running jobs to finish; never stops a running job';

export { clock };

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;
// Only managed runners hold a drain back; runners the agent only watches
// keep running and are never counted (#122).
const count = (d, ...states) => (d.runners || []).filter(r => r.managed !== false && states.includes(r.state)).length;

// The one plain line under the runners the agent only watches.
export const WATCHED_LINE = 'Runners this agent only watches keep running.';

// Runners that are not ours to stop: observed ones, and managed ones the
// agent could not verify (reported as listening or wrapper).
export const notOurs = r => !r.managed || r.state === 'listening' || r.state === 'wrapper';

function inProgressJobs(d) {
  let n = 0;
  for (const r of d.runners || []) if (r.managed !== false) for (const j of r.jobs || []) if (j.status === 'in_progress') n++;
  return n;
}

// The one line for a drain, without the stale suffix.
function baseLine(d) {
  switch (d.state) {
    case 'pending':
      if (d.reason === 'offline') return 'Drain requested: machine offline';
      if (d.reason === 'unsupported') return 'Agent too old to drain';
      return 'Waiting for agent acknowledgement';
    case 'draining': {
      if (d.reason === 'github_job') return `Draining: GitHub still shows ${plural(Math.max(1, inProgressJobs(d)), 'job', 'jobs')}`;
      const parts = [];
      const jobs = count(d, 'job'), stuck = count(d, 'stuck'), unsure = count(d, 'uncertain'), stopping = count(d, 'stopping');
      if (jobs) parts.push(`${plural(jobs, 'job', 'jobs')} running`);
      if (stuck) parts.push(`${plural(stuck, 'runner', 'runners')} did not stop`);
      if (unsure) parts.push(`${plural(unsure, 'stop', 'stops')} not confirmed`);
      if (stopping) parts.push(`stopping ${plural(stopping, 'runner', 'runners')}`);
      return parts.length ? `Draining: ${parts.join(' · ')}` : 'Draining';
    }
    case 'idle': {
      if (d.reason === 'limited_view') return "Idle as far as visible · cannot see other users' processes";
      if (d.reason === 'quiet') return 'Idle now · confirming for 60 s';
      if (d.reason === 'launcher') return 'Idle now · a runner launcher with no known runner is still running';
      const listening = count(d, 'listening'), wrappers = count(d, 'wrapper');
      if (d.reason === 'listening' || (!d.reason && listening)) return `Idle now · stop ${plural(listening || 1, 'listening runner', 'listening runners')}`;
      if (d.reason === 'wrapper' || (!d.reason && wrappers)) {
        const n = wrappers || 1;
        return `Idle now · ${n === 1 ? "1 runner's wrapper" : `${n} runners' wrappers`} still running`;
      }
      return 'Idle now';
    }
    case 'drained':
      // A stale drained is last known, never safe.
      if (d.stale) return 'Drained';
      if (d.reason === 'rebooted') return 'Drained · rebooted: undrain to return';
      if (d.observed_jobs > 0) return `Drained · ${observedJobsLine(d.observed_jobs)}`;
      return 'Drained: safe to reboot';
    case 'overridden':
      return `Undrained locally ${clock(d.reported_at)}`.trim();
    default:
      return d.state || 'Drain';
  }
}

// The full one line: the state, plus "· offline, last known HH:MM PT" when stale.
export function lineOf(d) {
  if (!d) return '';
  const base = baseLine(d);
  if (!d.stale) return base;
  const at = clock(d.reported_at || d.drained_at);
  return `${base} · offline, last known${at ? ' ' + at : ''}`;
}

// Shape per state; the word is always the line itself.
function kindOf(d) {
  if (d.stale) return 'offline';
  switch (d.state) {
    case 'pending': return d.reason === 'unsupported' ? 'warn' : 'queued';
    case 'draining': return count(d, 'stuck', 'uncertain') ? 'warn' : 'running';
    case 'idle': return 'neutral';
    case 'drained': return d.reason === 'rebooted' || d.observed_jobs > 0 ? 'warn' : 'pass';
    case 'overridden': return 'warn';
    default: return 'neutral';
  }
}

// One plain line: runners the agent only watches that a reboot would cut off.
export function observedJobsLine(n) {
  return n === 1 ? '1 runner this agent only watches is running a job; a reboot would interrupt it'
    : `${n} runners this agent only watches are running a job; a reboot would interrupt them`;
}

// Whether the one rule holds as shown: fresh `drained`, and no runner the
// agent only watches is mid-job (#122).
export const safeToReboot = d => !!d && d.state === 'drained' && !d.stale && !(d.observed_jobs > 0);

// Whether a drain holds the machine's runners. One undone on the machine
// itself ("Undrained locally") holds nothing: they serve, and are down with
// the machine. The one rule of Machines and Overview, as the server's
// drainHolds.
export const drainHolds = m => !!m.drain && m.drain.state !== 'overridden';

// The drain chip for a machine, or null while it serves. Returning shows
// until the agent reports the undrain.
export function drainChip(m) {
  const d = m.drain;
  if (d) {
    const title = d.stale && d.reported_at ? `Last report ${fmtISO(d.reported_at)}` : null;
    const el = pill(kindOf(d), lineOf(d), title || lineOf(d));
    el.classList.add('drain-pill');
    el.setAttribute('data-drain', d.state);
    return el;
  }
  if (m.returning) {
    const el = pill('queued', 'Returning: waiting for agent');
    el.classList.add('drain-pill');
    el.setAttribute('data-drain', 'returning');
    return el;
  }
  return null;
}

export const untilWords = until => (until === 'reboot' ? 'Until the next reboot' : until === 'undrain' ? 'Until I undrain' : '');

// One runner's state words (§7 Drain panel).
export function runnerWords(r, fallback = 'not reported yet') {
  switch (r.state) {
    case 'job': return 'job running';
    case 'stopping': return 'stopping';
    case 'stuck': return 'did not stop: stop it yourself';
    case 'uncertain': return 'stop not confirmed: stop it yourself';
    case 'stopped':
      // A stop whose time the agent's clock correction made unreliable.
      if (r.time_uncertain) return 'stopped · time uncertain';
      return r.signalled_at ? `stopped ${clock(r.signalled_at)}` : 'stopped';
    case 'listening': return 'still listening';
    case 'wrapper': return 'wrapper still running';
    default: return r.state || fallback;
  }
}

const RUNNER_KIND = { job: 'running', stopping: 'queued', stuck: 'warn', uncertain: 'warn', stopped: 'offline', listening: 'warn', wrapper: 'warn' };

// Job links: GitHub URLs only (ghLink renders anything else as text).
function jobLinks(jobs) {
  return (jobs || []).map(j => h('span', { class: 'drain-job' }, ghLink(j.html_url, j.name || `job ${j.id}`)));
}

// One line per runner: name, managed or read-only, state, job links, and a
// possible interruption on its own line.
export function runnerLine(r, { fallback } = {}) {
  const jobs = r.jobs || [];
  const main = h('div', { class: 'drain-runner-main' },
    r.name ? h('span', { class: 'mono' }, r.name) : h('span', { class: 'muted' }, 'Unnamed runner'),
    h('span', { class: ['chip', r.managed ? null : 'quiet'] }, r.managed ? 'Managed' : 'Read-only'),
    pill(r.managed ? RUNNER_KIND[r.state] || 'neutral' : 'neutral', runnerWords(r, fallback)),
    r.state === 'job' && jobs.length ? jobLinks(jobs) : null);
  let interrupt = null;
  if (r.interrupted) {
    const at = r.time_uncertain ? '· time uncertain' : clock(r.signalled_at);
    const what = jobs.length ? `check ${plural(jobs.length, 'job', 'jobs')}` : "check this runner's jobs";
    interrupt = h('div', { class: 'drain-interrupt' },
      pill('warn', `Possible interruption${at ? ' ' + at : ''}: ${what}`),
      r.state !== 'job' ? jobLinks(jobs) : null);
  }
  return h('li', { class: 'drain-runner', 'data-scope': `drain-runner:${r.root_hash}` }, main, interrupt);
}

// The one line for an Overview.draining entry (DrainSummary has counts, not
// runners). The machine's full drain, when loaded, gives the same line as
// the Machines page instead.
// The row's line, from the summary alone and without the stale suffix: a
// stale row carries its own "last known HH:MM PT" label (staleLabel).
export function summaryLine(sum) {
  const d = { ...sum, runners: [] };
  if (sum.state === 'draining' && sum.reason !== 'github_job') {
    return sum.waiting ? `Draining: waiting for ${plural(sum.waiting, 'runner', 'runners')}` : 'Draining';
  }
  if (sum.state === 'idle' && (sum.reason === 'listening' || sum.reason === 'wrapper')) {
    d.runners = Array.from({ length: sum.listening || 1 }, () => ({ state: sum.reason }));
  }
  return baseLine(d);
}

// "last known 14:02 PT" for a stale summary, else null.
export function staleLabel(sum) {
  if (!sum.stale) return null;
  const at = clock(sum.reported_at);
  return at ? `last known ${at}` : 'last known';
}

// A summary's shape, the same as its chip's.
// Overview's own response is the authority for its rows: the parallel
// Machines response can be from a different moment, so it never decides the
// state, the words or the shape here.
export function summaryKind(sum) {
  return kindOf({ ...sum, runners: [] });
}
