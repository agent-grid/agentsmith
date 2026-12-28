// One job (#/jobs/<id>): its status, who started it, where it ran or that it
// still waits, and its times, in the words of the Jobs list. An open job is as
// current as the last GitHub sync, and a line on top says when that is old.
// Names, branches and logins come from GitHub: text only.
import { h, fmtISO, fmtAgo, fmtBytes, fmtDur, fmtNum, ghLink, isGitHubURL, isNum, shortSHA } from '../dom.js';
import { api } from '../api.js';
import { clockOrStamp } from '../clock.js';
import * as ui from '../ui.js';
import * as kit from '../kit/index.js';
import { pill, unconfirmedWhy } from '../status.js';
import { staleSync, staleLine } from '../stale.js';
import { OWN_NO_AGENT } from '../providers.js';
import { WAITING, statusCell, copyTag, runnerCell, whyHere, queueTimeCell, durationCell } from './jobs.js';

export const refreshMs = 30000;
export const title = ctx => (ctx.data ? ctx.data.name : 'Job');
export const load = ctx => api.job(ctx.params.id);

const mono = (text, title) => (text ? h('span', { class: 'mono', title: title || null }, text) : null);

// "14:42 PT, 8m ago", with the full time as its tooltip.
const time = t => (t ? h('span', { title: fmtISO(t) }, `${clockOrStamp(t)}, ${fmtAgo(t)}`) : null);

// rows: [label, value]; a row that does not apply is null, a missing value a dash.
function facts(rows) {
  return h('dl', { class: 'kv job-facts' }, rows.filter(Boolean).map(([k, v]) => [h('dt', null, k), h('dd', null, v || kit.dash())]));
}

const EVENTS = { push: 'a push', pull_request: 'a pull request', workflow_dispatch: 'a manual start' };

// "alice, by a pull request". GitHub names a person for a scheduled run too,
// but the schedule started it.
function startedBy(j) {
  if (j.event === 'schedule') return `The schedule${j.started_by ? ` (GitHub names ${j.started_by} for it)` : ''}`;
  const how = j.event ? `${EVENTS[j.event] || j.event}${j.fork ? ' from a fork' : ''}` : '';
  if (!j.started_by) return how ? `Not known (${how})` : 'Not known';
  return how ? `${j.started_by}, by ${how}` : j.started_by;
}

function runPanel(j) {
  const again = j.run_attempt > 1;
  return ui.panel('Run', [
    facts([
      [again ? 'First started by' : 'Started by', startedBy(j)],
      ['Repository', mono(j.repo)],
      ['Workflow', j.workflow],
      ['Run', [mono(String(j.run_id)), again ? `, attempt ${j.run_attempt}` : null]],
      ['Branch', mono(j.branch)],
      ['Commit', mono(shortSHA(j.head_sha), j.head_sha)],
    ]),
    again ? h('p', { class: 'muted small' }, 'Who started the re-run is not known here.') : null,
  ]);
}

// Why a job has no runner yet. Only a queued one waits for a runner.
function waitsFor(j) {
  if (j.unconfirmed) return j.confirmed_at ? 'It had no runner when GitHub last confirmed it.' : 'Not known';
  if (j.status === 'waiting') return 'No runner yet: it waits for an approval or another rule on GitHub.';
  if (j.status !== 'queued') return 'No runner yet.';
  if (!(j.labels || []).length) return 'No runner yet. The job names no labels, so what it asks for is not known: maybe a runner group.';
  return ['No runner yet: it waits for one with its labels. ', h('a', { href: `#/repos/${j.repo.split('/').map(encodeURIComponent).join('/')}?tab=routing` }, 'See where it can run')];
}

// Why a finished job has no runner.
function noRunner(j) {
  if (j.conclusion === 'skipped') return 'No runner: the job was skipped.';
  return isCheck(j) ? 'No runner: GitHub lists a check made by an app here.' : 'No runner took it.';
}

function runnerPanel(j) {
  const waits = WAITING.has(j.status), none = waits || neverStarted(j);
  return ui.panel('Runner', [
    facts([
      ['Where', waits ? waitsFor(j) : none ? noRunner(j) : runnerCell(j)],
      none || j.provider === OWN_NO_AGENT ? null : ['Name', mono(j.runner_name)], // runnerCell names those
      none ? null : ['Group', j.runner_group],
      ['Labels asked for', mono((j.labels || []).join(', '))],
    ]),
    whyHere(j),
  ]);
}

