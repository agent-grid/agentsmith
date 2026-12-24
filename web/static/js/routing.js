// Routing (SPEC.md §3.5 "Routing: see where jobs can run"): where each of a
// repo's jobs can run and, per finished job, why it landed where it did.
// The server sends fixed reason codes and names in their own fields; the
// sentences are built here. Names from GitHub or a machine are text only.
import { h, fmtDur, isNum } from './dom.js';
import { repoFleetHref } from './fleetflow.js';
import { clockOrStamp as clock } from './clock.js';
import { LABELS_RULE, unknownWords } from './waiting.js';

const enc = encodeURIComponent;

const plural = (n, one, many = one + 's') => `${n} ${n === 1 ? one : many}`;

// runsOn is the `runs-on:` line for a label set.
export function runsOn(labels) {
  return `runs-on: [${(labels || []).join(', ')}]`;
}

const HOSTED_TEXT = 'Runs on GitHub-hosted runners: no fleet runner can take it, because GitHub-hosted labels are not self-hosted labels';

// The runners of a line that only might take the job, and why: "possibly 2
// more: 1 org runner (group access not verified), 1 with labels not known".
function mightText(n, unknown, short) {
  const org = n - (unknown || 0);
  const parts = [
    org > 0 ? short ? 'org runners' : `${plural(org, 'org runner')} (group access not verified)` : null,
    unknown > 0 ? short ? 'runners whose labels are not known' : `${plural(unknown, 'runner')} whose labels are not known` : null,
  ].filter(Boolean);
  return parts.join(short ? ' or ' : ' and ');
}

// reasonText is one machine's line for a job without eligible runners.
export function reasonText(m, repo) {
  switch (m.reason) {
    case 'no_runner': return `no runner for ${repo}`;
    case 'label_mismatch': return `label mismatch: missing ${(m.missing_labels || []).join(', ')}`;
    case 'offline': return m.offline_since ? `offline since ${clock(m.offline_since)}` : 'offline';
    case 'draining': return 'draining';
    case 'drained': return 'drained';
    case 'stopped': return 'its runners are stopped on purpose';
    case 'org_runner': return `org runner: group access not verified (possibly ${plural(m.possible_runners || 0, 'runner')})`;
    case 'labels_unknown': return `possibly ${plural(m.possible_runners || 0, 'runner')}: labels not known`;
    default: return '';
  }
}

// willWait: a self-hosted job no runner can take; it waits in GitHub's
// queue until one with its labels appears.
export function willWait(job) {
  return !job.hosted && !(job.eligible_runners > 0) && !(job.possible_runners > 0) && !(job.unplaced_eligible > 0);
}

export const WAIT_TEXT = 'No runner can take this job; it will wait';

// summaryText is a job's one line: "eligible runners: 4 on build-1, 1 on
// build-2". Machines with none are left out here; the row explains them.
export function summaryText(job) {
  if (job.hosted) return HOSTED_TEXT;
  if (willWait(job)) return WAIT_TEXT;
  const parts = (job.machines || []).filter(m => m.eligible_runners > 0).map(m => `${m.eligible_runners} on ${m.machine}`);
  let line = `eligible runners: ${parts.length ? parts.join(', ') : 'none for sure'}`;
  if (job.possible_runners > 0) line += `; possibly ${job.possible_runners} more through ${mightText(job.possible_runners, job.possible_labels_unknown, true)}`;
  if (job.unplaced_eligible > 0) line += `; ${job.unplaced_eligible} more on runners without an agent`;
  return line;
}

function machineLine(m, repo) {
  const text = m.eligible_runners > 0
    ? `${plural(m.eligible_runners, 'eligible runner')}${m.possible_runners > 0 ? `; possibly ${m.possible_runners} more: ${mightText(m.possible_runners, m.possible_labels_unknown)}` : ''}`
    : m.reason === 'org_runner' && m.possible_labels_unknown > 0 ? `possibly ${mightText(m.possible_runners, m.possible_labels_unknown)}` : reasonText(m, repo);
  return h('li', { class: ['routing-machine', m.eligible_runners > 0 ? 'ok' : null] },
    h('a', { href: `#/machines/${enc(m.machine_id)}` }, m.machine), ': ', text);
}

// Open rows survive the refresh re-render.
const openRows = new Set();

