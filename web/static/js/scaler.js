// Start and stop of machines that exist (SPEC.md §3.10): the Settings card.
// One job: see whether machines are started and stopped by themselves, and
// switch that off in one click. The server decides and checks; this shows it.
import { h, fmtDur, na } from './dom.js';
import * as kit from './kit/index.js';
import * as ui from './ui.js';
import { api } from './api.js';
import { confirmPassword } from './confirmpw.js';
import { clockOrStamp } from './clock.js';
import { dots, fig, figures } from './cardparts.js';

// put replaces what el holds. replaceChildren would write a null out as text.
const put = (el, ...kids) => el.replaceChildren(...kids.filter(Boolean));

const usd = v => `$${Number(v).toFixed(2)}`;
const minutes = s => `${+(s / 60).toFixed(2)} min`;

// live: machines are really started or stopped.
const live = s => !!(s.stop_enabled || s.start_enabled);
// anythingOn: there is something for "Switch off" to end, the dry run too.
export const anythingOn = s => s.mode !== 'off' || live(s);

export const STALE = 'GitHub\'s list is too old, nothing is started or stopped';

// decided: the server has made a decision in this mode. Before the first one,
// and while the mode is off, it sends no machines on, no cost and no machine
// list (scalerStatus in internal/server/scaler.go): the zeros and the empty
// list it sends then are not figures.
// since: when the mode last changed, as far as the page knows. A
// decision from before that is of another mode: after switching off and
// starting the dry run again, the server still has the old one.
export const decided = (st, since = 0) => !!st && !!st.as_of && !(Date.parse(st.as_of) < since);

// scalerState is the first line: the word, what is on, and the machines on
// with the most allowed (not the number listed). s: the settings. st: the
// status, null while it is not known. The count is there only once decided.
export function scalerState(s, st = null, since = 0) {
  const word = live(s) ? 'On' : s.mode === 'dry_run' ? 'Dry run' : 'Off';
  const what = !live(s) ? (s.mode === 'dry_run' ? 'nothing is started or stopped' : null)
    : s.stop_enabled && s.start_enabled ? 'starts and stops' : s.stop_enabled ? 'stops only' : 'starts only';
  const on = decided(st, since) ? `${st.on} ${st.on === 1 ? 'machine' : 'machines'} on, at most ${st.max_on}` : null;
  return { word, parts: [what, on].filter(Boolean) };
}

// scalerGates is what the card itself can see that keeps starts and stops
// off, in the server's own words. The server checks more (Azure, GitHub, the
// job history) and says so when asked. names: machine id → name.
export function scalerGates(set, limit, names = {}) {
  const out = [];
  if (set.mode !== 'dry_run') out.push('The dry run is not on.');
  if (!set.machines.length) out.push('No machines are listed.');
  if (!set.tag) out.push('No tag is set. A machine without the tag is never started or stopped.');
  if (!(limit > 0)) out.push('No daily limit is set.');
  const a = set.azure || {};
  if (!a.tenant_id || !a.client_id || !a.cert_file || !a.key_file) out.push('Azure is not set up.');
  for (const m of set.machines) if (!m.azure_id) out.push(`${names[m.machine_id] || 'A machine'} has no Azure id.`);
  return out;
}

// The two tables use the class of the cloud VM table: on a narrow screen a row
// is stacked, each cell under its column's name.

// TO_DO is what to do about a refusal of the server (SPEC.md §3.10, "Turning
// it on and off"). The server's own sentence says what is wrong. Where it also
// says what to do (github_login, changed, action_open), nothing is added.
const SET = 'on the dashboard machine with “agentsmith server scaler set”';
const TO_DO = {
  scaler_no_machines: `List the machines ${SET}.`,
  scaler_no_tag: `Set the tag ${SET}.`,
  scaler_no_limit: 'Set a daily limit in the “Machine costs” card below.',
  scaler_github: 'See the GitHub card above, and try again when GitHub can be read.',
  scaler_history: 'The server\'s log says why. Try again later.',
  scaler_azure: `Fix that Azure setting ${SET}. The certificate and key are described in docs/azure-power.md.`,
  scaler_azure_id: `Give it its Azure resource id ${SET}.`,
  scaler_guard: 'Whoever keeps the shutdown times moving on has to repair that. When it is waiting for a renewal, try again in about 20 minutes. See docs/azure-power.md.',
  scaler_azure_read: 'Check in Azure that the role is assigned on that machine and that the certificate is still valid, then try again.',
};
// refusalWords is the server's reason for a refusal with what to do about it.
const SAYS_IT = ['scaler_github_login', 'scaler_changed', 'scaler_action_open'];
export const refusalWords = err => [String(err.message || 'The server refused.').replace(/\.?$/, '.'),
  SAYS_IT.includes(err.code) ? null : TO_DO[err.code] || 'Try again; if it stays, the server\'s log says more.'].filter(Boolean).join(' ');

const MACHINE_STATE = {
  off: 'Off', starting: 'Starting', stopping: 'Stopping', would_start: 'Would start', would_stop: 'Would stop', idle: 'Idle', busy: 'Busy',
  draining: 'Draining', busy_unknown: 'Can\'t read, never stopped', power_unknown: 'Power not known',
};

