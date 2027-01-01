// Overview: is the fleet healthy, how busy is it, are jobs waiting.
// Layout: the Warnings section (only when something is wrong or was
// dismissed; collapsible, each row dismissible), a "Live now" tile
// row, a tile row for the picked window, one timeline for runners,
// waiting jobs and queue time, then live and recent jobs. Only utilization
// and coverage stop at the seven-day raw sample limit.
import { dryRunLine } from '../burst.js';
import { h, fmtPct, fmtDur, fmtNum, isNum, ago, fmtAgo, elapsed } from '../dom.js';
import { api, ApiError } from '../api.js';
import { rebuilt, runnerStates, runnerSummary, waitingSummary, runnerChartHasData, legend, chartSlot, dataToggle } from '../charts.js';
import { pill, icon, jobPill, unconfirmedCell, stoppedOnPurpose } from '../status.js';
import * as ui from '../ui.js';
import * as projects from '../projects.js';
import * as labels from '../runnerlabels.js';
import * as kit from '../kit/index.js';
import { osIcon } from '../icons/platform.js';
import * as dr from '../drain.js';
import { CONNECT_HREF, ADD_MACHINE_HREF, WATCH_HREF } from '../ghstate.js';
import { providerName, outsideLabel, outsideTitle, OWN_NO_AGENT, OWN_NO_AGENT_HELP, OWN_NO_AGENT_LIMITS, OTHER_HELP } from '../providers.js';
import { setupChecklist, exposureItems } from '../fleetflow.js';
import { groupWords, TAKE_RULE, LABELS_RULE, askWords, whyLines, waitKind, waitedS, causeText, queueRowsPlan, plainWhy, reservedMatchWords, capabilityState, capabilityNotes, possibleCells, matchingCells } from '../waiting.js';
import { alertWords, alertKind } from '../pressure.js';
import { consentLines } from '../consent.js';
import { lucide } from '../icons/lucide.js';
import * as warnings from '../warnings.js';
import { CREDENTIAL_WORD, tokenBanner, tokenWarning } from '../tokensource.js';
import { syncNow } from '../syncnow.js';
import { pauseBanner, pausedUntil, pauseWhy, requestsUsed, slowedWords, slowedWhy } from '../syncpause.js';
import { staleSync, staleQueue, unreadRuns, asOf, asOfClock, waitsTo, staleLine, staleMark, sinceThen, staleCapability, LIVE_NOTE } from '../stale.js';
import { liveTiles, mayBe } from '../livecards.js';
import { timingPanel } from '../machine_timing.js';
import { costTile, costWarning } from '../costs.js';
import { windowTiles, minutesSplit, outsideProviders, minText, shareText } from '../windowcards.js';
import { clock, clockOrStamp, lastRead, stamp, timeSlot, zoneCaption } from '../clock.js';

// The Overview's windows; the server says which it offers now (90d once job
// history reaches back 60 days, Overview.windows).
const OVERVIEW_WINDOWS = ['1h', '24h', '7d', '14d', '30d', '90d'];
// Drill-downs to the Jobs page carry the Overview's window; Jobs goes back
// 30 days, so past that they open its last 30 days and say so.
function jobsLink(win) {
  const ok = ui.WINDOWS.includes(win);
  return { win: ok ? win : '30d', note: ok ? null : 'opens the Jobs page for the last 30 days, its longest window' };
}
// The window's length in ms.
const WINDOW_MS = { '1h': 3600e3, '24h': 86400e3, '7d': 7 * 86400e3, '14d': 14 * 86400e3, '30d': 30 * 86400e3, '90d': 90 * 86400e3 };
// Sample-based numbers cover less than the window (Overview.sample_window).
const shortSamples = (d, win) => !!d.sample_window && d.sample_window !== win;
const SAMPLES_KEPT = 'machine samples kept 7 days';

export const refreshMs = 10000;
export const title = () => 'Overview';

// A job waiting longer than this makes the attention rows.
const WAIT_ALERT_S = 60;
// At most this many waiting groups get their own attention row.
const MAX_GROUP_ROWS = 3;

const WINDOW_WORDS = { custom: 'Selected range', '1h': 'Last hour', '24h': 'Last 24h', '7d': 'Last 7 days', '14d': 'Last 14 days', '30d': 'Last 30 days', '90d': 'Last 90 days' };

// Machine details are only fetched for online machines with runners down,
// to name failing runners; a healthy fleet costs no extra requests.
const MAX_DETAIL_FETCHES = 8;

// The URL keeps the preset to return to, but an API request uses either
// that preset or the two fixed instants, never both.
function selectedRange(q) {
  if (!q.has('from') && !q.has('to')) return null;
  if (['from', 'to'].some(k => q.getAll(k).length !== 1 || !q.get(k))) {
    throw new ApiError(400, 'bad_request', 'A custom range needs one start and one end time.');
  }
  return { from: q.get('from'), to: q.get('to') };
}

function preset(ctx, window) {
  ctx.setQuery({ window, from: null, to: null });
}

export function loadFailed(ctx) {
  if (ctx.query.has('from') || ctx.query.has('to')) {
    return kit.action({ label: 'Show last 7 days', small: true, onClick: () => preset(ctx, '7d') });
  }
}

// Use the same in-place navigation as the project picker, so only the last
// response can paint. Keep parent intervals in this history entry. A link
// opened in a new tab can always return to the preset.
async function zoomTo(ctx, range, next) {
  // The outgoing chart and both return buttons still exist while its
  // replacement loads. None of them owns the new history entry.
  if (ctx.main.getAttribute('aria-busy') || (range?.from || null) !== ctx.query.get('from') ||
      (range?.to || null) !== ctx.query.get('to')) return;
  const zoom = [...(history.state?.zoom || [])];
  const window = ui.windowOf(ctx, '24h', OVERVIEW_WINDOWS);
  if (next) {
    if (range && next.from === Date.parse(range.from) && next.to === Date.parse(range.to)) return;
    if (range) zoom.push({ from: range.from, to: range.to });
    const utc = t => new Date(t).toISOString().replace('.000Z', 'Z');
    next = { from: utc(next.from), to: utc(next.to) };
  } else {
    next = zoom.pop() || { from: null, to: null };
  }
  const said = next.from ? timeSlot(next.from, next.to) : WINDOW_WORDS[window];
  // Keep the plot in view when the history note or summary changes height.
  const before = ctx.main.querySelector('.runner-states')?.getBoundingClientRect();
  const y = globalThis.scrollY;
  const load = ctx.setFilter({ window, ...next }, { zoom, said });
  const nav = ctx.nav;
  await load;
  if (!before || before.bottom < 0 || before.top > innerHeight || scrollY !== y || nav !== ctx.nav || !ctx.main.isConnected) return;
  const after = ctx.main.querySelector('.runner-states')?.getBoundingClientRect();
  if (after) globalThis.scrollBy(0, after.top - before.top);
}

export async function load(ctx) {
  const range = selectedRange(ctx.query);
  const sel = await projects.selection(ctx);
  const labelSel = labels.selection(ctx, sel.repos);
  const [ov, machines, costs] = await Promise.all([
    api.overview(ui.windowOf(ctx, '24h', OVERVIEW_WINDOWS), sel.repos, labelSel.selected, labelSel.groups, range),
    api.machines().then(r => r.items || [], () => null),
    api.costs().catch(() => null),
  ]);
  if (range && (!ov.range || Date.parse(ov.range.from) !== Date.parse(range.from) || Date.parse(ov.range.to) !== Date.parse(range.to))) {
    throw new ApiError(400, 'bad_request', 'The server did not return the selected time range.');
  }
  // A machine that drains has its own Draining row: its stopped runners
  // are expected, not a problem to name here.
  const suspects = (machines || []).filter(m => !dr.drainHolds(m) && m.status !== 'offline' && m.runners.offline > 0).slice(0, MAX_DETAIL_FETCHES);
  const details = await Promise.all(suspects.map(m => api.machine(m.id, '1h').catch(() => null)));
  return { ov, machines, costs, details: details.filter(Boolean), sel, labelSel };
}

const machineHref = id => `#/machines/${encodeURIComponent(id)}`;
const viewMachine = id => ({ label: 'View machine', href: machineHref(id), small: true });
// The live list holds active jobs created in the last 72 h; the Jobs page's
// 7-day window covers all of them (its default 24 h would drop older ones).
const OPEN_JOBS_HREF = '#/jobs?window=7d';
const QUEUE_HREF = `${OPEN_JOBS_HREF}&status=queued`;

