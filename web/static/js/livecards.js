// The Overview's "Live now" cards: Machines online, Busy runners, Jobs waiting,
// Jobs running (SPEC.md §7). A card is a number and its figures; the
// breakdowns are rows in its info button. No sentences, no toggles, and no
// fact twice in one card. The agents report the first two live; the job counts
// are GitHub's as of its last read, so the two can differ (#733).
import { h, ago, fmtDur, fmtNum, isNum } from './dom.js';
import { icon, stopMarkDetail } from './status.js';
import * as kit from './kit/index.js';
import { mono, dots, line, fig, figures, row, facts } from './cardparts.js';
import { fleetGroups, waitKind, waitedS, oldList } from './waiting.js';
import { staleMark } from './stale.js';
import { lastRead } from './clock.js';
import { OWN_NO_AGENT } from './providers.js';
import { drainHolds } from './drain.js';

// Where the figures lead (SPEC.md §7 "Figures are links"). Runners have no
// list of their own: they are on the Machines page, by machine.
const MACHINES = '#/machines';
const BY_MACHINE = 'opens Machines: runners are listed by machine';

const sum = (l, f) => l.reduce((a, x) => a + f(x), 0);
const FITS = 'Fits: has all of the job\'s labels and serves its repo.';

// One waiting group as a kind of job. fit, the first that applies:
//   hosted   asks for GitHub-hosted runners
//   unknown  nothing says what fits: it names no labels, or see scoped below
//   free     a runner that can take it is free
//   read     only one without an agent is, as of GitHub's last read
//   unsure   a free runner might (group access or labels not known)
//   busy     every runner that fits, or might, is busy
//   unlisted no known runner fits, but a runner list is not read, or old
//   outside  only runners outside the runner filter fit
//   outside_unsure  one outside it might
//   none     no online runner fits, in the runner filter or outside it
// scoped: under a runner filter. A server that does not say what else the
// filter leaves out (g.outside) leaves the fit unknown.
export function jobKind(g, at, scoped = false) {
  const n = k => g[k] || 0;
  const free = n('eligible') - n('eligible_busy'), read = n('eligible_no_agent') - n('eligible_busy_no_agent');
  const out = g.outside || {}, unlisted = (g.no_agent_unknown || []).length > 0 || oldList(g) || !!out.list_unknown;
  const fits = n('eligible') + n('eligible_no_agent'), maybe = n('possible'), maybeFree = maybe - n('possible_busy');
  const fit = g.hosted ? 'hosted' : !(g.labels && g.labels.length) ? 'unknown' : free > 0 ? 'free' : read > 0 ? 'read'
    : maybeFree > 0 ? 'unsure' : fits || maybe ? 'busy' : n('eligible_outside') || out.eligible_no_agent ? 'outside'
      : out.possible ? 'outside_unsure' : unlisted ? 'unlisted' : scoped && !g.outside ? 'unknown' : 'none';
  return { repo: g.repo, labels: g.labels || [], ask: g.ask || null, jobs: g.jobs, waitS: waitedS(g, at), fit, free, fits, maybe, maybeFree };
}
const jobsWith = (kinds, ...fit) => sum(kinds.filter(k => fit.includes(k.fit)), k => k.jobs);

const busyWords = n => (n === 1 ? 'busy' : n === 2 ? 'both busy' : 'all busy');
// The runners for one kind: "2 fit, both busy", "1 free", "no runner fits".
export function kindText(k) {
  const fits = k.fits ? `${k.fits} ${k.fits === 1 ? 'fits' : 'fit'}, ${busyWords(k.fits)}` : null;
  switch (k.fit) {
    case 'hosted': return 'GitHub-hosted';
    case 'unknown': return 'fit unknown';
    case 'free': return `${k.free} free`;
    case 'read': return 'free at last read';
    case 'unsure': return [fits, `${k.maybeFree} free may fit`].filter(Boolean).join(' · ');
    case 'busy': return fits || `${k.maybe} may fit, ${busyWords(k.maybe)}`;
    case 'unlisted': return 'no known runner fits';
    case 'outside': return 'fits outside this filter';
    case 'outside_unsure': return 'may fit outside this filter';
    default: return 'no runner fits';
  }
}