// REASON is why a machine was not started or not stopped (internal/scaler),
// and the server's own codes. A code without words is shown as it is.
const REASON = {
  jobs_stale: 'GitHub\'s list of waiting jobs is too old',
  queue_not_read: 'not every waiting job is known',
  runners_stale: 'GitHub\'s list of runners is too old',
  offers_unknown: 'can\'t read what it offers, so it is left alone',
  wake_labels: 'the requested labels cannot start this machine',
  route_covered: 'a matching runner is free or starting',
  held: 'held by a label',
  hands_off: 'the owner has not authorized this machine',
  reserved: 'kept for one kind of work',
  draining: 'being taken out of service',
  busy_unknown: 'can\'t read whether it is idle',
  power_unknown: 'can\'t tell whether it is on or off',
  price_unknown: 'no price set',
  start_failed: 'it did not come on lately',
  stop_failed: 'it did not go off lately',
  not_idle: 'working, or not idle long enough',
  work_waits: 'work waits that it could take',
  not_listed: 'not on the list',
  stopping: 'it is being stopped',
  no_machine: 'no listed machine that is off fits',
  max_on: 'most machines on reached',
  max_usd: 'daily limit reached',
  no_limit_set: 'no daily limit set',
  spend_unknown: 'today\'s cost is not known',
  min_on: 'kept on as the minimum',
  history_unknown: 'can\'t read what jobs asked for',
  last_on: 'the last one on for its jobs',
  // The server's last check before it sends (internal/server/scaler_act.go).
  switched_off: 'switched off',
  no_hold: 'waits until its runners can get no new jobs',
  hold_open: 'its job labels are not known to be back yet',
  azure_unreadable: 'Azure can\'t be read',
  tag_missing: 'the machine lacks the tag in Azure',
  power_changed: 'its power state changed meanwhile',
  // The machine's own shutdown time in Azure (internal/server/scaler_guard.go).
  guard_unreadable: 'its shutdown time in Azure can\'t be read',
  guard_off: 'it has no shutdown time in Azure, or that is turned off',
  guard_wrong: 'its shutdown time in Azure is not a daily one in UTC for this machine',
  guard_short: 'too little time is left until Azure shuts it down',
  guard_waiting: 'waiting to see its shutdown time in Azure renewed once, which takes up to about 20 minutes',
  guard_stale: 'its shutdown time in Azure was not renewed in the last 40 minutes',
  github_login: 'GitHub is read with a personal login',
  github_unreadable: 'GitHub can\'t be read',
  too_much_to_read: 'making room would need too many reads at GitHub first',
  job_gone: 'no job needs this start any more: none still waits, or another start covers it',
  job_not_checked: 'its jobs could not be checked in time; a later decision goes on',
  server_error: 'the server failed; its log says more',
};
export const reasonWords = code => REASON[code] || code;
// The detail of queue_not_read is the server's words for why, made for the end of a sentence.
// That of guard_unreadable is Azure's code.
const POWER = {
  agent_refused: 'this server refuses its agent', no_runners: 'no runner of it is known', job_in_progress: 'GitHub shows a job on it',
  runner_not_listed: 'GitHub\'s list lacks a runner of it', idle_not_shown: 'it went silent before it showed itself idle', list_old: 'GitHub\'s list is too old',
};
const DETAIL = { power_unknown: detail => POWER[detail] || detail, queue_not_read: detail => detail, guard_unreadable: detail => ERROR[detail] || detail };
const reasonWith = (code, detail) => reasonWords(code) + (DETAIL[code] && detail ? `: ${DETAIL[code](detail)}` : '');

// HOLD is what keeps a machine from its stop, or why it was let go, for the end
// of a sentence (internal/server/stop_hold_judge.go). d: the runner or the
// repository it is about, '' when that is not known.
const runner = d => (d ? `runner ${d}` : 'a runner'), where = d => (d ? ` in ${d}` : '');
// size reads the four numbers of the last check before a stop: the requests that it needs at
// least, how many it can ever have, the repositories that may use the runners, and the runs
// that are open there. null when there are none. load says the last two.
const size = d => (/^\d+(\/\d+){3}$/.test(d) ? d.split('/').map(Number) : null);
const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;
const load = ([, , repos, runs]) => `(${plural(repos, 'repository', 'repositories')} may use its runners, ${plural(runs, 'run is', 'runs are')} open there)`;
const tooSlow = z => `GitHub answered too slowly${z ? `; its last check needs at least ${plural(z[0], 'answer', 'answers')} within seconds ${load(z)}` : ' for its last check'}`;
const tooBig = z => (!z ? 'its last check needs more requests to GitHub in one go than can ever be spared'
  : !z[1] ? 'its last check needs GitHub, and the limit on requests an hour leaves none for it' // so nobody knows the load
    : `its last check needs at least ${plural(z[0], 'request', 'requests')} to GitHub in one go, and at most ${z[1]} can ever be spared ${load(z)}`);
const HOLD = {
  labels_on: d => `labels other than stop-hold on ${runner(d)}`,
  no_label: d => `no label at all on ${runner(d)}, which GitHub refuses; it needs stop-hold`,
  labels_unknown: d => `GitHub does not say which labels ${runner(d)} has`,
  read_failed: d => `GitHub could not be read whole${d ? ` for ${d.replace(/:\d+$/, '')}` : ''}`, // an organization's runner group has its number
  too_much_to_read: () => 'there is too much to read at GitHub at once',
  read_too_slow: d => tooSlow(size(d)),
  read_gap: () => 'GitHub was not read for over 90 seconds',
  clock_back: () => 'the server\'s clock was set back',
  server_restarted: () => 'the server was restarted',
  repos_changed: () => 'other repositories may use its runners now',
  job_unclear: d => `GitHub does not say what became of a job${where(d)}`,
  run_without_jobs: d => `a run${where(d)} just began and shows no jobs yet`,
  agent_unclear: () => 'its agent does not show every runner idle',
  job_waits: d => `a job${where(d)} needs this machine`,
  approval_waits: d => `a job${where(d)} that this machine could run waits for approval; approve or reject it`,
  job_ended: d => `a job${where(d)} that this machine could have run ended without a runner`,
  run_deleted: d => `a run${where(d)} was deleted, so nobody can say which jobs it had`,
  runner_busy: d => (d.includes('/') ? `one of its runners has or had a job${where(d)}` : `${runner(d)} has or had a job`),
  runner_changed: d => `${runner(d)} is gone, new or registered again`,
  repo_runner: d => `${runner(d)} belongs to a repository; only runners of an organization can be held`,
  held_enough: () => 'as many machines as allowed are held already',
  runner_unknown: d => (d ? `runner ${d} was not found at GitHub` : 'its agent reports no runner'),
  own_labels: d => `${runner(d)} has GitHub's own labels, which can't be taken off; register it again without them`,
  group_open: d => `its runner group${d ? ` ${d}` : ''} is not limited to selected repositories, so a job can come from any`,
  group_unknown: d => `it is not known in which runner group ${runner(d)} is`,
  repo_not_watched: d => `its runners may get jobs from ${d || 'a repository'}, which AgentSmith does not watch`,
  no_job_labels: d => `${runner(d)} has no job labels, so nobody can tell which jobs need it`,
  held_already: d => `${runner(d)} already has the label stop-hold, so its job labels are not known`,
  queue_interval: () => 'waiting jobs are read less often than every 90 seconds',
  check_too_big: d => tooBig(size(d)),
  too_long: d => `15 minutes passed${d ? `; last reason: ${holdReason(d)}` : ''}`,
  switched_off: () => 'stops were switched off, or it left the list',
  not_wanted: d => `it is not due any more${d ? ` (${reasonWords(d)})` : ''}`,
  stopped: () => 'the stop is over',
};
export const holdReason = (code, d = '') => (HOLD[code] ? HOLD[code](d) : reasonWords(code));