// The open jobs now. Every number is the server's exact count
// (Overview.live), never the rows of the live list, which stops at 200 jobs.
// Counts take the jobs open at the last successful sync: confirmed ones, or
// while no sync is current (stale) the last known, which every reader marks
// with their time. Other unconfirmed rows (SPEC.md §3.1) stay in the table,
// marked, but are only counted as unconfirmed.
export function liveState(d) {
  const { total, waiting, queued, pending = 0, oldest_created_at: created, running, running_fleet: onFleet, running_own_no_agent: onOwn = 0, unconfirmed, probably_finished: finished = 0,
    waiting_earlier_read: waitingEarlier, running_earlier_read: runningEarlier } = d.live;
  // The Jobs status filter takes one value; link only when it covers all of them.
  const allQueued = waiting > 0 && queued === waiting;
  // Waits are measured to at: the last queue read, or the last sync while that
  // is all that is known.
  const stale = staleSync(d.github), staleWaits = staleQueue(d.github), at = waitsTo(stale, d.github);
  const oldest = created ? waitedS(d.live, at) : 0;
  // The runners the agents report busy, against the running jobs GitHub showed
  // on the same runners: up, on a machine that is online and not draining
  // (#744). Its other jobs say nothing about these runners. sure: they can only
  // be on these jobs; maybe: some could be other projects', or idle by now.
  // all: the busy runners are every running job, as GitHub showed none elsewhere
  // and no draining runner is busy. A server without those two numbers: every
  // job on a machine with an agent, and any drain may hide one.
  const { busy: sure = 0, busy_maybe: maybe = 0, busy_draining: draining = d.machines.draining || d.runners.draining } = d.live_runners || {};
  const beside = d.live.running_serving ?? onFleet;
  const known = !stale || !!stale.asOf;
  const apart = running > beside || draining;
  const behind = !known ? null : sure > beside ? (maybe || apart ? 'some' : 'all') : sure + maybe > beside ? 'maybe' : null;
  return { rows: d.running || [], scoped: !!d.runner_scope?.scoped, sure, maybe, draining: d.live_runners?.busy_draining || 0, behind, stale, staleWaits, unread: unreadRuns(d.github), readAt: d.github.queue?.read_at || d.github.last_success_at || '', at, total, waiting, pending, running, onFleet, apartOnFleet: onFleet - beside, onOwn, oldest, allQueued, unconfirmed, finished, waitingEarlier, runningEarlier };
}

const SCALER_WORDS = {
  job_lost: 'lost a job at a stop',
  job_not_taken: 'GitHub gave up on a job: no runner took it',
  no_effect: 'start or stop had no effect',
  listeners_short: 'came on without a runner for every job',
  vm_gone: 'has no VM in Azure any more',
  start_slow: 'was started, a runner is still missing',
  start_unresolved: 'start unresolved · check Azure',
  hands_off_wait: 'job waiting · matching machine excluded',
  hands_off_new: 'new hands-off exclusion',
  hands_off: 'check the owner’s machine inventory',
  stop_slow: 'is stopping for long',
  stop_late: 'is not stopped, though due',
  power_unknown: 'may still be running · nobody can say whether it is on',
  stop_check_slow: 'stays on · job check too slow',
  stop_unproven: "stays on · can't prove its runners are free",
  labels_not_back: 'takes no jobs · labels missing after a hold',
  hold_not_set: 'not stopped · job labels not known to be off',
  limit_reached: 'Daily limit reached: no machine starts',
  last_on_budget: 'stays on · daily limit blocks restart',
  azure_sign_in: "Can't sign in to Azure",
  certificate: 'Certificate for Azure ends soon',
  cant_read: "can't be read, never started or stopped",
  jobs_stale: 'Waiting jobs were read too long ago: no machine starts or stops',
  queue_not_read: 'Not every waiting job is known: no machine stops',
  runners_stale: "GitHub's runner list is too old: no start, no stop",
  starts_held: 'No GitHub request left for a start: jobs wait',
  guard_ends: 'to be turned off by Azure soon, also during a job: shutdown time not renewed',
  guard_silent: 'off now, shutdown time not renewed',
  guard_unread: 'shutdown time unreadable',
  guard_missing: 'may not be turned off by Azure if AgentSmith stopped',
};

// Offline and a fault, so with an offline row of its own.
function offlineFault(m) {
  // Stopped on purpose is no warning (SPEC §3.2).
  if (m.status !== 'offline' || m.stopped) return false;
  // Listed under Draining instead (SPEC §7).
  if (dr.drainHolds(m)) return false;
  // A refused machine is offline by the one "current" rule; the agent
  // line counts it, so it is not listed twice.
  return !(m.agent && m.agent.rejected);
}