const MAX_CHIPS = 6;
const chips = labels => h('span', { class: 'fact-chips' }, labels.slice(0, MAX_CHIPS).map(l => h('span', { class: 'tag' }, l)),
  labels.length > MAX_CHIPS ? h('span', null, `+${labels.length - MAX_CHIPS}`) : null);
// What a kind asks for: its labels, without self-hosted when it names others.
const asks = k => {
  const named = k.ask ? [k.ask.os, k.ask.arch, ...(k.ask.labels || [])].filter(Boolean) : k.labels.filter(l => l.toLowerCase() !== 'self-hosted');
  return named.length ? named : k.labels;
};

// The long-wait mark: a colour, a shape of its own for each step, and a word.
const LONG = { warn: 'long wait', fail: 'far too long' };
const toneOf = s => (LONG[waitKind(s)] ? waitKind(s) : null);
const waited = s => {
  const tone = toneOf(s);
  return h('span', { class: ['stat-wait', tone] }, tone ? [icon(tone), h('span', { class: 'sr' }, ` ${LONG[tone]}: `)] : null, mono(fmtDur(s)));
};

const MAX_KINDS = 4;
// A row per kind of waiting job. What the card says already is not said again:
// the count of the only kind, and the longest wait, which is "oldest" here.
function kindRows(kinds, { waiting, oldest }) {
  const left = kinds.slice(MAX_KINDS), key = k => asks(k).join('\0').toLowerCase();
  const only = kinds.length === 1 && kinds[0].jobs === waiting;
  return [
    ...kinds.slice(0, MAX_KINDS).map((k, i) => row(`kind-${i}`,
      [k.labels.length ? chips(asks(k)) : 'No labels', kinds.filter(x => key(x) === key(k)).length > 1 ? ` ${k.repo}` : null],
      dots([only ? null : [mono(fmtNum(k.jobs)), k.jobs === 1 ? ' job' : ' jobs'], only || k.waitS === null ? null : oldest !== null && Math.abs(k.waitS - oldest) < 1 ? 'oldest' : waited(k.waitS), kindText(k)]))),
    left.length ? row('kinds-more', `+${left.length} more`, [mono(fmtNum(sum(left, k => k.jobs))), ' jobs']) : null,
  ];
}

const IDLE = [['idle_can_take', 'Idle, fits a waiting job'], ['idle_possible', 'Idle, may fit'], ['idle_cant_take_labels', 'Idle, other labels'],
  ['idle_cant_take_scope', 'Idle, other repo'], ['idle_cant_take_reserved', 'Idle, releases only']];
const PRESSURE = { disk_full: m => (isNum(m.disk_pct) ? `disk ${Math.round(m.disk_pct)}%` : 'disk full'), memory_swap: () => 'short of memory', load_high: () => 'overloaded' };

// The machines under pressure among those whose runners fit waiting jobs, once
// each.
function pressureRows(w) {
  const by = new Map();
  for (const g of fleetGroups(w)) for (const m of [...(g.matching || []), ...(g.possible_matching || [])]) if (m.machine && (m.pressure || []).length) by.set(m.machine, m);
  return [...by.values()].map(m => row(`pressure-${m.machine}`, m.machine, m.pressure.map(p => PRESSURE[p] && PRESSURE[p](m)).filter(Boolean).join(' · ')));
}

// "9 offline": the count, which opens the list of those machines. names: null
// when the page does not know which ones they are.
function machinesButton(n, word, names) {
  const stopped = word === 'stopped', label = stopped ? 'stopped on purpose' : word;
  const list = names
    ? h('ul', { class: 'tip-list' }, names.map(m => h('li', null,
      h('a', { href: `#/machines/${encodeURIComponent(m.id)}` }, m.display_name),
      stopped ? h('div', { class: 'muted' }, `Marked ${stopMarkDetail(m.stopped)}`) : null)))
    : h('a', { href: MACHINES }, 'All machines');
  return line(kit.infoTip(list, {
    label: `${fmtNum(n)} ${label}: list the machines`, key: `machines:${word}`,
    face: [word === 'offline' ? icon('warn') : null, mono(fmtNum(n)), ` ${label}`],
  }));
}