// holdWords is what a machine waits for before its stop, or why it was not
// stopped; '' when there is nothing to say. x: ScalerHold.
export function holdWords(x) {
  const why = x.why ? holdReason(x.why, x.detail) : '', again = x.again ? holdReason(x.again, x.again_detail) : '';
  const say = (...parts) => parts.filter(Boolean).map(p => `${p[0].toUpperCase()}${p.slice(1)}.`).join(' ');
  if (x.phase === 'hold' && x.off_at) {
    const all = x.wait_s / 60, gone = Math.min(Math.floor((x.off_s || 0) / 60), all);
    return say(`labels off since ${clockOrStamp(x.off_at)}, ${gone} of ${all} minutes`, why && `no stop yet: ${why}`, again && `the wait began again: ${again}`);
  }
  if (x.phase === 'hold') {
    const why1 = x.why === 'labels_on' && !x.detail ? '' : why; // just asked for: of course they are on
    return say(`waits until its job labels are off${again && again === why ? ' again' : ''}${why1 && `: ${why1}`}`, again !== why && again && `the wait began again: ${again}`);
  }
  if (x.phase === 'stop_sent') return say(`the stop was sent at ${clockOrStamp(x.since)}`);
  const gone = x.gone || [], over = x.why === 'stopped';
  if (x.phase === 'closed' && over && !gone.length) return '';
  return say(over ? why : `not stopped: ${why || 'no reason recorded'}`,
    x.phase === 'release' && 'waits until its job labels are back',
    x.phase === 'closed' && !over && `left alone until ${clockOrStamp(x.until)}`,
    gone.length && `${gone.length > 1 ? 'runners' : 'runner'} ${gone.join(', ')} ${gone.length > 1 ? 'are' : 'is'} no longer registered at GitHub`);
}

// How a row ended, when that says it all.
const ENDED = { on: 'Came on', done: 'Done', off: 'Went off', gone: 'The VM no longer exists' };
const STAGE = { sent: 'Sent', starting: 'Starting', stopping: 'Stopping', confirmed: 'Confirmed' };
// ERROR is the last error of a row in words: the server's own two, and
// Azure's as internal/azurepower names them. Another is shown as it is.
const ERROR = {
  owner_confirmed_failed: 'the owner confirmed failure', check_expired: 'the last check expired',
  no_effect: 'it had no effect', listener_missing: 'two checks at least a minute apart found no runner for the job', operation_failed: 'Azure accepted it and then did not finish it', fell_back: 'Azure turned it off again', turned_off: 'it was on and then turned off, perhaps by a person',
  credential: 'Azure refuses the sign-in', forbidden: 'Azure does not allow it', not_found: 'Azure does not know the VM',
  rate_limited: 'Azure asks to wait', conflict: 'Azure is doing something else with the VM', locked: 'a read-only lock in Azure is on the VM', unavailable: 'Azure gave no clear answer', invalid: 'Azure refuses the request',
};
const why = code => ERROR[code] || reasonWords(code);

// actionResult is how a recorded decision went, in a word or two. How it
// ended comes first: the server keeps the last error also on a row that
// worked in the end or is still open, so an error alone says nothing.
export function actionResult(a) {
  if (a.refused) return `Not done: ${reasonWith(a.refused, a.detail)}`;
  if (a.lost_job) return `Job lost: ${a.lost_job}`;
  if (a.ended === 'failed') return `Failed: ${a.error ? why(a.error) : 'no reason recorded'}`;
  // Not sent again, and a stop given up because the machine got work: the reason is in error.
  if (a.ended === 'dropped') return a.error ? `Not sent: ${why(a.error)}` : 'Not sent again';
  if (a.ended === 'work') return a.error ? `Not stopped: ${why(a.error)}` : 'Not stopped: it worked again';
  if (a.ended === 'on' && a.error === 'listeners_short') return 'Came on without a runner for every job';
  // The machine left the list, or the mode was turned off before every job had
  // a runner: no success.
  if (a.ended === 'done' && a.kind === 'auto' && a.action === 'start') return 'Closed, not known whether a runner came back for every job';
  if (a.ended) return ENDED[a.ended] || a.ended;
  if (a.kind === 'dry_run') return 'Dry run';
  return STAGE[a.stage] || a.stage || 'Decided';
}

// listAge is when GitHub's list of waiting jobs was read and how old it was
// at the decision; null before the first read and while the mode is off.
export const listAge = st => (st.queue_read_at ? `GitHub's list read ${clockOrStamp(st.queue_read_at)}${typeof st.queue_age_s === 'number' ? `, ${fmtDur(st.queue_age_s)} old` : ''}` : null);