// Everything wrong right now, worst first. Each row: a status shape, the
// target, a muted meta value and one action. Empty for a healthy fleet.
function attentionItems(d, machines, details, ls) {
  const items = [];
  for (const m of machines || []) {
    if (!offlineFault(m)) continue;
    items.push({
      key: `machine:${m.id}`,
      kind: 'offline', what: [osIcon(m.host && m.host.os), h('strong', null, m.display_name), ' offline'],
      meta: m.last_seen_at ? `Last seen ${fmtDur(elapsed(m.last_seen_at))} ago` : 'Never checked in',
      action: viewMachine(m.id),
    });
  }
  if (!machines && d.machines.offline > 0) {
    items.push({
      key: 'machines-offline', sig: `offline:${d.machines.offline}`,
      kind: 'offline', what: `${d.machines.offline} machine${d.machines.offline > 1 ? 's' : ''} offline`,
      action: { label: 'View machines', href: '#/machines', small: true },
    });
  }
  for (const md of details) {
    for (const r of md.runner_list || []) {
      const name = h('span', { class: 'mono' }, r.name || 'unnamed runner');
      const on = [' on ', osIcon(md.host && md.host.os), md.display_name];
      if (r.failing) {
        items.push({
          kind: 'fail', what: [name, ' failing', ...on], meta: 'Restarts stopped',
          key: `runner:${md.id}:${r.root_hash}`,
          info: 'The agent gave up restarting this runner after repeated crashes.',
          action: viewMachine(md.id),
        });
      } else if (!r.listener && !stoppedOnPurpose(r)) {
        items.push({ key: `runner:${md.id}:${r.root_hash}`, kind: 'offline', what: [name, ' not listening', ...on], action: viewMachine(md.id) });
      }
    }
  }
  // Machine pressure and slow jobs (SPEC.md §6, #188): the server's
  // MachineAlerts, the same kinds and severities as MCP. Critical first.
  const byId = new Map((machines || []).map(m => [m.id, m]));
  for (const a of d.machine_alerts || []) {
    const w = alertWords(a);
    const m = byId.get(a.machine_id);
    items.push({
      key: `${a.kind}:${a.machine_id}`,
      // A dismissed disk row shows again when another disk becomes the fullest.
      sig: a.disk_mount ? `${alertKind(a)}:${a.disk_mount}` : undefined,
      kind: alertKind(a),
      what: [m ? osIcon(m.host && m.host.os) : null, h('strong', null, a.machine), ` ${w.what}`],
      meta: w.meta,
      detail: w.hint ? [w.hint] : null,
      info: w.tip,
      action: viewMachine(a.machine_id),
    });
  }
  // Start and stop of machines (SPEC.md §3.10): the server's list, as in MCP.
  for (const a of d.scaler_alerts || []) {
    const m = byId.get(a.machine_id);
    // The public id separates repeated exclusions and their releases.
    const notice = a.code === 'hands_off_new';
    const words = notice && !a.event_id ? 'Cannot read recent hands-off exclusions'
      : a.code === 'guard_ends' && elapsed(a.due_at) ? 'turned off by Azure, or due to be: shutdown time not renewed' : SCALER_WORDS[a.code];
    const detail = a.code === 'hands_off_wait' ? a.requires : a.event_id;
    items.push({
      key: `scaler:${a.code}:${a.machine_id || ''}${detail ? ':' + detail : ''}`,
      sig: a.code === 'last_on_budget' ? JSON.stringify([a.severity, a.day_start, a.requires, a.usd_per_hour])
        // Shown again when another machine joins and at the next outage, not
        // when only the text changes: it holds times.
        : a.code.startsWith('guard_') ? JSON.stringify([a.severity, (a.machines || []).map(x => x.id).sort(), a.since]) : undefined,
      kind: a.severity === 'critical' ? 'fail' : 'warn',
      what: [m ? osIcon(m.host && m.host.os) : null, a.machine ? h('strong', null, a.machine) : a.code.startsWith('guard_') ? 'Several machines' : null, a.machine || a.code.startsWith('guard_') ? ' ' : null, words || 'Start and stop needs a look'],
      meta: [a.repo, a.since && `${fmtDur(elapsed(a.since))} ago`].filter(Boolean).join(' · ') || null,
      info: a.text,
      action: a.job_id ? { label: 'View job', href: ui.jobHref({ id: a.job_id }), small: true }
        : notice ? { label: 'Settings', href: '#/settings', small: true }
        : a.machine_id ? viewMachine(a.machine_id) : null,
    });
  }
  // One line for agent versions: behind this server, or refused.
  const ag = d.agents || {};
  if (ag.behind || ag.rejected) {
    const parts = [];
    if (ag.behind) parts.push(`${ag.behind} agent${ag.behind > 1 ? 's' : ''} behind server`);
    if (ag.rejected) parts.push(`${ag.rejected} upgrade required`);
    items.push({
      key: 'agent-drift', sig: `${ag.rejected ? 'fail' : 'warn'}:${ag.behind || 0}:${ag.rejected || 0}`,
      kind: ag.rejected ? 'fail' : 'warn', what: parts.join(' · '),
      action: { label: 'View machines', href: '#/machines', small: true },
    });
  }
  // One row per self-hosted waiting group (#187): what the jobs ask for,
  // the runners that match and their machine's pressure, why each idle
  // runner can't take them. Severity like MCP: over 10 min a warning, over
  // 30 min critical.
  const plan = queueRowsPlan(d.waiting, ls.at, WAIT_ALERT_S, MAX_GROUP_ROWS);
  // Under a runner filter each row is about the runners in it, and its words
  // say so. Under a project filter alone the idle runners are
  // fleet-wide: the last line says so.
  const sel = !!d.waiting?.scoped;
  const filtered = !sel && !!(d.repos && d.repos.length);
  // From an old sync the rows stay, said as last known.
  const old = ls.stale;
  const then = () => (old ? h('span', { 'data-scope': 'waiting-stale' }, `${staleLine(old)} Some may have started since.`) : null);
  const oldestMeta = s => (old ? `Oldest had waited ${fmtDur(s)} ${asOfClock(old)}` : `Oldest ${fmtDur(s)}`);
  const words = t => (old ? sinceThen(t) : t);
  for (const { g, waitS } of plan.rows) {
    const [o, r] = g.repo.split('/');
    items.push({
      key: `queue:${g.repo}:${(g.labels || []).join(',')}`,
      kind: waitKind(waitS),
      // The row says what waits and, in one plain sentence, why. What the
      // jobs ask for, the runners that match and each idle runner's reason
      // sit behind the "Why" toggle.
      what: [h('strong', null, `${g.jobs} job${g.jobs > 1 ? 's' : ''} ${old ? 'last known waiting' : 'waiting'}`), ` · ${g.repo}`],
      meta: oldestMeta(waitS),
      // A match on a release-only runner stays on the row: it must never
      // read as all is well (SPEC §7).
      detail: [then(), h('span', { class: 'att-plain', 'data-scope': 'waiting-plain' }, words(plainWhy(g, sel))),
        reservedMatchWords(g) ? h('span', { 'data-scope': 'waiting-reserved' }, `${reservedMatchWords(g)}.`) : null,
        ...consentLines(g)].filter(Boolean),
      moreLabel: 'Why',
      // Under a project filter the idle runners are fleet-wide, like the
      // Busy runners card: the last line says so.
      more: [['They need: ', h('span', { class: 'mono' }, askWords(g))],
        ...whyLines(g, sel).filter(l => l !== reservedMatchWords(g)).map(words).map((l, i, all) => (filtered && (g.idle || []).length && i === all.length - 1 ? [l, ' ', projects.fleetWide()] : l))],
      info: [kit.tipFacts([['Labels', h('span', { class: 'mono' }, (g.labels || []).join(', '))], ['Why', words(causeText(g, sel))]]),
        (g.matching || []).some(m => (m.pressure || []).length) ? 'Disk, memory, swap and load are agent-reported: the machine sends them.' : null].filter(Boolean),
      actions: [
        o && r ? { label: 'Routing', href: `#/repos/${encodeURIComponent(o)}/${encodeURIComponent(r)}?tab=routing`, small: true } : null,
        ls.allQueued ? { label: 'View queue', href: QUEUE_HREF, small: true } : null,
      ],
    });
  }
  // GitHub-hosted or unlabelled jobs: one counting row from their own count
  // and oldest wait, so an old hosted job never hides behind (or raises) the
  // self-hosted rows. A server without Overview.waiting: the live list.
  const legacy = !d.waiting && ls.waiting;
  if (plan.other || (legacy && ls.oldest > WAIT_ALERT_S)) {
    // Hosted jobs have no fleet route: no Routing button, no idle reasons.
    const groups = legacy ? [] : plan.other.groups;
    const routing = null;
    const n = legacy ? ls.waiting : plan.other.jobs, oldest = legacy ? ls.oldest : plan.other.oldestS;
    items.push({
      key: 'queue',
      kind: waitKind(oldest), what: [`${n} job${n > 1 ? 's' : ''} ${old ? 'last known waiting' : 'waiting'}`,
        legacy ? null : h('span', { class: 'att-why', 'data-scope': 'waiting-why' }, ' · GitHub-hosted or unlabelled')],
      meta: oldestMeta(oldest),
      detail: old ? [then()] : null,
      info: groups.length ? groups.slice(0, 6).map(g => kit.tipFacts([[h('span', { class: 'mono' }, `${g.repo} · ${(g.labels || []).join(', ') || 'no labels'}`), groupWords(g)]])) : null,
      actions: [
        routing ? { label: 'Routing', href: routing, small: true } : null,
        ls.allQueued ? { label: 'View queue', href: QUEUE_HREF, small: true } : null,
      ],
    });
  }
  const g = d.github;
  const token = tokenWarning(g);
  if (token) items.push(token);
  // A pause has its own banner above (pauseBanner), not a failure row.
  if (g.configured && g.last_error && !pauseWhy(g)) {
    items.push({
      kind: 'fail', what: 'GitHub sync failing', key: 'github-sync-error',
      meta: g.next_retry_at ? `Retry ${clock(g.next_retry_at)}` : null,
      info: kit.tipFacts([['Error', g.last_error]]),
      action: { label: 'GitHub settings', href: CONNECT_HREF, small: true },
    });
  }
  if (g.configured && g.checks_refused) {
    items.push({ kind: 'warn', key: 'github-checks', meta: g.checks_unread ? `${g.checks_unread} job${g.checks_unread > 1 ? 's' : ''} not checked` : null,
      what: `Can't tell when GitHub gives up on a job: ${g.source === 'poll_token' ? "GitHub doesn't let the stored token read checks" : 'the GitHub App needs Checks: read'}` });
  }
  return items;
}

// GitHub sync status for the page header: one compact item, counters in the
// InfoTip. Null when GitHub is not connected (the banner covers that).
function syncStatus(ctx, g) {
  if (!g.configured) return null;
  const slowed = slowedWords(g), queue = g.queue || {};
  const facts = kit.tipFacts([
    ['Last sync', g.last_success_at ? ago(g.last_success_at) : kit.dash()],
    queue.failed && queue.last_error ? ['Queue read error', queue.last_error] : null,
    CREDENTIAL_WORD[g.source] ? ['Signs in with', CREDENTIAL_WORD[g.source]] : null,
    ['Watched repos', String(g.watched_repos)],
    ['API requests left', isNum(g.rate_remaining) ? fmtNum(g.rate_remaining) : kit.dash()],
    ...requestsUsed(g),
    g.next_retry_at ? ['Next retry', clock(g.next_retry_at)] : null,
    slowed ? ['Slowed', slowedWhy(g)] : null,
  ]);
  let state;
  if (pauseWhy(g)) state = pill('warn', pausedUntil(g), pauseWhy(g));
  else if (g.last_error) state = pill('fail', 'GitHub sync failing');
  else if (g.next_retry_at) state = pill('warn', `GitHub sync paused until ${clock(g.next_retry_at)}`);
  else if (g.last_success_at && g.stale) state = pill('warn', `GitHub synced ${fmtAgo(g.last_success_at)}: outdated`);
  else if (g.last_success_at) state = h('span', { class: 'pill pass' }, icon('pass'), h('span', { class: 'word' }, 'GitHub synced ', ago(g.last_success_at)));
  else state = pill('queued', 'GitHub not synced yet');
  return h('span', { class: 'sync' }, state, queue.read_at ? h('span', { class: 'muted', 'data-scope': 'queue-read' }, 'queue read ', ago(queue.read_at)) : null, slowed ? h('span', { class: 'sync-slowed', 'data-scope': 'sync-slowed' }, icon('warn'), slowed) : null, kit.infoTip([facts], { label: 'GitHub sync details', key: 'github-sync' }), syncNow(ctx, g));
}

// GitHub approved, and Settings waits for a confirm: never "connected".
function githubConfirmBanner() {
  return h('div', { class: 'statusline', role: 'status', 'data-scope': 'github-banner' },
    icon('warn'), h('span', null, 'GitHub: one more step in Settings'),
    h('span', { class: 'spacer' }),
    kit.action({ label: 'Finish in Settings', href: CONNECT_HREF, small: true }));
}