// machines: the page's machine list, or null. inScope(m): whether a machine is
// one the counts are of.
function machinesTile(d, { machines, inScope }) {
  const m = d.machines, up = m.total > 0 && m.online === m.total;
  const idle = d.live_runners ? d.live_runners.idle_machines : null, rest = idle === null ? 0 : Math.max(0, m.online - m.busy - idle);
  const down = x => x.status === 'offline' && !drainHolds(x);
  const button = (word, test) => {
    const n = m[word];
    if (!n) return null;
    // The list and counts load separately. Never replace the count with the list length.
    const names = (machines || []).filter(x => inScope(x) && test(x));
    return machinesButton(n, word, names.length === n ? names : null);
  };
  return kit.statTile({
    label: 'Machines online', value: m.online, of: `of ${m.total}`, href: `${MACHINES}?status=online`,
    // The list has no filter that leaves draining machines out.
    hrefNote: m.draining ? `opens the ${fmtNum(m.online + m.draining)} machines that are not offline: draining ones are listed too` : null, tone: up ? 'ok' : null,
    sub: [
      // Of the online machines: draining ones are in neither figure.
      isNum(m.busy) && m.online ? figures([fig('busy', fmtNum(m.busy), 'with busy runners'), idle === null ? null : fig('idle', fmtNum(idle), 'all idle'), rest ? fig('not-idle', fmtNum(rest), 'not confirmed idle', 'muted') : null]) : null,
      button('offline', x => down(x) && !x.stopped),
      button('draining', drainHolds),
      button('stopped', x => down(x) && x.stopped),
    ],
    info: ['Online: a heartbeat in the last 30 s.', 'All idle: a runner online, and none on the machine busy or of unknown state. The machine may do other work, so this does not mean it is safe to turn off.', rest ? 'Not confirmed idle: no runner online, a runner check that failed, or a busy runner outside the filter.' : null, 'A draining machine counts only as draining.'].filter(Boolean),
  });
}

function runnersTile(d, ls, kinds, known, queueHref) {
  const r = d.runners, w = d.waiting, none = jobsWith(kinds, 'none');
  // Jobs counted at another moment than the groups were matched: not in any.
  const missing = known ? Math.max(0, ls.waiting - sum(kinds, k => k.jobs)) : 0, unknown = missing + jobsWith(kinds, 'unknown', 'unsure', 'unlisted', 'outside_unsure');
  const old = !!ls.stale;
  // Held on purpose: stopped services, and machines that drain or are marked
  // stopped; never a fault. The server counts each runner once (Counts).
  const held = (r.stopped || 0) + (r.draining || 0) + (r.machine_stopped || 0);
  return kit.statTile({
    label: 'Busy runners', value: r.busy, of: `of ${r.online}`, href: MACHINES, hrefNote: BY_MACHINE,
    bar: kit.gauge({ value: r.online ? (r.busy / r.online) * 100 : null, label: 'Busy runners, share of online' }),
    sub: figures([fig('idle', fmtNum(Math.max(0, r.online - r.busy)), 'idle', null, MACHINES), fig('offline', fmtNum(r.offline), 'offline', r.offline && !r.online ? 'high' : null, MACHINES),
      held ? fig('held', fmtNum(held), 'held on purpose', 'muted', MACHINES) : null,
      fig('no-runner', known && (kinds.length || !missing) ? fmtNum(none) : null, `${none === 1 ? 'job' : 'jobs'} ${old ? 'had ' : ''}no runner`, none ? 'high' : null, queueHref)]),
    info: ['Runners with a job, of those online, as their agents report. GitHub\'s job counts can be older.', facts([
      ...(kinds.length && w ? IDLE.map(([k, what]) => (w[k] ? row(k, what, mono(fmtNum(w[k]))) : null)) : []),
      r.stopped ? row('stopped', 'Stopped on purpose', mono(fmtNum(r.stopped))) : null,
      r.draining ? row('draining', 'Draining', mono(fmtNum(r.draining))) : null,
      r.machine_stopped ? row('machine-stopped', 'Machine stopped on purpose', mono(fmtNum(r.machine_stopped))) : null,
      r.reserved ? row('reserved', ['Only for release jobs ', chips((w && w.reserved_labels) || [])], mono(fmtNum(r.reserved))) : null,
      unknown ? row('fit-unknown', 'Jobs, fit unknown', mono(fmtNum(unknown))) : null,
      ...(kinds.length ? pressureRows(w) : []),
    ]), `No runner: no online runner${w && w.scoped ? ' in this filter or outside it' : ''} fits the job. ${FITS}`],
  });
}