// time formats a timestamp for the actions table. Every part (date, clock,
// zone) stays unbroken while wrapping at spaces, so dated and long offset
// zones fit inside the Settings column without overflowing.
function time(t) {
  if (!t) return na();
  const s = clockOrStamp(t), i = s.indexOf(', '), rest = i < 0 ? s : s.slice(i + 2), j = rest.indexOf(' ');
  const clock = j < 0 ? rest : [h('span', { class: 'nowrap' }, rest.slice(0, j)), ' ', h('span', { class: 'nowrap' }, rest.slice(j + 1))];
  return h('span', { class: 'scaler-time' }, ...(i < 0 ? [] : [h('span', { class: 'scaler-day' }, s.slice(0, i + 1)), ' ']), ...(Array.isArray(clock) ? clock : [clock]));
}

// details is the folded part. st: null while the state is not known. names:
// machine id → name, as far as the card has seen them. age: a sentence on how
// old all of it is, when it is.
function details(set, st, limit, names, since, age) {
  const known = decided(st, since), name = id => names[id] || id;
  const numbers = figures([
    fig('scaler-wait', minutes(set.wait_s), 'Wait before a start'),
    fig('scaler-idle', minutes(set.idle_s), 'Idle before a stop'),
    fig('scaler-step', String(set.step), 'At a time'),
    fig('scaler-max', String(set.max_on), 'Most on'),
    fig('scaler-limit', limit > 0 ? usd(limit) : null, 'Daily limit'),
    fig('scaler-today', known ? usd(st.usd_today) : null, 'Today, estimate', known && limit > 0 && st.usd_today >= limit ? 'high' : null),
    known && st.dry_run_usd_today > 0 ? fig('scaler-dry-usd', usd(st.dry_run_usd_today), 'Dry run today, counts too') : null,
  ]);
  // What today's figure leaves out, and a clock that was set back.
  const notes = !known ? [] : [
    st.no_price.length ? `Without a price, so not in today's cost and never started: ${st.no_price.map(name).join(', ')}.` : null,
    st.not_recorded.length ? `Hours are missing for ${st.not_recorded.map(name).join(', ')}: today's cost may be too low.` : null,
    st.clock_set_back_at ? `The server's clock was set back; decisions go on from ${clockOrStamp(st.clock_set_back_at)}.` : null,
  ].filter(Boolean);
  const machines = known && st.machines.length ? ui.table([
    { label: 'Machine', cell: m => m.name },
    { label: 'State', cell: m => (m.hold && m.hold.phase === 'hold' ? 'Waiting to stop' : MACHINE_STATE[m.state] || m.state) },
    { label: 'Idle', num: true, cell: m => (m.idle_s ? fmtDur(m.idle_s) : na()) },
    { label: '$ an hour', num: true, cell: m => (typeof m.usd_per_hour === 'number' ? usd(m.usd_per_hour) : na()) },
  ], st.machines, { rowKey: m => `scaler-machine:${m.machine_id}`, cls: 'burst-vms' })
    : h('p', { class: 'small muted', 'data-scope': 'scaler-machines-none' }, !set.machines.length ? 'No machines are listed.'
      : `${set.machines.length} listed. ${set.mode === 'off' ? 'No decision is made about them while this is off, so their state is not known here.' : 'Their state is not known yet.'}`);
  const actions = st && st.actions.length ? ui.table([
    { label: 'Machine', cell: a => names[a.machine_id] || na() },
    { label: 'Action', cell: a => (a.action === 'stop' ? 'Stop' : 'Start') },
    { label: 'Due', num: true, cell: a => time(a.due_at) },
    { label: 'Decided', num: true, cell: a => time(a.at) },
    { label: 'Sent', num: true, cell: a => time(a.sent_at) },
    { label: 'Confirmed', num: true, cell: a => time(a.confirmed_at) },
    { label: 'Result', cell: actionResult },
  ], st.actions.slice(0, 10), { rowKey: a => `scaler-action:${a.id}`, cls: 'burst-vms scaler-actions' }) : h('p', { class: 'small muted' }, st ? 'None yet.' : 'Not known.');
  const holds = known ? st.machines.filter(m => m.hold).map(m => ({ id: m.machine_id, name: m.name, words: holdWords(m.hold) })).filter(x => x.words) : [];
  // What a machine waits for says more than that it has no hold.
  const held = known && Array.isArray(st.refusals) ? st.refusals.filter(r => r.reason !== 'no_hold' || !holds.some(x => x.id === r.machine_id)).slice(0, 10) : [];
  const hold = set.hold_labels.length ? h('span', { class: 'cap-labels' }, set.hold_labels.map(l => h('span', { class: 'chip' }, l))) : h('span', { class: 'small muted' }, 'None.');
  // stat-sub lays the figures out in a row; ca-list is what lets a table stack
  // in a narrow card (settings.css).
  const stack = t => (t.classList.contains('table-wrap') ? h('div', { class: 'ca-list' }, t) : t);
  return [age ? h('p', { class: 'small', 'data-scope': 'scaler-age' }, age) : null, numbers ? h('div', { class: 'stat-sub' }, numbers) : null, notes.length ? h('ul', { class: 'small', 'data-scope': 'scaler-notes' }, notes.map(t => h('li', null, t))) : null, h('h3', null, 'Machines'), stack(machines),
    holds.length ? h('h3', null, 'Before a stop') : null,
    holds.length ? h('p', { class: 'small muted' }, 'A machine is stopped only after its runners could get no new job for some minutes. The program that manages the runners takes their job labels off at GitHub for that, and puts them back afterwards. AgentSmith only checks.') : null,
    holds.length ? h('ul', { class: 'small', 'data-scope': 'scaler-holds' }, holds.map(x => h('li', null, `${x.name}: ${x.words}`))) : null,
    h('h3', null, 'Hold labels'), h('p', { class: 'small' }, hold, ' ', h('span', { class: 'muted' }, 'A machine whose runner has one of these labels is left alone.')),
    held.length ? h('h3', null, 'Not done now') : null,
    held.length ? h('ul', { class: 'small', 'data-scope': 'scaler-refusals' }, held.map(r => h('li', null, `${r.action === 'stop' ? 'Stop' : 'Start'}${names[r.machine_id] ? ` of ${names[r.machine_id]}` : ''}: ${reasonWith(r.reason, r.detail)}`))) : null,
    h('h3', null, 'Last actions'), stack(actions)];
}