function githubBanner() {
  return h('div', { class: 'statusline', role: 'status', 'data-scope': 'github-banner' },
    icon('warn'), h('span', null, 'GitHub disconnected'),
    h('span', { class: 'spacer' }),
    kit.action({ label: 'Connect GitHub', href: CONNECT_HREF, icon: 'plug', small: true }));
}

// Draining (SPEC §7): one row per machine with a drain, but not one listed as
// offline above; its one-line state,
// "last known HH:MM PT" as its own label when stale; the line never repeats it.
function drainingRows(d, machines) {
  // Machines only adds the OS glyph; state, words and shape come from
  // Overview's own summary.
  const byId = new Map((machines || []).map(m => [m.id, m]));
  // Undrained on the machine and now offline: listed as offline above, and
  // only there. Without such a row it stays here, never in neither.
  const listed = sum => sum.state === 'overridden' && byId.has(sum.machine_id) && offlineFault(byId.get(sum.machine_id));
  const list = (d.draining || []).filter(sum => !listed(sum));
  if (!list.length) return null;
  // Two numbers, a zero left out: the first is the machines card's "N
  // draining", which leaves out a drain undone on the machine.
  const undone = list.filter(sum => sum.state === 'overridden').length, drains = list.length - undone;
  const head = [drains ? `Draining · ${drains}` : '', undone ? `Undrained locally · ${undone}` : ''].filter(Boolean).join(' · ');
  return h('section', { class: 'attention draining', 'aria-label': drains ? 'Draining' : 'Undrained locally', 'data-scope': 'draining' },
    h('h2', { class: 'draining-head' }, head),
    list.map(sum => {
      const m = byId.get(sum.machine_id);
      return h('div', { class: 'attention-item', 'data-scope': `drain:${sum.machine_id}` },
        h('span', { class: ['att-shape', dr.summaryKind(sum)] }, icon(dr.summaryKind(sum))),
        h('span', { class: 'att-what' }, m ? osIcon(m.host && m.host.os) : null,
          h('a', { href: machineHref(sum.machine_id) }, h('strong', null, sum.machine_name)),
          h('span', null, dr.summaryLine(sum))),
        sum.stale ? h('span', { class: 'att-meta' }, dr.staleLabel(sum)) : null,
        sum.until ? h('span', { class: 'att-meta' }, dr.untilWords(sum.until)) : null,
        h('span', { class: 'spacer' }),
        kit.action(viewMachine(sum.machine_id)));
    }));
}

// Why some jobs of a count have an older read than the rest.
const EARLIER_RULE = 'With many open runs, GitHub is asked about them in turns to save requests. These jobs are counted; one that finished since leaves the count on its turn.';

function liveRow(d, ls, fw, opts) {
  // Costs are of the whole fleet: a project or runner filter does not split them.
  const cost = opts.costs === undefined ? null : costTile(opts.costs, { tag: fw() ? projects.fleetWide() : null });
  return kit.statRow({
    title: 'Live now', stack: !cost, five: !!cost,
    // Said once for the row, not on every tile, and naming the two tiles
    // it is about: the job cards keep the project filter and name their read.
    note: h('span', { class: 'row-note', 'data-scope': 'live-scope' }, 'Machines and runners: ', fw() ? [fw(), ' · '] : null, 'live from agents'),
    tiles: [...liveTiles(d, ls, { ...opts, jobsHref: OPEN_JOBS_HREF }), cost].filter(Boolean),
  });
}

// The Live jobs table without a row. It says that nothing runs or waits only
// when the read is current and complete and no runner is busy either.
function noLiveJobs(d, ls) {
  const old = ls.stale || ls.staleWaits, sure = d.live_runners ? ls.sure + ls.draining : d.runners.busy || 0;
  const busy = [sure ? `${fmtNum(sure)} busy ${sure === 1 ? 'runner' : 'runners'} reported by agents` : null, ls.maybe ? mayBe(ls.maybe, sure > 0) : null].filter(Boolean).join(' · ');
  if (old) return `${old.asOf ? `Nothing was running or waiting ${asOf(old.asOf)}` : 'Running and waiting jobs are not known: GitHub has not synced yet'}${busy ? ` · ${busy}` : '.'}`;
  if (!busy && !ls.unread) return 'Nothing running or waiting.';
  return [`No running or waiting jobs at the last GitHub read${ls.readAt ? `, ${fmtAgo(ls.readAt)}` : ''}`,
    ls.unread, busy || null].filter(Boolean).join(' · ');
}

// Runners by what jobs ask for (SPEC §7, Overview.capability): one row per
// label set, so spare capacity is read per kind of job. The server matches,
// under a runner filter the selected runners only.
const MAX_CHIPS = 8;
function labelChips(c) {
  const a = c.ask || {};
  const words = [a.os, a.arch, ...(a.labels || [])].filter(Boolean);
  // Nothing beyond self-hosted: any runner of the repo.
  const all = words.length ? words : c.labels;
  return h('span', { class: 'cap-labels', title: c.labels.join(', ') },
    all.slice(0, MAX_CHIPS).map(l => h('span', { class: 'chip' }, l)),
    all.length > MAX_CHIPS ? h('span', { class: 'muted small' }, `and ${all.length - MAX_CHIPS} more`) : null);
}
function capabilityPanel(d, win, st) {
  if (!Array.isArray(d.capability)) return null;
  const rows = d.capability, notes = capabilityNotes(d);
  if (!rows.length && !notes.length) return null;
  const words = (WINDOW_WORDS[win] || win).toLowerCase();
  const at = waitsTo(st, d.github);
  // A second line under a cell's number.
  const under = t => (t ? h('span', { class: 'muted small cap-under' }, ` ${t}`) : null);
  // Runners that only might (group access not verified, labels not known), in words.
  const might = (c, part) => under((possibleCells(c) || {})[part]);
  const cols = [
    { label: 'Jobs ask for', cell: labelChips },
    { label: 'State', cell: c => pill(...(st ? staleCapability(c, capabilityState(c, d.waiting, at)) : capabilityState(c, d.waiting, at))) },
    // The runners with the labels, of every repo that asks; while jobs wait, how many of
    // them serve those jobs' repos, when that is fewer.
    { label: 'Runners', full: 'Runners with these labels', num: true, cell: c => {
      const n = matchingCells(c);
      return [String(n.match), under(n.noAgent.match),
        c.waiting > 0 && n.waiting < n.match ? under(`(${n.waiting} for the waiting ${c.waiting === 1 ? 'job' : 'jobs'})`) : null,
        might(c, 'match'), under(n.unread)];
    } },
    { label: 'Busy', num: true, cell: c => [String(matchingCells(c).busy), under(matchingCells(c).noAgent.busy), might(c, 'busy')] },
    { label: 'Idle', num: true, cell: c => [String(matchingCells(c).idle), under(matchingCells(c).noAgent.idle), might(c, 'idle')] },
    { label: st ? 'Waiting, last known' : 'Waiting', full: 'Jobs waiting', num: true, cell: c => String(c.waiting) },
    { label: st ? 'Oldest wait, last known' : 'Oldest wait', num: true, cell: c => {
      const longest = c.waiting ? waitedS(c, at) : null;
      if (longest === null) return kit.dash();
      const wait = fmtDur(longest);
      return st ? h('span', { title: `Had waited ${wait} ${asOfClock(st)}` }, wait) : wait;
    } },
    { label: d.range ? 'Jobs in range' : `Jobs, ${win}`, full: `Jobs, ${words}`, num: true, cell: c => fmtNum(c.jobs) },
  ];
  const head = [h('h2', null, 'Runners by what jobs ask for'), runnerScopeTag(d.runner_scope), kit.infoTip([
    d.waiting?.scoped ? 'Only the runners the filter selects are counted here; the jobs are every waiting job, whichever runners can take it.' : null,
    `One row per set of labels that jobs ask for: the jobs waiting now and the jobs that ran on your runners in the ${words}.`,
    `${TAKE_RULE} A runner can be counted in more than one row.`,
    'The runners with these labels serve any repo that asks for them. While jobs wait, the state is about the runners that serve those jobs\' repos.',
    'Not verified: an org runner that has the labels, but GitHub\'s runner group list is missing or out of date, the runner is not matched to one group member, or the repo is not on its group\'s list. It might take the job, so it is counted apart, never as able.',
    LABELS_RULE,
    'Still unknown: which runner group a job asks for (GitHub gives only its labels, so a job that names only a group is in no row), whether a group is limited to some workflows, and access through groups inherited from an enterprise.',
    'GitHub-hosted jobs are left out.',
  ].filter(Boolean), { label: 'About runners by what jobs ask for', key: 'capability' })];
  let table = null;
  if (rows.length) {
    // Too narrow for every column: the table scrolls sideways in the panel,
    // never the page. In the tab order, so arrow keys scroll it too.
    table = ui.table(cols, rows, { rowKey: c => `capability:${c.labels.join(',').toLowerCase()}` });
    for (const [k, v] of [['tabindex', '0'], ['role', 'region'], ['aria-label', 'Runners by what jobs ask for, table']]) table.setAttribute(k, v);
  }
  const panel = panelWith(head, null, [
    st ? h('div', { class: 'muted small cap-note', 'data-scope': 'capability-stale' }, 'Waiting jobs: ', staleMark(st), ` ${LIVE_NOTE}`) : null,
    d.range ? h('div', { class: 'muted small cap-note' }, 'Only the Jobs in range column follows the selection.') : null,
    table,
    notes.map(t => h('div', { class: 'muted small cap-note', 'data-scope': 'capability-note' }, t)),
  ], true);
  panel.classList.add('capability-panel');
  return panel;
}