// Where a job count comes from, and what its last read left open: jobs an
// earlier read brought, and jobs in neither count. An old count has the stale
// mark for its age instead.
function readLine(ls, earlier, age = true) {
  const old = ls.stale || ls.staleWaits;
  const parts = dots([!old && age && ls.readAt ? ['GitHub read ', ago(ls.readAt)] : null,
    !old && earlier && earlier.jobs ? `${fmtNum(earlier.jobs)} read earlier` : null,
    ls.unconfirmed ? `${fmtNum(ls.unconfirmed)} not confirmed` : null]);
  return [parts.length ? h('div', { class: 'stat-line muted', 'data-scope': 'job-read' }, parts) : null,
    ls.unread ? h('div', { class: 'stat-line muted', 'data-scope': 'unread' }, ls.unread) : null];
}
const JOBS_SCOPE = 'GitHub\'s number counts the watched repos, or the selected ones. A runner filter does not apply.';
const UNCONFIRMED = 'Not confirmed: GitHub\'s last read did not show these jobs. They are in neither job count.';

// Jobs are last known while ls.stale is set (stale.js); without any sync
// nothing is known of them. ls.staleWaits: only the queue read is behind.
// ls.pending: jobs held by their concurrency group, in no other figure here.
// ls.unread: what the queue read left out, so more jobs may wait.
// The Jobs status filter takes one value: jobs that wait in another state too
// are in the list of all jobs.
function waitingTile(ls, kinds, known, queueHref, jobsHref) {
  const old = ls.stale || ls.staleWaits;
  return kit.statTile({
    id: 'Waiting for a runner', label: 'Jobs waiting', value: known ? ls.waiting : null, tone: known && ls.waiting ? toneOf(ls.oldest) : null,
    href: ls.allQueued || !ls.waiting ? queueHref : jobsHref, hrefNote: ls.allQueued || !ls.waiting ? null : 'opens all jobs of the last 7 days: some wait in another state',
    stale: old ? staleMark(old) : null,
    sub: !known ? null : [ls.waiting && ls.oldest !== null ? line('Oldest ', waited(ls.oldest)) : null,
      ls.pending > 0 ? h('div', { class: 'stat-line muted', 'data-scope': 'pending' }, mono(fmtNum(ls.pending)), ' waiting their turn') : null,
      ...readLine(ls, ls.waitingEarlier)],
    info: ['Jobs of the last 72 h that no runner has started.', facts([...kindRows(kinds, ls), ls.waitingEarlier ? row('earlier', 'Read earlier', lastRead(ls.waitingEarlier)) : null]), kinds.length ? FITS : null, JOBS_SCOPE, ls.unconfirmed ? UNCONFIRMED : null].filter(Boolean),
  });
}