// An answer that is no ScalerStatus, such as a proxy's page, is a failed read.
// alerts are those shown as a list: all but the one the stale line already says.
const alerts = v => v.alerts.filter(a => !(v.stale && a.code === 'jobs_stale'));
const usable = s => !!s && typeof s.mode === 'string' && [s.machines, s.actions, s.alerts, s.no_price, s.not_recorded].every(Array.isArray);
// signedOut: the server itself says that the session is gone. A 403 is not
// that: a proxy in front may send one too.
const signedOut = err => !!err && err.status === 401 && err.code !== 'wrong_password';
// lost: the change was sent and the server gave no clear no (as burst.js has
// it): no answer, an answer that can't be read, or a 5xx of anything on the
// way. It may have been done.
const lost = err => !(err && err.status >= 400 && err.status < 500);
const sentence = (err, none) => String((err && err.message) || none).replace(/\.?$/, '.');

const OFF_HELP = 'Nothing new is started or stopped. What was already sent to Azure finishes.';
// offHelp is what "Switch off" does in this state, said next to it. Switching
// off sets the mode to off, so a dry run ends with it; that is said only where
// the dry run is what the card shows.
export const offHelp = s => (live(s) ? OFF_HELP : s.mode === 'dry_run' ? 'This ends the dry run and its log of what it would start and stop. Nothing is started or stopped now either.'
  : 'The state is not known now. This switches it off, whatever it is.');
const OFF_CMD = 'echo \'{"mode":"off"}\' | agentsmith server scaler set';
const OFF_FAILED = `Machines may still be started and stopped. Try again. If it keeps failing, run this on the dashboard machine: ${OFF_CMD}`;
const NOT_KNOWN = 'Whether it is switched off is not known until the state is read again.';
const WHY = 'Asked again so a signed-in browser alone cannot start or stop machines.';
const EVERY_MS = 15e3; // between two reads of the state while the page is visible
const OFF_LIMIT_MS = 10e3; // how long "Switch off" waits for its answer
const READ_LIMIT_MS = 10e3; // and a read of the state; then it is a failed read

// sendOff sends the mode off, alone: no password, and the server looks at
// neither Azure nor GitHub for it. It waits limitMs at most. → ['ok', the
// stored scaler settings], ['err', why] or ['late', the request, still on
// its way].
async function sendOff(limitMs) {
  const req = api.patchSettings({ scaler: { mode: 'off' } }).then(out => {
    if (!out || !out.scaler || typeof out.scaler.mode !== 'string') throw new Error('The answer could not be read.');
    return ['ok', out];
  }, e => ['err', e]).catch(e => ['err', e]);
  let timer;
  const late = new Promise(r => { timer = setTimeout(() => r(['late', req]), limitMs); });
  const out = await Promise.race([req, late]);
  clearTimeout(timer);
  return out;
}

// offWords is what to say after sendOff: [kind, text].
function offWords(how, x, limitMs) {
  if (how === 'late') return ['err', `No answer after ${limitMs / 1000} seconds. ${NOT_KNOWN} ${OFF_FAILED}`];
  if (how === 'err' && signedOut(x)) return ['err', 'Not switched off: you are signed out. Sign in again, then switch off.'];
  if (how === 'err' && lost(x)) return ['err', `${sentence(x, 'No answer')} ${NOT_KNOWN} ${OFF_FAILED}`];
  if (how === 'err') return ['err', `Not switched off: ${sentence(x, 'The server refused')} ${OFF_FAILED}`];
  if (x.scaler.mode !== 'off') return ['err', `Not switched off: the server answered, but its mode is “${x.scaler.mode}”. ${OFF_FAILED}`];
  return ['ok', `Switched off. ${OFF_HELP}`];
}

// handover is what the stand-in panel said about its switch-off while the
// settings were loading: the card that replaces it says it again, and its
// first read says how it went.
let handover = null;
const HANDOVER_MS = 60e3;

// scalerOffPanel stands in for the card when the settings can't be loaded at
// all, or take long (loading): the state is not known, and switching off
// must still be possible.
export function scalerOffPanel({ offLimitMs = OFF_LIMIT_MS, loading = false } = {}) {
  const msg = h('div', { class: 'msg', id: 'scaler-said', role: 'status', 'aria-live': 'polite', tabindex: '-1' });
  const b = h('button', { class: 'btn danger', type: 'button', id: 'scaler-off' }, 'Switch off');
  b.addEventListener('click', async () => {
    if (b.disabled) return;
    b.disabled = true;
    msg.className = 'msg';
    msg.textContent = 'Switching off…';
    let over;
    el.busy = new Promise(r => { over = r; });
    const [how, x] = await sendOff(offLimitMs), [kind, text] = offWords(how, x, offLimitMs);
    b.disabled = false;
    msg.className = `msg ${kind}`;
    msg.textContent = text;
    // The card that takes this panel's place goes on from here.
    if (loading) handover = { kind, text, at: Date.now() };
    el.busy = null;
    over();
  });
  const el = h('section', { class: 'panel', id: 'scaler', 'data-scope': 'panel:Start and stop machines' },
    h('div', { class: 'panel-head' }, h('h2', null, 'Start and stop machines')),
    h('div', { class: 'panel-body' },
      h('p', { 'data-scope': 'scaler-state' }, dots([h('strong', null, 'Not known now'), loading ? 'the settings are still loading' : 'the settings can\'t be loaded'])),
      h('div', { class: 'burst-state' }, msg,
        h('div', { class: 'row' }, b, h('span', { class: 'small muted', 'data-scope': 'scaler-off-help' }, 'This switches the start and stop of machines off, whatever its state is. No password.')),
        h('p', { class: 'small muted' }, 'On the dashboard machine the same is: ', h('code', null, OFF_CMD)))));
  el.busy = null; // a promise while its switch-off is out
  return el;
}