// ownRunnersCell: the operator's runners without an agent, what that means,
// which runners they are, and how to see them.
function ownRunnersCell(p, link) {
  const names = p.runners || [];
  return h('div', { class: 'own-runners', 'data-scope': 'own-no-agent' }, link, ' ',
    kit.infoTip(OWN_NO_AGENT_LIMITS, { label: 'About your runners without an agent', key: 'providers:own-no-agent' }),
    h('div', { class: 'muted small' }, OWN_NO_AGENT_HELP, ' ', h('a', { href: ADD_MACHINE_HREF }, 'Add machine')),
    names.length ? h('div', { class: 'small' }, names.map((n, i) => [i ? ', ' : null, h('span', { class: 'mono' }, n)]),
      p.runners_more > 0 ? ` and ${p.runners_more} more` : null) : null);
}

// Minutes and jobs per provider without an agent, each linking to its jobs.
function providersPanel(d, win) {
  const { providers, totalS } = minutesSplit(d);
  if (!providers.length) return null;
  const jl = jobsLink(win);
  const jobsHref = p => `#/jobs?window=${encodeURIComponent(jl.win)}&provider=${encodeURIComponent(p.provider)}`;
  const cols = [
    { label: 'Provider', cell: p => {
      const name = p.name || providerName(p.provider);
      const link = d.range ? name : h('a', { href: jobsHref(p), title: jl.note }, name);
      if (p.provider === OWN_NO_AGENT) return ownRunnersCell(p, link);
      return p.provider === 'other' ? h('span', null, link, ' ', kit.infoTip(OTHER_HELP, { label: 'About Other', key: 'providers:other' })) : link;
    } },
    { label: 'Jobs', num: true, cell: p => (isNum(p.jobs) ? fmtNum(p.jobs, 0) : kit.dash()) },
    { label: 'Minutes', num: true, cell: p => minText(p.secs) },
    { label: 'Share of runner minutes', num: true, cell: p => shareText(p.secs, totalS) || kit.dash() },
  ];
  const panel = panelWith([h('h2', null, `${outsideTitle(providers)} · ${(WINDOW_WORDS[win] || win).toLowerCase()}`)], null,
    ui.table(cols, providers, { rowKey: p => `provider:${p.provider}` }), true);
  panel.classList.add('providers-panel');
  return panel;
}

function zoomBack(ctx, range) {
  const fixed = ui.windowOf(ctx, '24h', OVERVIEW_WINDOWS);
  return kit.action({ label: history.state?.zoom?.length ? 'Zoom out' : `Back to ${fixed}`, icon: 'arrow-left', small: true, onClick: () => zoomTo(ctx, range, null) });
}

function windowRow(ctx, d, win, fw = () => null, scope = '') {
  const r = d.range;
  const windows = d.windows && d.windows.length ? d.windows : OVERVIEW_WINDOWS.slice(0, 5);
  const row = kit.statRow({
    title: r ? `Custom · ${timeSlot(r.from, r.to)}` : WINDOW_WORDS[win] || win, five: true,
    note: r ? zoomBack(ctx, r) : null,
    right: ui.windowPicker(ctx, win, windows, w => preset(ctx, w)),
    tiles: windowTiles(d, {
      // Under a filter the title names it, like the chip.
      jobs: { label: scope ? `Jobs · ${scope}` : 'Jobs', href: r ? null : `#/jobs?window=${encodeURIComponent(jobsLink(win).win)}&provider=fleet`, hrefNote: jobsLink(win).note },
      providerHref: r ? null : p => ({ href: `#/jobs?window=${encodeURIComponent(jobsLink(win).win)}&provider=${encodeURIComponent(p)}`, title: jobsLink(win).note }),
      utilization: { tag: [fw(), shortSamples(d, win) ? h('span', { class: 'fleet-wide', 'data-scope': 'samples-7d', title: `Utilization and telemetry cover the last 7 days: ${SAMPLES_KEPT}.` }, 'last 7 days') : null] },
    }),
  });
  if (r) row.classList.add('custom');
  return row;
}

// Bucket length in seconds from the points themselves (the server uses
// 1 min for 1h, 5 min for 24h, 1 h for 7d), falling back to the window's.
function bucketSeconds(pts, win) {
  return pts.length > 1 ? (Date.parse(pts[1].t) - Date.parse(pts[0].t)) / 1000 : { '1h': 60, '24h': 300 }[win] || 3600;
}

// "5 min", "1 h", "3 h 20 min".
function durWords(sec) {
  if (sec < 60) return `${sec} s`;
  const m = Math.round(sec / 60);
  if (m < 60) return `${Math.max(1, m)} min`;
  return m % 60 ? `${Math.floor(m / 60)} h ${m % 60} min` : `${m / 60} h`;
}

const lowerFirst = s => s.charAt(0).toLowerCase() + s.slice(1);

// "0.4", or "<0.1" for a busy average too small to round to one decimal.
function avgWords(v) {
  return v > 0 && v < 0.05 ? '<0.1' : fmtNum(v, 1);
}

// Busy share, peak and time without data, one line above the chart. The
// share counts sampled buckets, so the line names them ("5 min intervals",
// "hours"). A peak above today's fleet names the fleet instead of "of".
function runnersSummary(sum, total, stepS, ws) {
  const pct = sum.busyPct;
  const pctText = !isNum(pct) ? kit.dash() : pct > 0 && pct < 1 ? '<1%' : `${Math.round(pct)}%`;
  const unit = stepS === 3600 ? 'hours' : `${durWords(stepS)} intervals`;
  const peakOf = total <= 0 ? null
    : sum.peak > total ? [' (fleet now ', h('span', { class: 'mono' }, String(total)), ')']
      : [' of ', h('span', { class: 'mono' }, String(total))];
  return h('div', { class: 'chart-summary', 'data-scope': 'runners-summary' },
    sum.buckets ? [
      h('span', null, 'Busy in ', h('span', { class: 'mono' }, pctText), ` of sampled ${unit}`),
      h('span', { class: 'sep', 'aria-hidden': 'true' }, '·'),
      h('span', null, 'peak ', h('span', { class: 'mono' }, String(sum.peak)), peakOf),
    ] : h('span', null, 'No runner samples'),
    sum.buckets && sum.noDataS > 0 ? [h('span', { class: 'sep', 'aria-hidden': 'true' }, '·'),
      h('span', null, 'no runner data for ', h('span', { class: 'mono' }, fmtDur(sum.noDataS)))] : null,
    sum.rebuiltS > 0 ? [h('span', { class: 'sep', 'aria-hidden': 'true' }, '·'),
      h('span', { 'data-scope': 'rebuilt-summary' }, 'from job records for ', h('span', { class: 'mono' }, fmtDur(sum.rebuiltS)))] : null,
    h('span', { class: 'sep', 'aria-hidden': 'true' }, '·'),
    waitingWords(ws, unit),
    ws.rebuiltS > 0 && ws.rebuiltS !== sum.rebuiltS ? [h('span', { class: 'sep', 'aria-hidden': 'true' }, '·'),
      h('span', { 'data-scope': 'rebuilt-waiting-summary' }, 'waiting jobs from job records for ', h('span', { class: 'mono' }, fmtDur(ws.rebuiltS)))] : null,
    kit.infoTip([
      `Busy: ${unit} with samples in which at least one runner was busy, out of all ${unit} with samples. Time without data is left out.`,
      'One short job marks its whole period busy, so longer periods (7 days uses hours) read higher.',
      'Peak: most runners busy at once, at least (from interval averages).',
      'No runner data: no runner samples. Before a machine was added, or while machines were offline or draining.',
      `Jobs waited: ${unit} with queue data in which at least one job waited for a runner. Longest wait: the longest any job had waited at a sync.`,
      'Waiting counts come from queue reads. Queue times come from job records and can go further back.',
    ], { label: 'About the busy share', key: 'runners-summary' }));
}