// The server sends no start for a finished job that never had a runner.
const neverStarted = j => j.status === 'completed' && !j.started_at;
// Only a check made through GitHub's Checks API passes without a runner.
const isCheck = j => neverStarted(j) && ['success', 'neutral'].includes(j.conclusion);

function timesPanel(j) {
  const waits = WAITING.has(j.status), done = j.status === 'completed', never = neverStarted(j);
  const queued = !j.copied && !isCheck(j) && j.conclusion !== 'skipped'; // else it never waited, or not at these times
  return ui.panel('Times', [
    facts([
      j.copied ? null : [queued ? 'Queued' : 'Created', time(j.created_at)],
      j.released_at ? ['Held until', time(j.released_at)] : null, // for an approval or its concurrency group
      isCheck(j) ? null : ['Started', never ? 'Never started' : waits ? (!j.unconfirmed ? 'Not started yet' : j.confirmed_at ? 'Not started when last confirmed' : 'Not known') : time(j.started_at)],
      done ? ['Finished', time(j.completed_at)] : null,
      queued ? ['Queue time', queueTimeCell(j)] : null,
      waits || never ? null : ['Duration', durationCell(j)],
      j.copied ? ['Copied', time(j.created_at)] : null,
    ]),
    j.copied ? h('p', { class: 'muted small' }, never ? 'GitHub copied it from an earlier attempt.' : 'It ran in an earlier attempt, at these times, and did not run again.') : null,
  ]);
}

// What a measured job used (Job.usage, SPEC.md §3.3). A sampled peak is only the
// highest reading; the true one may be higher.
function usagePanel(j) {
  const u = j.usage;
  if (!u) return null;
  const peak = (n, sampled) => (sampled ? `${fmtBytes(n)} in the highest reading` : `${fmtBytes(n)} at its peak`);
  return ui.panel('What it used', [
    facts([
      ['CPU', `${fmtNum(u.avg_cores, 1)} cores on average, ${fmtNum(u.peak_cores, 1)} in the busiest 10 seconds`],
      ['CPU time', fmtDur(u.cpu_s)],
      ['Memory', `${fmtBytes(u.mem_avg)} on average, ${peak(u.mem_peak, u.mem_peak_sampled)}`],
      isNum(u.swap_peak) ? ['Swap', peak(u.swap_peak, u.swap_peak_sampled)] : null,
      isNum(u.disk_read) || isNum(u.disk_written) ? ['Disk', `${fmtBytes(u.disk_read)} read, ${fmtBytes(u.disk_written)} written`] : null,
    ]),
    h('p', { class: 'muted small' }, 'Memory includes file cache, also what earlier jobs on this runner left, so the job may have needed much less.'),
    u.partial ? h('p', { class: 'muted small' }, 'Part of the job could not be measured: the numbers may be too low.') : null,
  ]);
}

// An open job that GitHub has not confirmed lately: since when, and why.
function staleLineOf(j) {
  if (j.status === 'completed') return null;
  const st = staleSync(j.github), read = j.confirmed_at;
  if (!st && (!j.unconfirmed || j.probably_finished_at)) return null;
  const said = st ? (read ? staleLine({ ...st, asOf: read }) : `GitHub has never confirmed this job; ${st.why}.`)
    : read ? `GitHub has not confirmed this job since ${clockOrStamp(read)}.` : 'GitHub has never confirmed this job.';
  return h('div', { class: 'statusline', role: 'status', 'data-scope': 'job-stale' },
    pill('warn', st && read ? 'Last known' : 'Not confirmed'),
    h('span', { class: 'statusline-text' }, `${said} It may have ${WAITING.has(j.status) ? 'started or finished' : 'finished'} since.${st ? '' : ` ${unconfirmedWhy(1)}`}`),
    st ? kit.action({ label: 'Why? See Overview', href: '#/', small: true }) : null);
}

export function view(ctx, j) {
  document.title = `${j.name} · AgentSmith`;
  const head = h('div', { class: 'mhead job-page' },
    ui.crumbs([['Jobs', '#/jobs']]),
    h('div', { class: 'mhead-row' },
      h('h1', { 'data-crumb-current': '1' }, j.name), statusCell(j), copyTag(j),
      isGitHubURL(j.html_url) ? h('span', { class: 'small' }, ghLink(j.html_url, 'Open on GitHub')) : null));
  const usage = usagePanel(j);
  ctx.main.append(...[ui.pageHead(ctx, head), staleLineOf(j),
    h('div', { class: 'grid-even' }, runPanel(j), runnerPanel(j), timesPanel(j), usage)].filter(Boolean));
}