// scalerCard is the Settings card. demo: a demo server, where nothing can be
// changed. everyMs: how often the state is read again, 0 for never (tests).
export function scalerCard(store, ctx, { demo = false, everyMs = EVERY_MS, offLimitMs = OFF_LIMIT_MS, readLimitMs = READ_LIMIT_MS } = {}) {
  // One message element for good: a screen reader announces a change in it.
  const msg = h('div', { class: 'msg', id: 'scaler-said', role: 'status', 'aria-live': 'polite', tabindex: '-1' });
  // okFor: what was on when the last good news was said. A read that finds
  // something else takes the message away: "Switched off." must not stand
  // under a card that another tab turned on again.
  let okFor = '';
  const onNow = () => { const s = store.st.scaler; return JSON.stringify([s.mode, s.stop_enabled, s.start_enabled]); };
  const say = (kind, text) => { msg.className = `msg ${kind}`; msg.textContent = text; okFor = kind === 'ok' ? onNow() : ''; };
  // rows: Switch off and the two switches. With the message they are in a
  // burst-state, which gives them the spacing of the on-demand card. The
  // folded part is made once and only filled again, so its button stays.
  const head = h('div', { 'data-scope': 'scaler-state' }), rows = h('div', { 'data-scope': 'scaler-turn-on' }), box = h('div');
  const more = kit.fold({ key: 'settings:scaler-details', label: 'Numbers, machines and last actions', body: box });
  const loadedAt = Date.now(), names = {};
  // st: the last state that was read, at readAt. readErr: why the last read
  // failed. turn: counts reads and changes, so that an answer from before a
  // change is dropped.
  let st = null, readAt = 0, readErr = null, turn = 0, locked = demo, acting = false;
  // unsure: a change was sent and whether it was done is not known. changed:
  // something was changed and not read since: what the last read said about
  // machines, alerts and GitHub's list no longer stands. Both end with the
  // next good read.
  // unsure is 'off' when it was a switch-off, so the read can say how it went.
  let unsure = '', changed = false, offRunning = false;
  if (handover && Date.now() - handover.at < HANDOVER_MS) {
    say(handover.kind, handover.text);
    okFor = '';
    unsure = 'off';
  }
  handover = null;
  // waiting: requests the card no longer waits for, but that may still be
  // done. Until they end, no read can say how it went.
  let waiting = 0;
  let buttons = {}, drawn = '';
  // reading: the one read that is out. since: when the mode last changed.
  let reading = null, since = 0, errRow = null, errKey = '';
  const set = () => store.st.scaler;
  // The limit is a setting. The status has it only as of the last decision.
  const limit = () => (store.st.vm_limit || {}).usd_per_day || 0;
  // old: what is shown may no longer be so.
  const old = () => !!readErr || unsure;
  const view = () => (changed ? null : st);

  const button = (id, label, cls, onClick) => {
    const b = h('button', { class: `btn ${cls}`, type: 'button', id }, label);
    b.addEventListener('click', async () => {
      acting = true;
      try { await onClick(b); } finally { acting = false; }
    });
    buttons[id] = b;
    return b;
  };

  // patch sends one change of the scaler and takes the answer as what is
  // stored. Not through the store's one-save-at-a-time guard: switching off
  // must never wait for another card's save.
  async function patch(value, extra = {}) {
    const out = await api.patchSettings({ scaler: value, ...extra });
    if (!out || !out.scaler || typeof out.scaler.mode !== 'string') throw new Error('The answer could not be read.');
    took(out);
    return out.scaler;
  }
  function took(out) {
    const was = store.st.scaler.mode;
    store.st.scaler = out.scaler;
    if (out.scaler.mode !== was) since = Date.now(); // the last decision is of the old mode
    if (out.vm_limit) store.st.vm_limit = out.vm_limit;
  }
  // failed is for every change that did not go through: what the card knows now.
  function failed(err, what = 'change') {
    if (signedOut(err)) locked = true;
    else if (lost(err)) unsure = what;
  }

  async function switchOff(b) {
    if (offRunning) return; // a second click while the first is on its way
    offRunning = true;
    stopRead(); // a read on its way is from before this, and must not hold a connection
    b.disabled = true;
    say('', 'Switching off…');
    const [how, x] = await sendOff(offLimitMs);
    offRunning = false;
    changed = true;
    if (how === 'ok') {
      took(x);
      if (x.scaler.mode === 'off') unsure = ''; // a clear answer, whatever was open before
    } else if (how === 'late') {
      unsure = 'off';
      waiting++;
      x.then(([late, out]) => { waiting--; if (late === 'ok') took(out); read(); }); // its answer, when it comes, and then what is true
    } else failed(x, 'off');
    say(...offWords(how, x, offLimitMs)); // before draw: the focus may go to the message, and an empty one can't take it
    draw(true);
    if (!locked) read();
  }

  // A change that needs no password: to the dry run, or one of the two off.
  async function plain(b, value, done) {
    stopRead();
    b.disabled = true;
    let err = null;
    await patch(value).catch(e => { err = e; });
    changed = true;
    if (err) failed(err);
    else unsure = '';
    if (!err) say('ok', done);
    else say('err', lost(err) ? `${sentence(err, 'No answer')} Whether it was saved is not known until the state is read again.` : sentence(err, 'Not saved'));
    draw(true);
    if (!locked) read();
  }

  // enable asks for the password; the server then checks every gate, which
  // can take most of a minute. The dialog can be closed meanwhile, so it
  // never stands between the person and "Switch off".
  async function enable(b, key, what) {
    let last = null, running = false, closed = false;
    const unknown = `Whether ${what} are on is not known until the state is read again.`;
    // over: the request has ended. After every one that failed for more than
    // the password, the state is read again: the server may have changed it.
    const over = err => {
      running = false;
      changed = true;
      last = err;
      const typo = !!err && (err.code === 'wrong_password' || err.status === 429);
      if (err) failed(err);
      else unsure = '';
      if (closed) {
        waiting--;
        said(err);
      } else draw(true); // behind the dialog
      if (!typo && !locked) read();
    };
    const said = err => {
      // A late yes after "Switch off" is no news: they are off again.
      if (!err) { if (set()[key]) say('ok', `Turned on ${what}.`); }
      else if (err.code === 'wrong_password') say('err', 'Not turned on: wrong admin password.');
      else if (err.status === 429) say('err', 'Not turned on: too many attempts. Wait a few minutes and try again.');
      else if (lost(err)) { if (unsure) say('err', `${sentence(err, 'No answer')} ${unknown}`); }
      else say('err', `Not turned on: ${refusalWords(err)}`);
      draw(true, b.getAttribute('id'));
    };
    say('', '');
    const done = await confirmPassword({ ctx, opener: b, confirmLabel: `Turn on ${what}`, why: WHY, closeWhileBusy: true,
      detail: key === 'stop_enabled' ? 'Listed machines that are idle long enough are deallocated in Azure by themselves, within the limits set.'
        : 'Listed machines are started in Azure by themselves when jobs wait long enough, within the limits set.',
      action: async password => {
        stopRead();
        running = true;
        try {
          const out = await patch({ [key]: true }, { password });
          if (!out[key]) throw new Error(`The server answered, but ${what} are not on.`);
          over(null);
          return out;
        } catch (err) {
          over(err);
          if (!lost(err)) throw err;
          throw Object.assign(new Error(`${sentence(err, 'No answer')} ${unknown} Close this to see it.`), { status: err.status, code: err.code });
        }
      } });
    closed = true;
    if (running) {
      // Closed while the server still works on it.
      unsure = 'change';
      waiting++;
      say('err', `The server has not answered yet. ${unknown} “Switch off” works meanwhile.`);
      draw(true);
      read();
    } else if (done) said(null);
    else if (last) said(last);
    else draw(false, b.getAttribute('id')); // cancelled: the button it was opened with may be gone
  }

  // draw shows what is known. The first lines are written anew every time;
  // the buttons only when something about them changed, or after a press, so
  // that a read that lands does not take a button from under a finger. A
  // button that had the focus and is replaced gives it to its successor, and
  // to the message when there is none: never to nowhere.
  // home: the id of the button to go back to when the focus is nowhere (after a dialog).
  function draw(force = false, home = '') {
    const was = document.activeElement, inside = !!was && [head, rows].some(x => x.contains(was)), id = inside ? was.getAttribute('id') : '';
    paintHead();
    const s = set(), key = JSON.stringify([s.mode, s.stop_enabled, s.start_enabled, scalerGates(s, limit(), names), locked, old()]);
    if (force || key !== drawn) {
      drawn = key;
      paintRows();
    }
    const at = readAt || loadedAt;
    put(box, ...details(s, view(), limit(), names, since, old() && st ? `Not known now. What follows is from ${clockOrStamp(new Date(at).toISOString())}, ${fmtDur(Math.max(0, Date.now() - at) / 1000)} ago.` : ''));
    // Put back in the same place, it still lost the focus.
    if (inside && was.isConnected && document.activeElement !== was) was.focus();
    const now = document.activeElement;
    if (!(inside && !was.isConnected || acting && (!now || now === document.body || !now.isConnected))) return;
    const next = buttons[id || home];
    // An empty message is not shown (.msg:empty) and could not take it.
    (next && !next.disabled && next.isConnected ? next : msg.textContent ? msg : head.firstChild).focus();
  }

  function paintHead() {
    const s = set(), isOld = old(), v = isOld ? null : view(), shown = scalerState(s, v, since), from = readAt || loadedAt;
    // Old: no "Off" or "On" stands alone. It says since when, and nothing of
    // what the last read said about machines, alerts or GitHub's list.
    const line = isOld ? dots([h('strong', null, 'Not known now'),
      `${readAt ? 'last read' : 'the page was loaded'} ${clockOrStamp(new Date(from).toISOString())}, ${fmtDur(Math.max(0, Date.now() - from) / 1000)} ago: ${[shown.word, ...shown.parts].join(', ')}`])
      : dots([h('strong', null, shown.word), ...shown.parts]);
    // The same row as long as reads fail the same way: its button may be the
    // one in use, and its tip may be open.
    const k = readErr ? `${readErr.status}|${readErr.message}|${locked}` : '';
    if (k !== errKey) {
      errKey = k;
      delete buttons['scaler-retry'];
      errRow = !readErr ? null : h('div', { class: 'row small', 'data-scope': 'scaler-read-failed' },
        h('span', { class: 'msg err' }, readErr.status === 0 ? 'Can\'t reach the server.' : `Can't read the state: ${sentence(readErr, 'no answer')}`),
        locked ? null : button('scaler-retry', 'Try again', 'small', () => read()), kit.errorTip(readErr));
    }
    put(head,
      h('p', { class: 'scaler-line', tabindex: '-1' }, line),
      // The server's own sentence about the old list says more, when it has one.
      v && v.stale ? h('div', { class: 'banner warn small', 'data-scope': 'scaler-stale' }, (v.alerts.find(a => a.code === 'jobs_stale') || {}).text || `${STALE}.`) : null,
      v && alerts(v).length ? h('ul', { class: 'small', 'data-scope': 'scaler-alerts' }, alerts(v).map(a => h('li', null, a.machine ? h('strong', null, `${a.machine}: `) : null, a.text))) : null,
      v && (v.as_of || listAge(v)) ? h('p', { class: 'small muted', 'data-scope': 'scaler-read' }, dots([v.as_of ? `Last decision ${clockOrStamp(v.as_of)}` : 'No decision yet', listAge(v)])) : null,
      errRow);
  }

  function paintRows() {
    const s = set(), keep = buttons['scaler-retry'];
    buttons = keep ? { 'scaler-retry': keep } : {};
    if (locked) {
      put(rows, h('p', { class: 'small muted', 'data-scope': 'scaler-locked' }, demo ? 'A demo server: nothing can be changed here.' : 'Sign in as the admin to change this.'));
      return;
    }
    const gates = scalerGates(s, limit(), names);
    const one = (key, what) => {
      if (s[key]) return h('div', { class: 'row' }, h('span', null, h('strong', null, what[0].toUpperCase() + what.slice(1)), ': on'),
        button(`scaler-${what}-off`, `Turn off ${what}`, 'small', b => plain(b, { [key]: false }, `Turned off ${what}.`)));
      const b = button(`scaler-${what}-on`, `Turn on ${what}…`, 'small', x => enable(x, key, what));
      b.disabled = gates.length > 0;
      return h('div', { class: 'row' }, h('span', null, h('strong', null, what[0].toUpperCase() + what.slice(1)), ': off'), b);
    };
    put(rows,
      // Also while the state is not known or old: it may be on by now.
      anythingOn(s) || old() ? h('div', { class: 'row', 'data-scope': 'scaler-off' }, button('scaler-off', 'Switch off', 'danger', switchOff), h('span', { class: 'small muted', 'data-scope': 'scaler-off-help' }, offHelp(s))) : null,
      s.mode === 'off' ? h('div', { class: 'row' }, button('scaler-dry', 'Start the dry run', 'small', b => plain(b, { mode: 'dry_run' }, 'The dry run is on: it only records what it would do.')),
        h('span', { class: 'small muted' }, 'Records what it would start and stop. Nothing is started or stopped.')) : null,
      one('stop_enabled', 'stops'), one('start_enabled', 'starts'),
      gates.length ? h('ul', { class: 'small', 'data-scope': 'scaler-gates' }, gates.map(g => h('li', null, g))) : null,
      gates.length ? h('p', { class: 'small muted' }, 'Starts and stops can be turned on once these hold.') : null);
  }

  // stopRead ends the read that is out, if any: its answer would be dropped
  // anyway, and its connection is needed.
  function stopRead() {
    turn++;
    if (!reading) return;
    clearTimeout(reading.timer);
    reading.ctl.abort();
    reading = null;
  }

  // read asks the server for the state: one read at a time, and readLimitMs
  // at most, after which it is a read that failed. An answer that was
  // overtaken by a newer read or by a change is dropped.
  async function read() {
    stopRead();
    const mine = turn, me = { ctl: new AbortController(), timer: 0 };
    reading = me;
    const late = new Promise(r => { me.timer = setTimeout(() => r([null, new Error(`No answer in ${readLimitMs / 1000} seconds`)]), readLimitMs); });
    const [s, err] = await Promise.race([late,
      api.scaler(me.ctl.signal).then(x => (usable(x) ? [x] : [null, new Error('The answer is not the state of the machines.')]), e => [null, e])]);
    if (reading === me) {
      clearTimeout(me.timer);
      me.ctl.abort(); // over, or too late: nothing is left open
      reading = null;
    }
    if (mine !== turn) return;
    if (s) {
      // With a request still out, this read may be from before it is done.
      const was = waiting ? '' : unsure, before = store.st.scaler.mode;
      [st, readAt, readErr, unsure, changed] = [s, Date.now(), null, waiting ? unsure : '', false];
      for (const m of s.machines) names[m.machine_id] = m.name;
      // What is on is the server's word, also when it was changed elsewhere.
      Object.assign(store.st.scaler, { mode: s.mode, stop_enabled: s.stop_enabled, start_enabled: s.start_enabled, max_on: s.max_on });
      if (s.mode !== before) since = Date.now(); // changed elsewhere: the last decision may be of the old mode
      // What was not known is known now, and said.
      const now = scalerState(set()), words = [now.word, ...now.parts].join(', '), at = clockOrStamp(new Date(readAt).toISOString());
      if (was === 'off' && !anythingOn(set())) say('ok', `Switched off: the state was read again at ${at}. ${OFF_HELP}`);
      else if (was === 'off') say('err', `Not switched off: the state was read again at ${at} and it is “${words}”. ${OFF_FAILED}`);
      else if (was) say('', `The state was read again at ${at}: ${words}.`);
      else if (okFor && okFor !== onNow()) say('', ''); // good news of another state
      draw();
      return;
    }
    readErr = err;
    if (signedOut(err)) locked = true;
    draw();
  }

  draw();
  const first = read();
  const el = h('section', { class: 'panel', id: 'scaler', 'data-scope': 'panel:Start and stop machines' },
    h('div', { class: 'panel-head' }, h('h2', null, 'Start and stop machines')),
    h('div', { class: 'panel-body' }, head, h('div', { class: 'burst-state' }, msg, rows), more));
  // Another card saved (the daily limit is one of the gates).
  store.onChange(() => { if (el.isConnected) draw(); });
  // Read again every so often while somebody may be looking, and at once
  // when the page is looked at again. It ends when the card has left the page.
  let timer = 0;
  const tick = () => {
    if (!el.isConnected) { el.stop(); return; }
    // Not once signed out, and not while a read is out: that one ends by itself.
    if (!document.hidden && (demo || !locked) && !reading) read();
  };
  el.stop = () => { clearInterval(timer); document.removeEventListener('visibilitychange', tick); stopRead(); };
  if (everyMs > 0) {
    timer = setInterval(tick, everyMs);
    document.addEventListener('visibilitychange', tick);
  }
  el.first = first; // for tests: the first read is done
  el.read = read; // for tests: one more read
  return el;
}