// "jobs waited in 20% of 5 min intervals · longest wait 11m 58s · no waiting
// samples for 5h 55m", or "no waiting samples" before the first queue sample.
// Durations use fmtDur, and "no … data for" is the one no-data phrasing.
function waitingWords(ws, unit) {
  if (!ws.buckets) return h('span', { 'data-scope': 'waiting-summary' }, 'no waiting samples');
  const pct = ws.waitedPct;
  const pctText = pct > 0 && pct < 1 ? '<1%' : `${Math.round(pct)}%`;
  const sep = () => h('span', { class: 'sep', 'aria-hidden': 'true' }, '·');
  return h('span', { class: 'chart-summary-part', 'data-scope': 'waiting-summary' },
    h('span', null, 'jobs waited in ', h('span', { class: 'mono' }, pctText), ` of sampled ${unit}`),
    isNum(ws.longestS) ? [sep(), h('span', null, 'longest wait ', h('span', { class: 'mono' }, fmtDur(ws.longestS)))] : null,
    ws.noDataS > 0 ? [sep(), h('span', null, 'no waiting samples for ', h('span', { class: 'mono' }, fmtDur(ws.noDataS)))] : null);
}

const REBUILT_HELP = 'Pale with a dashed edge: from before counts were kept, worked out from job records. These hours can read lower than recorded ones: only jobs known to have run on this fleet count, and a machine that was on for part of an hour counts for that part only. Jobs held back by a concurrency limit can count as waiting. How many runners were online is not known.';

function runnersChart(ctx, d, win, fw, ls) {
  const r = d.range;
  const end = Date.parse(d.chart_end || r?.to);
  const words = r ? timeSlot(r.from, r.to) : (WINDOW_WORDS[win] || win).toLowerCase();
  const pts = d.timeseries || [], waits = d.queue_times || [];
  const stepS = d.chart_step_s || r?.step_s || bucketSeconds(pts, win);
  const bucket = durWords(stepS);
  const box = h('div');
  const rs = d.runner_scope;
  let filterNote = null;
  if (rs) {
    const shared = rs.shared_machines;
    filterNote = h('span', { class: 'muted small', 'data-scope': 'chart-runner-scope' }, 'Runners and CPU: ', fw(),
      rs.scoped ? h('span', { title: 'Samples are per machine: past buckets count the machines hosting these runners now, clipped to how many of them each hosts.' },
        ' · by current membership', shared ? ` · ${shared} machine${shared > 1 ? 's' : ''} also host${shared > 1 ? '' : 's'} other runners` : '') : null);
  } else if (fw()) {
    filterNote = h('span', { class: 'muted small', 'data-scope': 'chart-fleet-wide' }, 'Runners and CPU: ', projects.fleetWide(), ' · jobs: filtered');
  }
  let note = null;
  if (r && !r.sample_from) note = 'Raw samples for this range have expired.';
  else if (r && Date.parse(r.sample_from) > Date.parse(r.from)) {
    note = `Earlier samples have expired. Utilization covers ${timeSlot(r.sample_from, r.to)}.`;
  } else if (shortSamples(d, win)) note = 'Raw samples expire after 7 days.';
  const keptNote = note ? h('span', { class: 'samples-kept-line' }, note, ' Older counts are hourly where available.') : null;
  const head = [h('h2', null, `Runners · ${words}`), filterNote,
    kit.infoTip([`Averages over ${bucket} buckets.`, 'Online: runners with a listener up. Busy: runners running a job.', `${outsideTitle(outsideProviders(d))} (dashed): jobs running on them, from GitHub job times.`, rs?.scoped
      ? 'How many idle runners couldn\'t take the waiting jobs is recorded for the whole fleet only, so the chart can\'t say it for the runners in this filter. The Busy runners card says it for now.'
      : 'Falling stripes show idle runners that can\'t take any of the waiting jobs.', 'Jobs waiting (lane below, its own scale): most jobs waiting for a runner at once, from queue samples.', 'Rising stripes mean no data.',
      ...(pts.some(p => p.from_jobs) ? [REBUILT_HELP] : []),
      'Queue time groups jobs by when their wait ended. Median needs 3 jobs, p95 needs 20. View data also shows p99 with 100 jobs. Gaps mean too few jobs.',
      'The queue time scale is logarithmic so seconds and hours stay readable.'], { label: 'About the runners chart', key: 'runners-chart' })];
  if (!pts.length) return panelWith(head, null, keptNote || 'No readings.', true);
  const waitS = Math.max(...waits.map((q, i) => (Date.parse(waits[i + 1]?.t || d.chart_end) - Date.parse(q.t)) / 1000));
  const sum = runnerSummary(pts, stepS, end);
  const ws = waitingSummary(pts, stepS, end);
  const total = d.runners.total || 0;
  const jobBusy = p => rebuilt(p, 'busy_runners'), jobWaiting = p => rebuilt(p, 'waiting_jobs'), jobOldest = p => rebuilt(p, 'waiting_oldest_s');
  const state = p => (!isNum(p.busy_runners) ? (p.from_jobs ? 'From job records' : 'No data') : p.busy_runners > 0 ? 'Busy' : 'Idle');
  const historyStart = Date.parse(d.history_start);
  const withEnds = rows => rows.map((p, i) => ({ ...p, end: rows[i + 1] ? Date.parse(rows[i + 1].t) : end }));
  const jobCount = (p, n) => n || p.end > historyStart ? fmtNum(n) : kit.dash();
  const queueTable = {
    name: 'Queue time',
    // The most recent intervals come first, as in the old daily table.
    rows: withEnds(waits).reverse(),
    cols: [
      { label: 'Interval', cell: q => timeSlot(q.t, q.end) },
      { label: 'Waits', num: true, cell: q => jobCount(q, q.n) },
      { label: 'Median', num: true, cell: q => fmtDur(q.p50_s) },
      { label: 'p95', num: true, cell: q => fmtDur(q.p95_s) },
      { label: 'p99', num: true, cell: q => fmtDur(q.p99_s) },
      { label: 'Fleet jobs started', num: true, cell: q => jobCount(q, q.jobs_started) },
    ],
  };
  const data = dataToggle(withEnds(pts).reverse(), [
    { label: 'Bucket start', cell: p => stamp(p.t, '2-digit', !!new Date(p.t).getSeconds()) },
    { label: 'State', cell: state },
    { label: 'Online (avg)', num: true, cell: p => (isNum(p.online_runners) ? fmtNum(p.online_runners, 1) : kit.dash()) },
    { label: 'Busy (avg)', num: true, cell: p => (isNum(p.busy_runners) ? avgWords(p.busy_runners) : isNum(jobBusy(p)) ? `≈ ${avgWords(jobBusy(p))}` : kit.dash()) },
    { label: `${outsideTitle(outsideProviders(d))}: busy (avg)`, num: true, cell: p => (isNum(p.outside_busy_runners) ? avgWords(p.outside_busy_runners) : kit.dash()) },
    { label: 'Jobs started', num: true, cell: p => jobCount(p, p.jobs_started) },
    { label: 'Jobs waiting (most)', num: true, cell: p => (isNum(p.waiting_jobs) ? String(p.waiting_jobs) : isNum(jobWaiting(p)) ? `≈ ${jobWaiting(p)}` : kit.dash()) },
    { label: 'Longest wait', num: true, cell: p => (isNum(p.waiting_jobs) && p.waiting_jobs > 0 && isNum(p.waiting_oldest_s) ? fmtDur(p.waiting_oldest_s) : isNum(jobOldest(p)) ? `≈ ${fmtDur(jobOldest(p))}` : kit.dash()) },
    // Fleet-wide data only: left out under a runner scope (idle_cant_take is null).
    d.runner_scope?.scoped ? null : { label: 'Idle, can\'t take them', num: true, cell: p => (isNum(p.waiting_jobs) && p.waiting_jobs > 0 && isNum(p.idle_cant_take) ? String(p.idle_cant_take) : kit.dash()) },
    { label: 'CPU', num: true, cell: p => (isNum(p.cpu_pct) ? fmtPct(p.cpu_pct, 0) : kit.dash()) },
  ].filter(Boolean), { name: 'Runners chart', key: 'runners-chart', before: queueTable });
  data.box.classList.add('runner-data');
  data.button.classList.add('runner-data-toggle');
  const tip = p => {
    const jobs = p.jobs_started ? `${p.jobs_started} job${p.jobs_started > 1 ? 's' : ''} started` : null;
    const outside = p.outside_busy_runners > 0 ? `${lowerFirst(outsideTitle(outsideProviders(d)))}: ${avgWords(p.outside_busy_runners)}` : null;
    let waited = null;
    if (isNum(jobWaiting(p))) waited = `about ${jobWaiting(p)} waiting${isNum(jobOldest(p)) ? `, up to ${fmtDur(jobOldest(p))}` : ''}${isNum(jobBusy(p)) ? '' : ', from job records'}`;
    else if (!isNum(p.waiting_jobs)) waited = 'no waiting samples';
    else if (p.waiting_jobs === 0) waited = '0 waiting';
    else if (p.waiting_jobs > 0) {
      waited = `${p.waiting_jobs} waiting${isNum(p.waiting_oldest_s) ? `, up to ${fmtDur(p.waiting_oldest_s)}` : ''}`;
      if (p.idle_cant_take > 0) waited += ` · ${p.idle_cant_take} idle couldn't take them`;
    }
    const sub = [waited, jobs, outside].filter(Boolean).join(' · ') || null;
    if (isNum(jobBusy(p))) return [`Busy about ${avgWords(jobBusy(p))} · from job records, online not recorded`, sub];
    if (!isNum(p.busy_runners)) return ['No runner data', sub];
    const online = `of ${fmtNum(p.online_runners, 1)} online`;
    return [p.busy_runners > 0 ? `Busy ${avgWords(p.busy_runners)} ${online}` : `Idle · 0 ${online}`, sub];
  };
  // Drawn once the panel is on the page, so the chart takes its real width.
  const live = !r && !ls.stale && !ls.staleWaits;
  const draw = () => chartSlot(box, b => b.appendChild(runnerStates(b, pts, {
    height: 218,
    waiting: true, queueTimes: waits, live,
    // Under a project filter the can't-take band (fleet-wide data) is drawn
    // only where the filtered lane shows waits.
    filtered: !!(d.repos && d.repos.length),
    // "N waiting now": the Waiting card's live number, not the bucket peak.
    waitingNow: live ? ls.waiting : null,
    stepMs: stepS * 1000, endMs: end,
    onSelect: range => zoomTo(ctx, r, range),
    max: Math.max(total, sum.maxOnline, ...pts.map(p => Math.ceil(Math.max(p.outside_busy_runners || 0, jobBusy(p) || 0)))),
    yLabel: 'Runners',
    label: `Busy and online fleet runners, busy runners without an agent, waiting jobs, and median and p95 queue times, ${words}, ${bucket} buckets. Rising stripes mean no data${pts.some(p => p.from_jobs) ? '. Pale areas with a dashed edge are worked out from job records' : ''}${rs?.scoped ? '' : ". Falling stripes show idle runners that can't take waiting jobs"}`,
    tip,
  })));
  // Under a runner scope idle_cant_take is null (fleet-wide data only).
  const cant = d.runner_scope?.scoped ? [] : [['cant', 'Idle, can\'t take waiting jobs']];
  const legendRow = legend([['online', 'Online'], ['busy', 'Busy'], ['idle', 'Idle'], ...cant, ['outside', outsideLabel(outsideProviders(d))], ['waiting', 'Jobs waiting'], ...(pts.some(p => p.from_jobs) ? [['rebuilt', 'From job records']] : []), ['nodata', 'No data']]);
  const panel = panelWith(head, [legendRow, data.button, r ? h('span', { class: 'chart-back' }, zoomBack(ctx, r)) : null], [
    runnerChartHasData(pts) ? runnersSummary(sum, total, stepS, ws) : null, box,
    h('div', { class: 'chart-footer' },
      pts.length > 1 || waits.length > 1 ? h('span', null, 'Drag to zoom · Shift + ←/→ then Enter') : null,
      h('span', null, `${stepS === 10 ? 'Finest detail · ' : ''}${bucket} buckets`, waitS > 0 && waitS !== stepS ? ` · Queue time ${durWords(waitS)}` : null),
      keptNote, historyNote(d, win),
      h('div', { class: 'chart-zone', 'data-scope': 'chart-zone' }, zoneCaption(pts[0].t, end))), data.box]);
  panel.draw = draw;
  return panel;
}