// The notice above the rows when some labels are not known: what the page
// can still say, and what would make them known. When GitHub refuses the
// repo's runner list, that comes first, with its answer.
export function unknownNotice(data) {
  const list = data.runner_list;
  const refused = list ? `GitHub refused AgentSmith the runner list of ${data.repo}${list.http_status ? ` (HTTP ${list.http_status})` : ''} at ${clock(list.checked_at)}. To let it read the labels of the repo's runners, give its GitHub credential admin access to the repo (for a GitHub App, Administration: read).` : null;
  const rest = (data.labels_unknown || []).filter(u => !(list && u.reason === 'list_refused'));
  if (!refused && !rest.length) return null;
  return h('div', { class: 'routing-unknown', role: 'note', 'data-scope': 'routing-unknown' },
    refused ? h('p', null, refused) : null,
    rest.length ? h('p', null, unknownWords(rest)) : null,
    (data.labels_unknown || []).length ? h('p', { class: 'muted small' }, LABELS_RULE) : null);
}

// routingPanel renders GET /api/ui/repos/{o}/{r}/routing: one row per
// workflow job, expandable per machine.
export function routingPanel(data) {
  const items = (data && data.items) || [];
  if (!items.length) {
    const none = h('p', { class: 'muted' }, 'No jobs with runs-on labels in the last 30 days.');
    const notice = data && unknownNotice(data);
    return notice ? h('div', { class: 'routing' }, notice, none) : none;
  }
  const intro = h('p', { class: 'muted routing-intro' },
    'GitHub gives a job to an idle runner whose labels include all of its runs-on labels. Among those, GitHub chooses; AgentSmith cannot see or set the order.');
  const rows = items.map(j => {
    const key = `${j.workflow}|${j.job}`;
    const d = h('details', { class: 'routing-row', open: openRows.has(key) },
      h('summary', { 'data-key': `routing:${key}`, tabindex: 0 },
        h('span', { class: 'routing-name' }, `${j.workflow} · ${j.job}`), ' ',
        h('code', { class: 'routing-labels' }, runsOn(j.labels)), ' ',
        h('span', { class: ['routing-summary', willWait(j) ? 'routing-wait' : j.hosted || !j.eligible_runners ? 'muted' : null] }, summaryText(j))),
      willWait(j) && data.repo ? h('p', { class: 'small routing-wait' }, 'Add runners with its labels, or change its runs-on line. ', h('a', { href: repoFleetHref(data.repo) }, 'Run this repo on my fleet')) : null,
      j.hosted ? null : h('ul', { class: 'routing-machines' }, (j.machines || []).map(m => machineLine(m, data.repo))));
    d.addEventListener('toggle', () => { if (d.open) openRows.add(key); else openRows.delete(key); });
    return d;
  });
  return h('div', { class: 'routing' }, unknownNotice(data), intro, rows);
}

// placementText is the "Why here?" sentence for one job.
export function placementText(p) {
  const labels = `[${(p.labels || []).join(', ')}]`;
  switch (p.reason) {
    case 'matched': {
      let s = `Matched ${labels}. ${plural(p.eligible, 'runner')} can take it now`;
      if (isNum(p.idle)) s += `, ${p.idle} idle at the time (approximate, from machine samples)`;
      s += '.';
      if (p.runner) s += ` GitHub picked runner ${p.runner}${p.machine ? ` on machine ${p.machine}` : ''}.`;
      return s;
    }
    case 'waited_busy':
      return `Waited ${isNum(p.queue_s) ? fmtDur(p.queue_s) : 'a while'}: the runners that can take it were busy (approximate, from machine samples).`;
    case 'hosted':
      return 'Ran on GitHub-hosted: its labels match no fleet runner.';
    case 'observed':
      return `Ran on an observed runner${p.runner ? ` ${p.runner}` : ''}${p.machine ? ` on ${p.machine}` : ''}.`;
    default:
      if (p.ran_on === 'own-no-agent') return `Ran on ${p.runner || 'a runner'}: a self-hosted runner of yours AgentSmith can't see a machine for. Install the agent to see it.`;
      return 'Not picked up by a runner AgentSmith can see.';
  }
}

// placementLine is the disclosure body for one job's placement.
export function placementLine(p) {
  return h('p', { class: 'placement-line' }, placementText(p));
}