// n busy runners that could be on these jobs. more: beside others that are;
// next to GitHub's own number it would read as added to that one.
export const mayBe = (n, more) => `${fmtNum(n)} ${more ? 'more' : `busy ${n === 1 ? 'runner' : 'runners'}`} may be on these`;
const ONE = { agent: 'With agent', 'no-agent': 'Without agent', elsewhere: 'Elsewhere' };
function runningTile(ls, known, jobsHref) {
  const { running: n, onFleet = 0, onOwn = 0, finished = 0 } = ls;
  const old = ls.stale || ls.staleWaits; // one read brings waiting and running jobs
  // status=running and likely_done are the two counts' own lists (api.JobsRunning).
  const running = `${jobsHref}&status=running`;
  // Elsewhere is more than one provider: no one filter lists it.
  const parts = [['agent', onFleet, 'with agent', `${running}&provider=fleet`], ['no-agent', onOwn, 'without', `${running}&provider=${OWN_NO_AGENT}`], ['elsewhere', n - onFleet - onOwn, 'elsewhere']];
  // All of them in one place: the number is on the card already.
  const all = n > 0 && parts.find(p => p[1] === n);
  const done = finished ? fig('finished', fmtNum(finished), 'likely done', 'muted', `${jobsHref}&status=likely_done`) : null;
  // The agents report more busy runners than GitHub showed jobs on them
  // (liveState), so GitHub's number is not the headline. Theirs is, when they
  // are all the jobs there are; else no total is known, only that it is more.
  const agents = ls.behind === 'all', some = ls.behind === 'some';
  const from = ls.scoped ? 'busy runners fleet-wide' : 'busy runners';
  const showed = !agents && !some ? null : line(h('a', { class: 'stat-link', href: running }, 'GitHub showed ', mono(fmtNum(n))), !old && ls.readAt ? [', ', ago(ls.readAt)] : null);
  // Without it, "6 from busy runners" beside "GitHub showed 6" explains nothing.
  const one = ls.apartOnFleet === 1 ? 'on another runner' : 'on other runners';
  const held = some && ls.apartOnFleet ? line(n === 1 ? 'On another runner' : `${fmtNum(ls.apartOnFleet)} of them ${one}`) : null;
  return kit.statTile({
    id: 'Running', label: 'Jobs running', value: !known ? null : agents ? ls.sure : some ? h('span', { class: 'stat-words' }, 'More than GitHub showed') : n,
    href: agents ? MACHINES : running, hrefNote: agents ? BY_MACHINE : null, stale: old && !agents ? staleMark(old) : null,
    sub: !known ? null : [agents ? line(`From ${from}`) : null, some ? line(h('a', { class: 'stat-link', href: MACHINES }, mono(fmtNum(ls.sure)), ` from ${from}`)) : null, some && ls.maybe ? line(mayBe(ls.maybe, true)) : ls.behind === 'maybe' ? line(mayBe(ls.sure + ls.maybe)) : null, showed, held, agents && old ? line(staleMark(old)) : null,
      all ? line(n === 1 ? ONE[all[0]] : `All ${ONE[all[0]].toLowerCase()}`) : null,
      figures([...(all || !n ? [] : parts.filter(p => p[0] !== 'elsewhere' || p[1] > 0).map(p => fig(p[0], fmtNum(p[1]), p[2], null, p[3]))), done]),
      ...readLine(ls, ls.runningEarlier, !showed)],
    info: ['Jobs in progress on any runner, as of GitHub\'s last read. When the busy runners outnumber the jobs GitHub showed on them, the card says so. "Other runners" drain, are offline or belong to a removed machine: they are not among the busy ones here. A busy runner can also be on a job of a repo that isn\'t watched.', JOBS_SCOPE, ls.unconfirmed ? UNCONFIRMED : null, ls.runningEarlier ? facts([row('earlier', 'Read earlier', lastRead(ls.runningEarlier))]) : null,
      'Likely done: its runner went idle, GitHub still shows it running. Not in the number.'].filter(Boolean),
  });
}

// The four cards. ls: the page's liveState. jobsHref: the list of open jobs,
// which the figures add their filter to.
export function liveTiles(d, ls, { machines = null, inScope = () => true, jobsHref = '#/jobs?window=7d' } = {}) {
  const queueHref = `${jobsHref}&status=queued`;
  const known = !ls.stale || !!ls.stale.asOf;
  const kinds = known && ls.waiting ? ((d.waiting && d.waiting.groups) || []).map(g => jobKind(g, ls.at, !!d.waiting.scoped)) : [];
  return [machinesTile(d, { machines, inScope }), runnersTile(d, ls, kinds, known, queueHref), waitingTile(ls, kinds, known, queueHref, jobsHref), runningTile(ls, known, jobsHref)];
}