// "Job history starts 21 Nov": the window reaches back before the oldest
// job record, so it holds fewer days of jobs than its name (SPEC.md §7).
function historyNote(d, win) {
  if (!d.history_start || (!d.range && !WINDOW_MS[win])) return null;
  const start = Date.parse(d.history_start);
  const from = d.range ? Date.parse(d.range.from) : Date.parse(d.chart_end) - WINDOW_MS[win];
  if (!isNum(start) || start <= from) return null;
  const date = new Date(start).toLocaleDateString('en-GB', { day: 'numeric', month: 'short' });
  return h('span', { 'data-scope': 'history-note' }, `Job history starts ${date}.`);
}

// A panel whose header holds nodes (title + InfoTip) rather than a string.
function panelWith(headKids, right, body, flush = false) {
  const t = [].concat(headKids).find(n => n && n.tagName === 'H2');
  return h('section', { class: 'panel', 'data-scope': t ? `panel:${t.textContent}` : null },
    h('div', { class: 'panel-head' }, headKids, h('span', { class: 'spacer' }), right),
    h('div', { class: ['panel-body', flush ? 'flush' : null] }, body));
}

// The two job tables answer different questions, so they have different
// columns: live work (state, wait so far, time running) and finished work
// (result, queue time, duration, when it finished).
// A time so far, in seconds: muted "elapsed" styling, no trailing ellipsis.
function elapsedCell(s, title, at) {
  return isNum(s) ? h('span', { class: 'elapsed', title }, fmtDur(s), at ? h('span', { class: 'small' }, ` at ${at}`) : null) : null;
}

// A row the last read did not bring says in the cell when it was read: a touch
// screen shows no tooltip. Outdated as a whole (ls.stale), the panel says it.
function waitedCell(j, ls) {
  const sec = t => Math.floor(Date.parse(t) / 1000); // reads are stored in seconds
  const earlier = !ls.stale && j.confirmed_at && ls.readAt && sec(j.confirmed_at) < sec(ls.readAt);
  return elapsedCell(ui.waitedSoFar(j), ui.waitedTitle(j), earlier ? clockOrStamp(j.confirmed_at) : null);
}

function liveTable(jobs, ls) {
  return ui.table([
    { label: 'State', cell: j => jobPill(j) },
    { label: 'Job', cell: j => ui.jobNameCell(j) },
    { label: 'Repo', cell: j => h('span', { class: 'mono' }, j.repo), cls: 'trunc' },
    { label: 'Workflow', cell: j => j.workflow, cls: 'trunc' },
    { label: 'Ran on', cell: j => ui.ranOnCell(j) },
    { label: 'Waited', num: true, title: ui.QUEUE_HELP, cell: j => (j.status === 'in_progress' ? ui.queueCell(j) : j.unconfirmed ? unconfirmedCell(j) : waitedCell(j, ls)) },
    { label: 'Running for', num: true, cell: j => (j.status !== 'in_progress' ? null : j.unconfirmed || j.probably_finished_at ? unconfirmedCell(j) : elapsedCell(elapsed(j.started_at), 'Running so far')) },
  ], jobs, { rowKey: j => `job:${j.id}`, rowHref: ui.jobHref });
}

function recentTable(jobs) {
  return ui.table([
    { label: 'Result', cell: j => jobPill(j) },
    { label: 'Job', cell: j => ui.jobNameCell(j) },
    { label: 'Repo', cell: j => h('span', { class: 'mono' }, j.repo), cls: 'trunc' },
    { label: 'Workflow', cell: j => j.workflow, cls: 'trunc' },
    { label: 'Ran on', cell: j => ui.ranOnCell(j) },
    { label: 'Queue', num: true, title: ui.QUEUE_HELP, cell: j => ui.queueCell(j) },
    { label: 'Duration', num: true, cell: j => ui.durCell(j) },
    { label: 'Finished', num: true, cell: j => ago(j.completed_at) },
  ], jobs, { rowKey: j => `job:${j.id}`, rowHref: ui.jobHref });
}

const SCOPE_STATUS = { partial: 'incomplete', stale: 'stale' };
const scopeNames = rs => [...(rs.groups || []).map(g => g.name || g.key), ...(rs.labels || [])];
// "self-hosted-ci", "ci · linux", or "3 filters".
const scopeWords = rs => { const names = scopeNames(rs); return names.length > 2 ? `${names.length} filters` : names.join(' · '); };
// A scoped Overview with no runner in scope: its own empty state, never the
// empty fleet's "Add machine".
const noRunnersInScope = d => !!d.runner_scope?.scoped && d.runners.total === 0;

// The scope of the runner numbers under a runner filter: "in self-hosted-ci",
// or "fleet-wide" when a selected group's membership is unknown.
export function runnerScopeTag(rs) {
  if (!rs) return null;
  if (!rs.scoped) {
    const why = rs.groups_status === 'partial' ? 'incomplete' : 'unavailable';
    return h('span', { class: 'fleet-wide', 'data-scope': 'runner-scope', title: `Runner group inventory is ${why} for the selected groups, so these numbers are the whole fleet, not those groups.` },
      `fleet-wide · groups ${why}`);
  }
  const names = scopeNames(rs);
  const words = scopeWords(rs);
  const status = SCOPE_STATUS[rs.groups_status];
  return h('span', { class: 'fleet-wide', 'data-scope': 'runner-scope',
    title: `Only runners in ${names.join(', ')} and the machines hosting them.${status ? ` Group membership is ${status}: the last verified membership is used.` : ''}` },
  `in ${words}${status ? ` · ${status}` : ''}`);
}

export function view(ctx, data) {
  const { ov: d, machines, details, sel, labelSel } = data;
  // Machine numbers can't be split by project: labelled while a filter is
  // on. A runner filter scopes them: the tag names the scope instead.
  const fw = () => runnerScopeTag(d.runner_scope) || (sel && sel.repos.length ? projects.fleetWide() : null);
  const main = ctx.main;
  const win = d.window || ui.windowOf(ctx, '24h', ui.SAMPLE_WINDOWS);
  const ls = liveState(d);
  const recent = d.recent || [];
  // The picker is the first header action on every page (SPEC §7.1).
  main.appendChild(ui.pageHead(ctx, 'Overview', projects.picker(ctx, sel), labels.picker(ctx, labelSel), labels.groupPicker(ctx, labelSel), syncStatus(ctx, d.github)));
  const filters = labels.chips(ctx, projects.chip(ctx, sel), labelSel);
  if (filters) main.appendChild(filters);
  // The runner group inventory notice is a Warnings row here.
  const labelStatus = labels.status(ctx, labelSel, { groupNotice: false });
  if (labelStatus) main.appendChild(labelStatus);
  const matching = labels.summary(labelSel, d.waiting, d.runner_scope?.scoped
    ? 'The machine, runner and utilization figures and the runners chart cover these runners, and waiting jobs are matched with these only; job figures keep their project or fleet scope.' : undefined);
  if (matching) main.appendChild(matching);

  // First run: nothing to show yet, so one line and the next step.
  // GitHub first: without it no job ever shows.
  // Jobs outside the fleet are work to show even before the first machine.
  // Get started (SPEC.md §3.5): until all four steps are done or dismissed.
  const setup = setupChecklist(d.setup, { onDismiss: () => ctx.reload({ quiet: true, force: true }) });
  if (setup) main.appendChild(setup);

  if (!d.range && !d.history_start && !d.machine_timing && d.machines.total === 0 && !d.runner_scope?.scoped && !ls.total && !recent.length && !outsideProviders(d).length) {
    // No Warnings section on this page: the inventory notice stays a line.
    const notice = labels.groupNoticeItem(labelSel);
    if (notice) main.appendChild(h('div', { class: 'statusline', role: 'status' }, notice.what));
    main.appendChild(h('section', { class: 'panel' }, d.github.configured || d.github.token_source
      ? kit.emptyState({ text: 'No machines yet.', action: { label: 'Add machine', href: ADD_MACHINE_HREF, icon: 'plus', primary: true } })
      : kit.emptyState({ text: 'GitHub is not connected.', action: { label: 'Connect GitHub', href: CONNECT_HREF, icon: 'plug', primary: true } })));
    return;
  }

  if (d.github.confirm_pending) main.appendChild(githubConfirmBanner());
  else if (!d.github.configured) main.appendChild(d.github.token_source ? tokenBanner(d.github.token_source) : githubBanner());
  const paused = pauseBanner(d.github);
  if (paused) main.appendChild(paused);
  if (noRunnersInScope(d)) {
    main.appendChild(h('div', { class: 'statusline', 'data-scope': 'no-runners-in-scope' }, icon('offline'),
      h('span', null, `No runners in ${scopeWords(d.runner_scope)}`)));
  } else if (d.machines.total === 0) {
    main.appendChild(h('div', { class: 'statusline', 'data-scope': 'no-machines' }, icon('offline'), h('span', null, 'No machines yet'),
      h('span', { class: 'spacer' }), kit.action({ label: 'Add machine', href: ADD_MACHINE_HREF, icon: 'plus', small: true })));
  }

  // Exposed repos first: fork code may already reach these machines. They
  // can't be dismissed (the section still collapses).
  const exposed = exposureItems(d.exposed, { onDone: () => ctx.reload({ quiet: true, force: true }) }).map(it => ({ ...it, sticky: true }));
  const groupNotice = labels.groupNoticeItem(labelSel), overLimit = costWarning(data.costs);
  const items = [...exposed, ...attentionItems(d, machines, details, ls), ...(overLimit ? [overLimit] : []), ...(groupNotice ? [groupNotice] : [])];
  const warn = warnings.section(items, { repaint: () => ctx.repaint() });
  if (warn) main.appendChild(warn);
  const draining = drainingRows(d, machines);
  if (draining) main.appendChild(draining);

  main.appendChild(liveRow(d, ls, fw, { machines, costs: data.costs,
    // The counts are of the runner filter's machines, by the matching inventory.
    inScope: m => !d.runner_scope?.scoped || (labelSel?.byMachine?.[m.id]?.total || 0) > 0 }));
  main.appendChild(windowRow(ctx, d, win, fw, sel && sel.repos.length ? projects.label(sel.repos) : ''));
  if (d.machine_timing) main.appendChild(timingPanel(d.machine_timing, WINDOW_WORDS[win] || win));
  const chart = main.appendChild(runnersChart(ctx, d, win, fw, ls));
  if (chart.draw) chart.draw();
  const byProvider = providersPanel(d, win);
  if (byProvider) main.appendChild(byProvider);

  // Live work is the primary table; it ignores the window.
  // The counts are of every open job; only the table stops at the newest 200.
  const cut = ls.rows.length > 0 && ls.total > ls.rows.length;
  const note = e => (e ? ` · ${lastRead(e)}` : '');
  const old = ls.stale || ls.staleWaits;
  const liveHead = [h('h2', null, 'Live jobs'),
    old ? staleMark(old) : null,
    ls.total && (!ls.stale || ls.stale.asOf) ? h('span', { class: 'muted small' }, `${ls.behind && ls.behind !== 'maybe' ? 'GitHub showed ' : ''}${fmtNum(ls.running)} running${note(ls.runningEarlier)} · ${fmtNum(ls.waiting)} waiting${note(ls.waitingEarlier)}${ls.finished ? ` · ${fmtNum(ls.finished)} probably finished` : ''}${ls.unconfirmed ? ` · ${fmtNum(ls.unconfirmed)} not confirmed${pauseWhy(d.github) ? ' (GitHub sync paused)' : ''}` : ''}`) : null,
    cut ? h('span', { class: 'muted small', 'data-scope': 'live-cut' }, `Showing the first ${ls.rows.length} of ${ls.total}`) : null];
  main.appendChild(panelWith(liveHead, cut ? kit.action({ label: 'View in Jobs', href: OPEN_JOBS_HREF, icon: 'arrow-right', small: true }) : null,
    ls.rows.length ? liveTable(ls.rows, ls) : kit.emptyState({ text: noLiveJobs(d, ls), action: { label: 'View jobs', href: '#/jobs', small: true }, inline: true }),
    true));

  // The Jobs page goes back 30 days.
  const jl = jobsLink(win);
  const allJobs = kit.action({ label: jl.note ? 'View jobs, last 30 days' : 'View all jobs', href: `#/jobs?window=${encodeURIComponent(jl.win)}`, icon: 'arrow-right', small: true });
  let recentBody;
  if (recent.length) recentBody = recentTable(recent);
  else if (!d.github.configured && !d.github.token_source) recentBody = kit.emptyState({ text: 'No jobs yet.', action: { label: 'Connect GitHub', href: CONNECT_HREF, small: true }, inline: true });
  else if (!d.github.watched_repos) recentBody = kit.emptyState({ text: 'No watched repos.', action: { label: 'Add repo', href: WATCH_HREF, small: true }, inline: true });
  else if (d.range) recentBody = kit.emptyState({ text: 'No completed jobs in this range.', inline: true });
  else recentBody = kit.emptyState({ text: 'No completed jobs yet.', action: { label: 'View jobs', href: '#/jobs', small: true }, inline: true });
  main.appendChild(panelWith([h('h2', null, d.range ? 'Recent completed jobs · selected range' : 'Recent completed jobs')], recent.length ? allJobs : null, recentBody, true));
  // The wide table of runners by label set: detail behind the cards above.
  // A fixed view labels the last known queue count next to Jobs in range.
  const capability = capabilityPanel(d, win, ls.stale || (d.range && ls.staleWaits));
  if (capability) main.appendChild(capability);
  // A detail of a setting, so last, whatever is above it.
  const dryRun = dryRunLine(d.burst, ls.stale, !!(d.runner_scope || (sel && sel.repos.length)));
  if (dryRun) main.appendChild(dryRun);
}
