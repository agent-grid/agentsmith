// Overview: is the fleet healthy, how busy is it, are jobs waiting.
// Layout: the Warnings section (only when something is wrong or was
// dismissed; collapsible, each row dismissible), a "Live now" tile
// row, a tile row for the picked window, the daily queue time (windows of
// 14 days and more), the runners chart, the live jobs table and recent
// completed jobs. Definitions sit behind InfoTips.
//
// Windows past 7 days (SPEC.md §7): job numbers cover the whole window;
// utilization, coverage and the runners chart cover the last 7 days (machine
// samples are kept 7 days) and say so; a window that starts before job
// history says where history starts.
import { dryRunLine } from '../burst.js';
import { h, fmtPct, fmtDur, fmtNum, isNum, ago, fmtAgo, elapsed } from '../dom.js';
import { api } from '../api.js';
import { runnerStates, runnerSummary, waitingSummary, runnerChartHasData, legend, chartSlot, dataToggle } from '../charts.js';
import { pill, icon, jobPill, unconfirmedCell, stoppedOnPurpose, STOPPED_RULE } from '../status.js';
import * as ui from '../ui.js';
import * as projects from '../projects.js';
import * as labels from '../runnerlabels.js';
import * as kit from '../kit/index.js';
import { osIcon } from '../icons/platform.js';
import * as dr from '../drain.js';
import { CONNECT_HREF, ADD_MACHINE_HREF, WATCH_HREF } from '../ghstate.js';
import { providerName, topProviderName, outsideLabel, outsideTitle, OWN_NO_AGENT, OWN_NO_AGENT_HELP, OWN_NO_AGENT_LIMITS, OTHER_HELP } from '../providers.js';
import { setupChecklist, exposureItems } from '../fleetflow.js';
import { groupWords, reservedWords, RESERVED_RULE, TAKE_RULE, LABELS_RULE, fleetGroups, outOfReach, askWords, whyLines, waitKind,
  tileWords, tileIdleWords, causeText, queueRowsPlan, plainWhy, reservedMatchWords, WAIT_WARN_S,
  runnersSentence, runnersTone, unlabelledGroups, longWait, capabilityState, capabilityNotes, possibleCells, matchingCells } from '../waiting.js';
import { alertWords, alertKind } from '../pressure.js';
import { consentLines } from '../consent.js';
import { lucide } from '../icons/lucide.js';
import * as warnings from '../warnings.js';
import { CREDENTIAL_WORD, tokenBanner, tokenWarning } from '../tokensource.js';
import { pauseBanner, pausedUntil, pauseWhy, slowedWords, slowedWhy } from '../syncpause.js';
import { staleSync, asOf, asOfClock, waitsTo, staleLine, staleMark, sinceThen, staleRunnersSentence, staleCapability, LIVE_NOTE } from '../stale.js';
import { pctl, PCTL_ABOUT } from '../pctl.js';
import { clock, lastRead, stamp, zoneCaption } from '../clock.js';
import { trendSummary, trendChart, trendData, daysBeforeHistory, TREND_SERIES } from '../queuetrend.js';

// The Overview's windows; the server says which it offers now (90d once job
// history reaches back 60 days, Overview.windows).
const OVERVIEW_WINDOWS = ['1h', '24h', '7d', '14d', '30d', '90d'];
const WINDOW_DAYS = { '7d': 7, '14d': 14, '30d': 30, '90d': 90 };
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
// Utilization above this is where jobs start to queue (SPEC §6).
const UTIL_THRESHOLD = 70;
// "1 in 20 waited longer than X" (the 95th percentile) needs this many jobs
// with a queue time (jobs.queue_jobs, not count: some never ran).
const TAIL_MIN_JOBS = 20;
// Telemetry coverage below this gets a "low" flag.
const LOW_COVERAGE = 80;

const WINDOW_WORDS = { '1h': 'Last hour', '24h': 'Last 24h', '7d': 'Last 7 days', '14d': 'Last 14 days', '30d': 'Last 30 days', '90d': 'Last 90 days' };

// Machine details are only fetched for online machines with runners down,
// to name failing runners; a healthy fleet costs no extra requests.
const MAX_DETAIL_FETCHES = 8;

export async function load(ctx) {
  const sel = await projects.selection(ctx);
  const labelSel = labels.selection(ctx, sel.repos);
  const [ov, machines] = await Promise.all([
    api.overview(ui.windowOf(ctx, '24h', OVERVIEW_WINDOWS), sel.repos, labelSel.selected, labelSel.groups),
    api.machines().then(r => r.items || [], () => null),
  ]);
  // A machine with a drain has its own Draining row: its stopped runners
  // are expected, not a problem to name here.
  const suspects = (machines || []).filter(m => !m.drain && m.status !== 'offline' && m.runners.offline > 0).slice(0, MAX_DETAIL_FETCHES);
  const details = await Promise.all(suspects.map(m => api.machine(m.id, '1h').catch(() => null)));
  return { ov, machines, details: details.filter(Boolean), sel, labelSel };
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
function liveState(d) {
  const { total, waiting, queued, oldest_created_at: created, running, running_fleet: onFleet, running_own_no_agent: onOwn = 0, unconfirmed, probably_finished: finished = 0,
    waiting_earlier_read: waitingEarlier, running_earlier_read: runningEarlier } = d.live;
  // The Jobs status filter takes one value; link only when it covers all of them.
  const allQueued = waiting > 0 && queued === waiting;
  // Waits are measured to at: now, or the last sync while that is all that is
  // known.
  const stale = staleSync(d.github), at = waitsTo(stale);
  const oldest = created ? Math.max(0, (at - Date.parse(created)) / 1000) : 0;
  return { rows: d.running || [], stale, at, total, waiting, running, onFleet, onOwn, oldest, allQueued, unconfirmed, finished, waitingEarlier, runningEarlier };
}

// None is left running because all n have probably finished: they were running
// at the last sync, or GitHub still shows them so while the sync is current.
function allFinishedSentence(n, stale) {
  const all = n === 1 ? 'it has probably finished' : 'all have probably finished';
  return stale ? `${n} ${n === 1 ? 'was' : 'were'} running then; ${all} since.` : `GitHub still shows ${n} running; ${all}.`;
}

// Where the running jobs run, when not all of them are on the fleet.
// "Elsewhere" is only a runner that isn't known to be the operator's.
function runningSentence({ running, onFleet, onOwn }) {
  const rest = running - onFleet - onOwn;
  if (!onOwn) return `${onFleet} on your own runners, ${rest} elsewhere.`;
  if (onOwn === running) return running === 1 ? 'It runs on your runner without an agent.' : 'All on your runners without an agent.';
  return [onFleet ? `${onFleet} on machines with an agent` : null, `${onOwn} on your runners without ${onFleet ? 'one' : 'an agent'}`,
    rest ? `${rest} elsewhere` : null].filter(Boolean).join(', ') + '.';
}

// Everything wrong right now, worst first. Each row: a status shape, the
// target, a muted meta value and one action. Empty for a healthy fleet.
function attentionItems(d, machines, details, ls) {
  const items = [];
  for (const m of machines || []) {
    if (m.status !== 'offline') continue;
    // Listed under Draining instead (SPEC §7).
    if (m.drain) continue;
    // A refused machine is offline by the one "current" rule; the agent
    // line below counts it, so it is not listed twice.
    if (m.agent && m.agent.rejected) continue;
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
  return items;
}

// GitHub sync status for the page header: one compact item, counters in the
// InfoTip. Null when GitHub is not connected (the banner covers that).
function syncStatus(g) {
  if (!g.configured) return null;
  const slowed = slowedWords(g);
  const facts = kit.tipFacts([
    ['Last sync', g.last_success_at ? ago(g.last_success_at) : kit.dash()],
    CREDENTIAL_WORD[g.source] ? ['Signs in with', CREDENTIAL_WORD[g.source]] : null,
    ['Watched repos', String(g.watched_repos)],
    ['API requests left', isNum(g.rate_remaining) ? fmtNum(g.rate_remaining) : kit.dash()],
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
  return h('span', { class: 'sync' }, state, slowed ? h('span', { class: 'sync-slowed', 'data-scope': 'sync-slowed' }, icon('warn'), slowed) : null, kit.infoTip([facts], { label: 'GitHub sync details', key: 'github-sync' }));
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

// Draining (SPEC §7): one row per machine with a drain, its one-line state,
// "last known HH:MM PT" as its own label when stale; the line never repeats it.
function drainingRows(d, machines) {
  const list = d.draining || [];
  if (!list.length) return null;
  // Machines only adds the OS glyph; state, words and shape come from
  // Overview's own summary.
  const byId = new Map((machines || []).map(m => [m.id, m]));
  return h('section', { class: 'attention draining', 'aria-label': 'Draining', 'data-scope': 'draining' },
    h('h2', { class: 'draining-head' }, `Draining · ${list.length}`),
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

function liveRow(d, ls, fw = () => null) {
  // Under a runner scope waiting is about the same runners as the tile.
  const m = d.machines, r = d.runners, w = d.waiting;
  const offlineChip = (n, what) => (n > 0 ? pill('offline', `${n} ${what} offline`) : null);
  const stoppedChip = n => (n > 0 ? pill('neutral', `${n} ${n > 1 ? 'runners' : 'runner'} stopped on purpose`, STOPPED_RULE) : null);
  const drainingChip = n => (n > 0 ? pill('running', `${n} draining`) : null);
  const idle = Math.max(0, r.online - r.busy);
  const oldestKind = waitKind(ls.oldest);
  // No current sync: last known counts, marked; without any sync, no number.
  const st = ls.stale, unknown = !!st && !st.asOf;
  let machinesSay = null;
  if (m.offline > 0) machinesSay = { text: `${m.offline} ${m.offline === 1 ? 'machine is' : 'machines are'} offline.`, tone: 'warn' };
  else if (m.total > 0 && !m.draining) machinesSay = { text: m.total === 1 ? 'Your machine is up.' : 'All machines are up.', tone: 'ok' };
  // One plain sentence per tile: what the number means, and whether it is
  // fine. Names, labels and breakdowns sit behind each tile's Details.
  let runnersSay;
  if (!r.total) runnersSay = null;
  else if (r.stopped === r.total) runnersSay = { text: r.total === 1 ? 'The runner is stopped on purpose.' : 'All runners are stopped on purpose.' };
  else if (!r.online) runnersSay = { text: `No runner${d.runner_scope?.scoped ? ' in this filter' : ''} is online.`, tone: 'warn' };
  // Idle runners are "idle" and fine only while no job waits; else whether
  // one of them can take the waiting jobs, with the wait's severity.
  else if (st) runnersSay = { ...staleRunnersSentence(st, w, { idle, waiting: ls.waiting }), tone: runnersTone(w, ls.at) };
  else runnersSay = runnersSentence(w, { idle, busy: r.busy, waiting: ls.waiting > 0, count: ls.waiting });
  let runningSay = null;
  if (unknown) runningSay = null;
  else if (!ls.running && ls.finished) runningSay = allFinishedSentence(ls.finished, st);
  else if (!ls.running && st) runningSay = 'Nothing was running then.';
  else if (!ls.running) runningSay = 'Nothing is running.';
  else if (ls.onFleet === ls.running) runningSay = ls.running === 1 ? 'It runs on your own runners.' : 'All on your own runners.';
  else runningSay = runningSentence(ls);
  const earlier = (e, what) => (e ? h('span', { class: 'muted small', 'data-scope': `${what}-earlier`, title: EARLIER_RULE }, lastRead(e)) : null);
  let waitingSay;
  if (unknown) waitingSay = null;
  else if (!ls.waiting) waitingSay = st ? 'No job was waiting then.' : { text: 'No job is waiting.', tone: 'ok' };
  else {
    waitingSay = { text: [`The oldest ${st ? 'had' : 'has'} waited `, h('span', { class: 'mono' }, fmtDur(ls.oldest)), st ? ` ${asOfClock(st)}` : '', longWait(ls.oldest)],
      tone: oldestKind === 'queued' ? null : oldestKind };
  }
  return kit.statRow({
    title: 'Live now',
    // Said once for the row, not on every tile, and naming the two tiles
    // it is about: Waiting and Running keep the project filter.
    note: fw() ? h('span', { class: 'row-note', 'data-scope': 'live-scope' }, 'Machines and runners: ', fw()) : null,
    tiles: [
      kit.statTile({
        label: 'Machines online', value: m.online, of: `of ${m.total}`, href: '#/machines',
        say: machinesSay,
        sub: [offlineChip(m.offline, m.offline > 1 ? 'machines' : 'machine'), drainingChip(m.draining)],
        info: ['Online: a heartbeat in the last 30 s.', 'Draining machines are counted only as draining.'],
      }),
      kit.statTile({
        label: 'Busy runners', value: r.busy, of: `of ${r.online} online`,
        // The count and the cause lead; what the jobs ask for and the oldest
        // one's wait follow, quieter.
        say: runnersSay,
        sub: [runnersSay && runnersSay.more ? h('span', { class: 'stat-sub-line', 'data-scope': 'runners-more' }, runnersSay.more) : null,
          offlineChip(r.offline, r.offline > 1 ? 'runners' : 'runner'), stoppedChip(r.stopped), drainingChip(r.draining)],
        more: [r.reserved > 0 ? h('span', { class: 'stat-note', 'data-scope': 'runners-reserved' }, reservedWords(r.reserved, w && w.reserved_labels)) : null,
          st && (tileWords(w) || tileIdleWords(w)) ? h('span', { class: 'stat-note' }, staleLine(st)) : null,
          tileWords(w) ? h('span', { class: 'stat-note', 'data-scope': 'runners-free' }, tileWords(w)) : null,
          tileIdleWords(w) ? h('span', { class: 'stat-note', 'data-scope': 'runners-idle-why' }, tileIdleWords(w)) : null],
        meter: kit.gauge({ value: r.online ? (r.busy / r.online) * 100 : null, label: 'Busy runners, share of online' }),
        info: ['Runners running a job now, out of runners whose listener is up.',
          RESERVED_RULE,
          `While jobs wait: how many idle runners can take one. ${TAKE_RULE}`],
      }),
      kit.statTile({
        label: 'Waiting for a runner', value: unknown ? null : ls.waiting,
        href: ls.allQueued ? QUEUE_HREF : null,
        stale: st ? staleMark(st) : null,
        say: waitingSay,
        sub: earlier(ls.waitingEarlier, 'waiting'),
        info: ['Jobs created in the last 72 h that no runner has started yet.',
          'A job waits until a runner whose labels include all of its labels is idle; other idle runners can\'t take it.'],
      }),
      kit.statTile({
        label: 'Running', value: unknown ? null : ls.running,
        stale: st ? staleMark(st) : null,
        say: runningSay && ls.running && ls.finished ? `${runningSay} ${ls.finished} more probably finished.` : runningSay,
        sub: earlier(ls.runningEarlier, 'running'),
        info: 'Jobs in progress on any runner: the fleet or any provider outside it.',
      }),
    ],
  });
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
  const at = waitsTo(st);
  // A second line under a cell's number.
  const under = t => (t ? h('span', { class: 'muted small cap-under' }, ` ${t}`) : null);
  // Runners that only might (group access not verified, labels not known), in words.
  const might = (c, part) => under((possibleCells(c) || {})[part]);
  const cols = [
    { label: 'Jobs ask for', cell: labelChips },
    { label: 'State', cell: c => pill(...(st ? staleCapability(c, capabilityState(c, d.waiting, at)) : capabilityState(c, d.waiting, at))) },
    // Matching runners of every repo that asks; while jobs wait, how many of
    // them serve those jobs' repos, when that is fewer.
    { label: 'Matching', full: 'Matching runners', num: true, cell: c => {
      const n = matchingCells(c);
      return [String(n.match), under(n.noAgent.match),
        c.waiting > 0 && n.waiting < n.match ? under(`(${n.waiting} for the waiting ${c.waiting === 1 ? 'job' : 'jobs'})`) : null,
        might(c, 'match'), under(n.unread)];
    } },
    { label: 'Busy', num: true, cell: c => [String(matchingCells(c).busy), under(matchingCells(c).noAgent.busy), might(c, 'busy')] },
    { label: 'Idle', num: true, cell: c => [String(matchingCells(c).idle), under(matchingCells(c).noAgent.idle), might(c, 'idle')] },
    { label: st ? 'Waiting, last known' : 'Waiting', full: 'Jobs waiting', num: true, cell: c => String(c.waiting) },
    { label: st ? 'Oldest wait, last known' : 'Oldest wait', num: true, cell: c => {
      if (!c.waiting || !c.oldest_created_at) return kit.dash();
      const wait = fmtDur(Math.max(0, (at - Date.parse(c.oldest_created_at)) / 1000));
      return st ? h('span', { title: `Had waited ${wait} ${asOfClock(st)}` }, wait) : wait;
    } },
    { label: `Jobs, ${win}`, full: `Jobs, ${words}`, num: true, cell: c => fmtNum(c.jobs) },
  ];
  const head = [h('h2', null, 'Runners by what jobs ask for'), runnerScopeTag(d.runner_scope), kit.infoTip([
    d.waiting?.scoped ? 'Only the runners the filter selects are counted here; the jobs are every waiting job, whichever runners can take it.' : null,
    `One row per set of labels that jobs ask for: the jobs waiting now and the jobs that ran on your runners in the ${words}.`,
    `${TAKE_RULE} A runner can be counted in more than one row.`,
    'Matching runners serve any repo that asks for the labels. While jobs wait, the state is about the runners that serve those jobs\' repos.',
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
    table,
    notes.map(t => h('div', { class: 'muted small cap-note', 'data-scope': 'capability-note' }, t)),
  ], true);
  panel.classList.add('capability-panel');
  return panel;
}

// Overview.providers, falling back to hosted/other minutes from an older
// server (no job counts then).
function outsideProviders(d) {
  if (Array.isArray(d.providers)) return d.providers;
  return [['github', d.hosted_minutes], ['other', d.other_minutes]]
    .filter(([, m]) => m > 0).map(([provider, minutes]) => ({ provider, name: providerName(provider), minutes, jobs: null }));
}

// minutesSplit is the window's runner minutes (SPEC §3.1.1), as whole
// seconds. Job durations are whole seconds, so minutes × 60 rounds back to
// them exactly; from there everything is integer math, the same rule as
// fleet_summary's runner_minutes (mcp_tools.go runnerMins):
//   - shown minutes round half up: (s + 30) / 60, so 30 s is 1 min, and
//     "<1 min" only under 30 s. The line's figure is the exact total; each provider's (hover, table) its own, so the rounded parts
//     may not add up exactly (the info tip says so);
//   - ownS, the operator's runners without an agent, counts as theirs: the
//     majority warning is (outside − own) × 2 > total, never a float share;
//   - shares and the bar's widths are exact; a share above 0 that rounds to
//     0 reads "<1%".
const secs = m => Math.round((m || 0) * 60);
const minText = s => (s > 0 && s < 30 ? '<1' : fmtNum(Math.floor((s + 30) / 60), 0));
const shareText = (s, totalS) => {
  if (!(totalS > 0)) return null;
  const p = (s / totalS) * 100;
  return s > 0 && p < 0.5 ? '<1%' : fmtPct(p, 0);
};
function minutesSplit(d) {
  const providers = outsideProviders(d).map(p => ({ ...p, secs: secs(p.minutes) }));
  const rm = d.runner_minutes || {};
  const fleetS = secs(isNum(rm.fleet) ? rm.fleet : d.jobs && d.jobs.minutes);
  const outsideS = providers.reduce((a, p) => a + p.secs, 0);
  const ownS = providers.reduce((a, p) => a + (p.provider === OWN_NO_AGENT ? p.secs : 0), 0);
  const othersS = outsideS - ownS;
  const totalS = fleetS + outsideS;
  return { fleetS, providers, ownS, othersS, totalS, mostlyOthers: othersS * 2 > totalS };
}

// barSegments: the fleet, each provider with 30 s or more, and every
// provider under 30 s merged into one sliver, so many tiny providers don't
// each take the bar's minimum width.
function barSegments(fleetS, providers) {
  const segs = [{ label: 'Fleet', value: fleetS, tone: 'busy' }];
  const tiny = providers.filter(p => p.secs > 0 && p.secs < 30);
  providers.filter(p => p.secs >= 30).forEach((p, i) => segs.push({ label: p.name || providerName(p.provider), value: p.secs, tone: i % 2 ? 'weak' : 'mid' }));
  if (tiny.length === 1) segs.push({ label: tiny[0].name || providerName(tiny[0].provider), value: tiny[0].secs, tone: 'weak' });
  if (tiny.length > 1) {
    segs.push({ label: `${tiny.length} providers`, value: tiny.reduce((a, p) => a + p.secs, 0), tone: 'weak', title: `${tiny.length} providers, <1 min each` });
  }
  return segs;
}

// shareOf names what the share is of: all runner minutes, or under a
// project filter the selected projects' (the server echoes repos).
function shareOf(d) {
  const repos = Array.isArray(d.repos) ? d.repos : [];
  if (repos.length === 1) return `${repos[0]}'s runner minutes`;
  if (repos.length > 1) return 'the selected projects\' runner minutes';
  return 'all runner minutes';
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
      const link = h('a', { href: jobsHref(p), title: jl.note }, p.name || providerName(p.provider));
      if (p.provider === OWN_NO_AGENT) return ownRunnersCell(p, link);
      return p.provider === 'other' ? h('span', null, link, ' ', kit.infoTip(OTHER_HELP, { label: 'About Other', key: 'providers:other' })) : link;
    } },
    { label: 'Jobs', num: true, cell: p => (isNum(p.jobs) ? fmtNum(p.jobs, 0) : kit.dash()) },
    { label: 'Minutes', num: true, cell: p => minText(p.secs) },
    { label: 'Share of runner minutes', num: true, cell: p => shareText(p.secs, totalS) || kit.dash() },
  ];
  const panel = panelWith([h('h2', null, `${outsideTitle(providers)} · ${(WINDOW_WORDS[win] || win).toLowerCase()}`)], null,
    ui.table(cols, providers, { rowKey: p => `provider:${p.provider}` }), true);
  return panel;
}

// One layout for a time's Details, on both the Jobs and the Median
// queue time tile: "<Name>: avg X · median Y", then the best cases "p5 X ·
// p10 Y", then the worst "p95 X · p99 Y", all over the same jobs. A missing
// number is the quiet dash, never 0.
function spreadLines(name, scope, v) {
  const dur = x => (isNum(x) ? h('span', { class: 'mono' }, fmtDur(x)) : kit.dash());
  const longest = name === 'Duration' ? [' · longest ', dur(v.max)] : null;
  const pair = (a, b) => [pctl(a), ' ', dur(v[`p${a}`]), ' · ', pctl(b), ' ', dur(v[`p${b}`])];
  return [
    h('span', { class: 'stat-sub-line', 'data-scope': scope }, `${name}: avg `, dur(v.mean), ' · median ', dur(v.p50)),
    h('span', { class: 'stat-sub-line', 'data-scope': `${scope}-best` }, pair(5, 10)),
    h('span', { class: 'stat-sub-line', 'data-scope': `${scope}-tail` }, pair(95, 99), longest),
  ];
}
const spreadOf = (j, kind) => ({ mean: j[`${kind}_mean_s`], p5: j[`${kind}_p5_s`], p10: j[`${kind}_p10_s`],
  p50: j[`${kind}_p50_s`], p95: j[`${kind}_p95_s`], p99: j[`${kind}_p99_s`], max: j[`${kind}_max_s`] });
// The Median queue time tile's Details. With no queue time at all there is
// no line.
export function queueLines(j) {
  if (!j) return null;
  const v = spreadOf(j, 'queue');
  if (!Object.values(v).some(isNum)) return null;
  return [...spreadLines('Queue time', 'queue-time', v), isNum(j.queue_over_5m_pct)
    ? h('span', { class: 'stat-sub-line', 'data-scope': 'queue-over-5m' }, 'over 5 minutes ', h('span', { class: 'mono' }, fmtPct(j.queue_over_5m_pct, 1)),
      ` · ${fmtNum(j.queue_over_5m)} of ${fmtNum(j.queue_jobs)} jobs`) : null];
}
// The Jobs tile's Details: success %, then the job duration in the
// same three lines (Overview.jobs). With no finished job each is the quiet
// dash, never 0.
export function jobsLines(j) {
  if (!j) return null;
  const success = isNum(j.success_pct)
    ? h('span', { class: 'stat-sub-line' }, h('span', { class: 'mono' }, fmtPct(j.success_pct, 1)), ' success') : null;
  return [success, ...spreadLines('Duration', 'job-duration', spreadOf(j, 'duration'))];
}
function windowRow(ctx, d, win, fw = () => null, scope = '') {
  const j = d.jobs;
  const util = d.utilization_pct;
  const utilHot = isNum(util) && util > UTIL_THRESHOLD;
  const lowCov = isNum(d.coverage_pct) && d.coverage_pct < LOW_COVERAGE;
  const { fleetS, providers, ownS, othersS, totalS, mostlyOthers } = minutesSplit(d);
  const share = shareText(othersS, totalS);
  const top = othersS > 0 ? topProviderName(providers) : '';
  // Most runner minutes on runners not the operator's: flagged beside the value, like
  // utilization above its mark, so the line below stays one line.
  const short = shortSamples(d, win);
  // One plain sentence per tile; percentiles, coverage and the outside
  // split sit behind each tile's Details.
  const mono = t => h('span', { class: 'mono' }, t);
  let jobsSay;
  if (!isNum(j.count) || !j.count) jobsSay = 'No job ran on your runners in this window.';
  else {
    jobsSay = [isNum(j.success_pct) ? [mono(fmtPct(j.success_pct, 1)), ' succeeded. '] : null,
      isNum(j.duration_p50_s) ? ['A typical job takes ', mono(fmtDur(j.duration_p50_s)), '.'] : null];
  }
  let queueSay;
  if (!isNum(j.queue_p50_s)) queueSay = 'No job has started on your runners in this window yet.';
  else {
    // "1 in 20" is the 95th percentile in plain words: only said with at
    // least 20 jobs with a queue time, or it is not true. Those include jobs
    // cancelled before a runner took them, so no sentence says "got a runner". The slow tail is said in words,
    // never by the edge's colour alone.
    const tail = isNum(j.queue_p95_s) && j.queue_jobs >= TAIL_MIN_JOBS;
    const slowTail = tail && j.queue_p95_s > WAIT_WARN_S;
    queueSay = {
      text: ['Half of the jobs waited ', mono(fmtDur(j.queue_p50_s)), ' or less.',
        tail ? [' 1\u00a0in\u00a020 waited longer than ', mono(fmtDur(j.queue_p95_s)), slowTail ? ': a long wait.' : '.'] : null,
        isNum(j.queue_over_5m_pct) ? [' ', mono(fmtPct(j.queue_over_5m_pct, 1)), ' waited over 5\u00a0minutes.'] : null],
      tone: slowTail ? 'warn' : null,
    };
  }
  let utilSay;
  if (!isNum(util)) utilSay = 'No runner data in this window.';
  else if (utilHot) utilSay = { text: `Runners are close to full: above ${UTIL_THRESHOLD}%, jobs start to queue.`, tone: 'warn' };
  // Jobs waiting now for runners that can't take them, or that nobody can
  // match (no labels), are not spare capacity (SPEC §7), whatever the
  // window's average says.
  // Under a runner filter, jobs that none of the selected runners can take say
  // nothing about those runners' room.
  else if (outOfReach(d.waiting).length && outOfReach(d.waiting).length === fleetGroups(d.waiting).length && !unlabelledGroups(d.waiting).length) {
    utilSay = d.github.stale ? 'Not full on average. The jobs waiting at the last GitHub sync need other runners.' : 'Not full on average. The jobs waiting now need other runners.';
  } else if (fleetGroups(d.waiting).some(g => g.cause !== 'idle_match') || unlabelledGroups(d.waiting).length) utilSay = d.github.stale ? 'Not full on average, yet jobs were waiting at the last GitHub sync: see Busy runners.' : 'Not full on average, yet jobs are waiting now: see Busy runners.';
  else utilSay = { text: 'Runners have spare capacity.', tone: 'ok' };
  if (lowCov && isNum(util)) {
    utilSay = { text: [utilSay.text || utilSay, ' Based on partial data: machines reported ', mono(fmtPct(d.coverage_pct, 0)), ' of the time.'], tone: 'warn' };
  }
  let minutesSay = null;
  if (totalS > 0) {
    const ownPct = ((fleetS + ownS) / totalS) * 100;
    // Under a project filter the sentence says whose CI time it is.
    const repos = Array.isArray(d.repos) ? d.repos : [];
    const whose = repos.length === 1 ? `${repos[0]}'s CI time` : repos.length > 1 ? 'the selected projects\' CI time' : 'CI time';
    const Whose = whose === 'CI time' ? 'CI time' : `of ${whose}`;
    const noAgent = ownS > 0 ? [' ', mono(shareText(ownS, totalS)), ' ran on ones without an agent.'] : null;
    if (!othersS) minutesSay = { text: [`All ${Whose} ran on your own runners.`, noAgent], tone: 'ok' };
    else if (mostlyOthers) minutesSay = { text: [`Most ${Whose} (`, mono(share), ') ran outside your runners', top ? `, mostly on ${top}` : '', '.'], tone: 'warn' };
    else if (ownPct >= 99.5) minutesSay = { text: [`Nearly all ${Whose} ran on your own runners.`, noAgent], tone: 'ok' };
    else minutesSay = { text: [mono(fmtPct(ownPct, 0)), ` of ${whose} ran on your own runners.`, noAgent], tone: 'ok' };
  }
  return kit.statRow({
    title: WINDOW_WORDS[win] || win,
    right: ui.windowPicker(ctx, win, d.windows && d.windows.length ? d.windows : OVERVIEW_WINDOWS.slice(0, 5)),
    tiles: [
      kit.statTile({
        // Under a filter the title names it, like the chip.
        label: scope ? `Jobs · ${scope}` : 'Jobs', value: isNum(j.count) ? fmtNum(j.count) : null,
        href: `#/jobs?window=${encodeURIComponent(jobsLink(win).win)}&provider=fleet`, hrefNote: jobsLink(win).note,
        say: jobsSay,
        more: jobsLines(j),
        info: [
          'Jobs that ran on this fleet. Success: success ÷ (success + failure + timed out); cancelled is left out of the success rate.',
          'Duration: from a runner starting a job to the job finishing; queue time is not included. Over the jobs that finished after starting, whether they succeeded, failed, timed out or were cancelled, since each held a runner that long. Skipped jobs never ran and are left out, as are re-run copies (a finished job GitHub copied into a re-run); running jobs count once they finish.',
          PCTL_ABOUT,
        ],
      }),
      kit.statTile({
        label: 'Median queue time', value: isNum(j.queue_p50_s) ? fmtDur(j.queue_p50_s) : null,
        say: queueSay,
        more: queueLines(j),
        info: ['Queue time: from GitHub creating a job to a runner starting it. Jobs that started in this window on your own runners, with or without an agent; every number here is over the same jobs. Jobs cancelled while waiting for a self-hosted runner count too, with their wait running until the cancel. GitHub-hosted and third-party jobs are left out, and so are jobs still waiting: the Waiting for a runner card counts those. Some of the cancelled ones were held by a concurrency group or an approval, not waiting for a runner: GitHub\'s final record looks the same, and more runners would not shorten those.', cancelledWaitingLine(j), PCTL_ABOUT].filter(Boolean),
      }),
      kit.statTile({
        label: 'Utilization', tag: [fw(), short ? h('span', { class: 'fleet-wide', 'data-scope': 'samples-7d', title: `Utilization and coverage cover the last 7 days: ${SAMPLES_KEPT}.` }, 'last 7 days') : null],
        value: isNum(util) ? fmtNum(util, 0) : null, unit: '%',
        flag: utilHot ? ui.flag('warn', `above ${UTIL_THRESHOLD}%`) : null,
        say: utilSay,
        more: [short ? h('span', { class: 'samples-kept' }, 'Samples kept 7 days · ') : null,
          short ? 'coverage ' : 'Telemetry coverage ', h('span', { class: 'mono' }, isNum(d.coverage_pct) ? fmtPct(d.coverage_pct, 0) : kit.dash()),
          lowCov ? pill('warn', 'low') : null],
        meter: kit.gauge({ value: util, threshold: UTIL_THRESHOLD, label: 'Utilization' }),
        info: [
          'Busy runner time ÷ online runner time, from machine samples.',
          `The mark is ${UTIL_THRESHOLD}%: above it, jobs start to queue.`,
          'Telemetry coverage: share of time with samples, across machines that checked in or sent samples in this window. A machine silent for the whole window is not counted.',
          'Machine samples are kept 7 days: for a longer window, utilization and coverage cover its last 7 days, never zeros for the rest.',
        ],
      }),
      // One split card: the fleet's minutes, then a line for the operator's
      // runners without an agent and one for everyone else's, each with its
      // share of all runner minutes; the bar draws them all.
      kit.statTile({
        label: 'Minutes', value: minText(fleetS), unit: 'min',
        flag: mostlyOthers ? ui.flag('warn', `Most runner minutes (${share}) ran outside your runners`) : null,
        say: minutesSay,
        // The share says what it is a share of; the whole sentence is the title.
        more: totalS > 0 ? [
          ownS > 0 ? h('span', {
            class: 'stat-sub-line fm-own',
            title: `${minText(ownS)} min on your runners without an agent: ${shareText(ownS, totalS)} of ${shareOf(d)}`,
          }, mono(minText(ownS)), ' min on your runners without an agent · ', mono(shareText(ownS, totalS)), ' of all') : null,
          othersS > 0 || !ownS ? h('span', {
            class: 'stat-sub-line fm-line',
            title: `${minText(othersS)} min on other runners: ${share} of ${shareOf(d)}${top ? `, mostly ${top}` : ''}`,
          }, mono(minText(othersS)), ' min on other runners · ', mono(share), ' of all', top ? `, mostly ${top}` : '') : null,
        ] : null,
        meter: kit.stackBar({
          label: 'Runner minutes',
          format: v => `${minText(v)} min`,
          minPct: 2, // a provider with any minutes stays a visible sliver
          legend: false,
          segments: barSegments(fleetS, providers),
        }),
        info: [
          'Minutes: job minutes (completed − started) on this fleet\'s runners, for jobs created in this window.',
          `Your runners without an agent: ${OWN_NO_AGENT_HELP} They count as your own.`,
          'Other runners: GitHub-hosted, third-party services and runners that can\'t be identified. Shares are of all runner minutes.',
          'Shares and minutes use exact seconds; shown minutes are rounded (under 30 s shows as <1 min), so the rounded parts may not add up exactly.',
          'Providers are named from each job\'s runner labels, runner name and runner group.',
          OWN_NO_AGENT_LIMITS,
          OTHER_HELP,
        ],
      }),
    ],
  });
}

// Bucket length in seconds from the points themselves (the server uses
// 1 min for 1h, 5 min for 24h, 1 h for 7d), falling back to the window's.
function bucketSeconds(pts, win) {
  return pts.length > 1 ? (Date.parse(pts[1].t) - Date.parse(pts[0].t)) / 1000 : { '1h': 60, '24h': 300 }[win] || 3600;
}

// "5 min", "1 h", "3 h 20 min".
function durWords(sec) {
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
  const unit = stepS >= 3600 ? 'hours' : `${durWords(stepS)} intervals`;
  const peakOf = total <= 0 ? null
    : sum.peak > total ? [' (fleet now ', h('span', { class: 'mono' }, String(total)), ')']
      : [' of ', h('span', { class: 'mono' }, String(total))];
  return h('div', { class: 'chart-summary', 'data-scope': 'runners-summary' },
    h('span', null, 'Busy in ', h('span', { class: 'mono' }, pctText), ` of sampled ${unit}`),
    h('span', { class: 'sep', 'aria-hidden': 'true' }, '·'),
    h('span', null, 'peak ', h('span', { class: 'mono' }, String(sum.peak)), peakOf),
    sum.noDataS > 0 ? [h('span', { class: 'sep', 'aria-hidden': 'true' }, '·'),
      h('span', null, 'no runner data for ', h('span', { class: 'mono' }, fmtDur(sum.noDataS)))] : null,
    h('span', { class: 'sep', 'aria-hidden': 'true' }, '·'),
    waitingWords(ws, unit),
    kit.infoTip([
      `Busy: ${unit} with samples in which at least one runner was busy, out of all ${unit} with samples. Time without data is left out.`,
      'One short job marks its whole period busy, so longer periods (7 days uses hours) read higher.',
      'Peak: most runners busy at once, at least (from interval averages).',
      'No runner data: no runner samples. Before a machine was added, or while machines were offline or draining.',
      `Jobs waited: ${unit} with queue data in which at least one job waited for a runner. Longest wait: the longest any job had waited at a sync.`,
      'Queue data is recorded after each GitHub sync, from when this version started; time before that reads "no queue data", never zero.',
    ], { label: 'About the busy share', key: 'runners-summary' }));
}

// "jobs waited in 20% of 5 min intervals · longest wait 11m 58s · no queue
// data for 5h 55m", or "no queue data yet" before the first queue sample.
// Durations use fmtDur, and "no … data for" is the one no-data phrasing.
function waitingWords(ws, unit) {
  if (!ws.buckets) return h('span', { 'data-scope': 'waiting-summary' }, 'no queue data yet');
  const pct = ws.waitedPct;
  const pctText = pct > 0 && pct < 1 ? '<1%' : `${Math.round(pct)}%`;
  const sep = () => h('span', { class: 'sep', 'aria-hidden': 'true' }, '·');
  return h('span', { class: 'chart-summary-part', 'data-scope': 'waiting-summary' },
    h('span', null, 'jobs waited in ', h('span', { class: 'mono' }, pctText), ` of ${unit}`),
    isNum(ws.longestS) ? [sep(), h('span', null, 'longest wait ', h('span', { class: 'mono' }, fmtDur(ws.longestS)))] : null,
    ws.noDataS > 0 ? [sep(), h('span', null, 'no queue data for ', h('span', { class: 'mono' }, fmtDur(ws.noDataS)))] : null);
}

function runnersChart(ctx, d, win, fw = () => null) {
  // Past 7 days the chart is the last 7 days: samples go no further back.
  const short = shortSamples(d, win);
  const words = (WINDOW_WORDS[short ? d.sample_window : win] || win).toLowerCase();
  const pts = d.timeseries || [];
  // Draw the chart if any bucket has runner data or a CPU reading (a
  // sampled fleet with zero runners online is a real zero series), or jobs
  // ran outside the fleet: that series stands on its own without fleet
  // telemetry. Null buckets are "no data", never 0 (SPEC §5.2).
  const has = runnerChartHasData(pts);
  const stepS = bucketSeconds(pts, win);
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
  // Under the header, so the header (legend, View data) stays one line.
  const keptNote = short ? h('div', { class: 'muted small samples-kept-line', 'data-scope': 'chart-samples-7d' },
    `The last 7 days: ${SAMPLES_KEPT}.`) : null;
  const head = [h('h2', null, `Runners · ${words}`), filterNote,
    kit.infoTip([`Averages over ${bucket} buckets.`, 'Online: runners with a listener up. Busy: runners running a job.', `${outsideTitle(outsideProviders(d))} (dashed): jobs running on them, from GitHub job times.`, rs?.scoped
      ? 'How many idle runners couldn\'t take the waiting jobs is recorded for the whole fleet only, so the chart can\'t say it for the runners in this filter. The Busy runners card says it for now.'
      : 'Idle, can\'t take waiting jobs (hatched, over the online band): while jobs wait, idle runners that match none of them. Only the rest of the idle band is spare capacity for them.', 'Jobs waiting (lane below, its own scale): most jobs waiting for a runner at once, from queue samples.', 'Hatched: no data, not zero.'], { label: 'About the runners chart', key: 'runners-chart' })];
  if (!has && noRunnersInScope(d)) {
    return panelWith(head, null, kit.emptyState({ text: `No runners in ${scopeWords(d.runner_scope)}.`, inline: true }), true);
  }
  if (!has) {
    const act = d.machines.total === 0
      ? { label: 'Add machine', href: ADD_MACHINE_HREF, icon: 'plus', small: true }
      : win !== '7d' && !short ? { label: 'Show 7 days', onClick: () => ctx.setQuery({ window: '7d' }), small: true }
        : { label: 'View machines', href: '#/machines', small: true };
    return panelWith(head, null, kit.emptyState({ text: `No runner samples in the ${words}.`, action: act, inline: true }), true);
  }
  const sum = runnerSummary(pts, stepS);
  const ws = waitingSummary(pts, stepS);
  const total = d.runners.total || 0;
  const state = p => (!isNum(p.busy_runners) ? 'No data' : p.busy_runners > 0 ? 'Busy' : 'Idle');
  const data = dataToggle(pts, [
    { label: 'Bucket start', cell: p => stamp(p.t) },
    { label: 'State', cell: state },
    { label: 'Online (avg)', num: true, cell: p => (isNum(p.online_runners) ? fmtNum(p.online_runners, 1) : kit.dash()) },
    { label: 'Busy (avg)', num: true, cell: p => (isNum(p.busy_runners) ? avgWords(p.busy_runners) : kit.dash()) },
    { label: `${outsideTitle(outsideProviders(d))}: busy (avg)`, num: true, cell: p => (isNum(p.outside_busy_runners) ? avgWords(p.outside_busy_runners) : kit.dash()) },
    { label: 'Jobs started', num: true, cell: p => String(p.jobs_started) },
    { label: 'Jobs waiting (most)', num: true, cell: p => (isNum(p.waiting_jobs) ? String(p.waiting_jobs) : kit.dash()) },
    { label: 'Longest wait', num: true, cell: p => (isNum(p.waiting_jobs) && p.waiting_jobs > 0 && isNum(p.waiting_oldest_s) ? fmtDur(p.waiting_oldest_s) : kit.dash()) },
    // Fleet-wide data only: left out under a runner scope (idle_cant_take is null).
    d.runner_scope?.scoped ? null : { label: 'Idle, can\'t take them', num: true, cell: p => (isNum(p.waiting_jobs) && p.waiting_jobs > 0 && isNum(p.idle_cant_take) ? String(p.idle_cant_take) : kit.dash()) },
    { label: 'CPU', num: true, cell: p => (isNum(p.cpu_pct) ? fmtPct(p.cpu_pct, 0) : kit.dash()) },
  ].filter(Boolean), { name: 'Runners chart', key: 'runners-chart' });
  const tip = p => {
    const jobs = p.jobs_started ? `${p.jobs_started} job${p.jobs_started > 1 ? 's' : ''} started` : null;
    const outside = p.outside_busy_runners > 0 ? `${lowerFirst(outsideTitle(outsideProviders(d)))}: ${avgWords(p.outside_busy_runners)}` : null;
    let waited = null;
    if (!isNum(p.waiting_jobs)) waited = 'no queue data';
    else if (p.waiting_jobs > 0) {
      waited = `${p.waiting_jobs} waiting${isNum(p.waiting_oldest_s) ? `, up to ${fmtDur(p.waiting_oldest_s)}` : ''}`;
      if (p.idle_cant_take > 0) waited += ` · ${p.idle_cant_take} idle couldn't take them`;
    }
    const sub = [waited, jobs, outside].filter(Boolean).join(' · ') || null;
    if (!isNum(p.busy_runners)) return ['No data · no runner samples', sub];
    const online = `of ${fmtNum(p.online_runners, 1)} online`;
    return [p.busy_runners > 0 ? `Busy ${avgWords(p.busy_runners)} ${online}` : `Idle · 0 ${online}`, sub];
  };
  // Drawn once the panel is on the page, so the chart takes its real width.
  const draw = () => chartSlot(box, b => b.appendChild(runnerStates(b, pts, {
    height: 218,
    waiting: true,
    // Under a project filter the can't-take band (fleet-wide data) is drawn
    // only where the filtered lane shows waits.
    filtered: !!(d.repos && d.repos.length),
    // "N waiting now": the Waiting card's live number, not the bucket peak.
    waitingNow: (() => { const ls = liveState(d); return ls.waiting && !ls.stale ? ls.waiting : null; })(),
    stepMs: stepS * 1000,
    max: Math.max(total, sum.maxOnline, ...pts.map(p => (isNum(p.outside_busy_runners) ? Math.ceil(p.outside_busy_runners) : 0))),
    yLabel: 'Runners',
    label: `Busy and online fleet runners, busy runners without an agent, and jobs waiting for a runner, ${words}, ${bucket} buckets; hatched spans have no data`,
    tip,
  })));
  // Under a runner scope idle_cant_take is null (fleet-wide data only).
  const cant = d.runner_scope?.scoped ? [] : [['cant', 'Idle, can\'t take waiting jobs']];
  const legendRow = legend([['online', 'Online'], ['busy', 'Busy'], ['idle', 'Idle'], ...cant, ['outside', outsideLabel(outsideProviders(d))], ['waiting', 'Jobs waiting'], ['nodata', 'No data']]);
  const panel = panelWith(head, [legendRow, data.button], [keptNote, runnersSummary(sum, total, stepS, ws), box,
    h('div', { class: 'chart-zone', 'data-scope': 'chart-zone' }, zoneCaption(pts[0].t, pts[pts.length - 1].t)), data.box]);
  panel.draw = draw;
  return panel;
}

// "Job history starts 21 Nov": the window reaches back before the oldest
// job record, so it holds fewer days of jobs than its name (SPEC.md §7).
function historyNote(d, win) {
  if (!d.history_start || !WINDOW_MS[win]) return null;
  const start = Date.parse(d.history_start);
  const now = Date.now();
  if (!isNum(start) || start <= now - WINDOW_MS[win]) return null;
  const date = new Date(start).toLocaleDateString('en-GB', { day: 'numeric', month: 'short' });
  const held = Math.max(0, (now - start) / 86400e3);
  const days = WINDOW_DAYS[win];
  const span = days ? ` This window holds ${held < 1 ? 'less than a day' : `${Math.round(held)} of its ${days} days`} of jobs.` : '';
  return h('div', { class: 'statusline history-note', role: 'note', 'data-scope': 'history-note' },
    lucide('info', { size: 14 }), h('span', null, h('strong', null, `Job history starts ${date}.`), span));
}

// Overview.jobs.cancelled_waiting (SPEC §6 "Jobs that never started").
function cancelledWaitingLine(j) {
  const c = j.cancelled_waiting;
  if (!c || !c.count) return null;
  return `Cancelled while waiting: ${fmtNum(c.count)}. Replaced by a newer run of the same branch, workflow and event: ${fmtNum(c.superseded)}. Not replaced: ${fmtNum(c.not_superseded)}.`;
}

// Queue time per day: the main view at 14 days and more (Overview.queue_trend).
function queueTrendPanel(d, win) {
  const days = d.queue_trend || [];
  if (!days.length) return null;
  const words = (WINDOW_WORDS[win] || win).toLowerCase();
  const box = h('div', { class: 'trend-box' });
  const data = trendData(days);
  const before = daysBeforeHistory(days, d.history_start);
  const legendRow = legend([...TREND_SERIES].reverse().map(sr => [`trend-${sr.cls}`, sr.label]).concat([['trend-n', 'Jobs per day']]));
  const head = [h('h2', null, `Queue time per day · ${words}`), kit.infoTip([
    'Queue time: from GitHub creating a job to a runner starting it, for the same jobs as the queue tile, by the UTC day each wait ended: when a runner took the job, or when it was cancelled.',
    'The slowest day is the whole day (not today) with at least 20 jobs whose p95 was highest.',
    'Median, p95 and p99 per day (95% and 99% of that day\'s jobs waited that long or less), on a log scale (1s, 10s, 1m, 10m, 1h): seconds and minutes both stay readable. The bars below are how many jobs stopped waiting each day.',
    'A day without jobs is a gap, never zero. The first and last days are partial.',
    before ? 'Shaded: before job history starts, no records.' : 'Job records are kept indefinitely; machine samples 7 days.',
  ], { label: 'About queue time per day', key: 'queue-trend' })];
  const panel = panelWith(head, [legendRow, data.button], [trendSummary(days, d.jobs), box, data.box]);
  panel.classList.add('trend-panel');
  panel.draw = () => chartSlot(box, b => b.appendChild(trendChart(b, days, { historyStart: d.history_start })));
  return panel;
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
// A time still counting up: muted "elapsed" styling, no trailing ellipsis.
function elapsedCell(since, title) {
  const s = elapsed(since);
  return isNum(s) ? h('span', { class: 'elapsed', title }, fmtDur(s)) : null;
}

function liveTable(jobs) {
  return ui.table([
    { label: 'State', cell: j => jobPill(j) },
    { label: 'Job', cell: j => ui.jobNameCell(j) },
    { label: 'Repo', cell: j => h('span', { class: 'mono' }, j.repo), cls: 'trunc' },
    { label: 'Workflow', cell: j => j.workflow, cls: 'trunc' },
    { label: 'Ran on', cell: j => ui.ranOnCell(j) },
    { label: 'Waited', num: true, title: ui.QUEUE_HELP, cell: j => (j.status === 'in_progress' ? ui.queueCell(j) : j.unconfirmed ? unconfirmedCell(j) : elapsedCell(j.created_at, 'Waiting so far')) },
    { label: 'Running for', num: true, cell: j => (j.status !== 'in_progress' ? null : j.unconfirmed || j.probably_finished_at ? unconfirmedCell(j) : elapsedCell(j.started_at, 'Running so far')) },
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
  main.appendChild(ui.pageHead(ctx, 'Overview', projects.picker(ctx, sel), labels.picker(ctx, labelSel), labels.groupPicker(ctx, labelSel), syncStatus(d.github)));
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

  if (d.machines.total === 0 && !d.runner_scope?.scoped && !ls.total && !recent.length && !outsideProviders(d).length) {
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
  const groupNotice = labels.groupNoticeItem(labelSel);
  const items = [...exposed, ...attentionItems(d, machines, details, ls), ...(groupNotice ? [groupNotice] : [])];
  const warn = warnings.section(items, { repaint: () => ctx.repaint() });
  if (warn) main.appendChild(warn);
  const draining = drainingRows(d, machines);
  if (draining) main.appendChild(draining);

  main.appendChild(liveRow(d, ls, fw));
  main.appendChild(windowRow(ctx, d, win, fw, sel && sel.repos.length ? projects.label(sel.repos) : ''));
  const history = historyNote(d, win);
  if (history) main.appendChild(history);
  const trend = queueTrendPanel(d, win);
  if (trend) {
    main.appendChild(trend);
    trend.draw();
  }
  const chart = main.appendChild(runnersChart(ctx, d, win, fw));
  if (chart.draw) chart.draw();
  const byProvider = providersPanel(d, win);
  if (byProvider) main.appendChild(byProvider);

  // Live work is the primary table; it ignores the window.
  // The counts are of every open job; only the table stops at the newest 200.
  const cut = ls.rows.length > 0 && ls.total > ls.rows.length;
  const note = e => (e ? ` · ${lastRead(e)}` : '');
  const liveHead = [h('h2', null, 'Live jobs'),
    ls.stale ? staleMark(ls.stale) : null,
    ls.total ? h('span', { class: 'muted small' }, `${ls.running} running${note(ls.runningEarlier)} · ${ls.waiting} waiting${note(ls.waitingEarlier)}${ls.finished ? ` · ${ls.finished} probably finished` : ''}${ls.unconfirmed ? ` · ${ls.unconfirmed} not confirmed${pauseWhy(d.github) ? ' (GitHub sync paused)' : ''}` : ''}`) : null,
    cut ? h('span', { class: 'muted small', 'data-scope': 'live-cut' }, `Showing the first ${ls.rows.length} of ${ls.total}`) : null];
  main.appendChild(panelWith(liveHead, cut ? kit.action({ label: 'View in Jobs', href: OPEN_JOBS_HREF, icon: 'arrow-right', small: true }) : null,
    ls.rows.length ? liveTable(ls.rows) : kit.emptyState({ text: !ls.stale ? 'Nothing running or waiting.' : ls.stale.asOf ? `Nothing was running or waiting ${asOf(ls.stale.asOf)}.` : 'Running and waiting jobs are not known: GitHub has not synced yet.', action: { label: 'View jobs', href: '#/jobs', small: true }, inline: true }),
    true));

  // The Jobs page goes back 30 days.
  const jl = jobsLink(win);
  const allJobs = kit.action({ label: jl.note ? 'View jobs, last 30 days' : 'View all jobs', href: `#/jobs?window=${encodeURIComponent(jl.win)}`, icon: 'arrow-right', small: true });
  let recentBody;
  if (recent.length) recentBody = recentTable(recent);
  else if (!d.github.configured && !d.github.token_source) recentBody = kit.emptyState({ text: 'No jobs yet.', action: { label: 'Connect GitHub', href: CONNECT_HREF, small: true }, inline: true });
  else if (!d.github.watched_repos) recentBody = kit.emptyState({ text: 'No watched repos.', action: { label: 'Add repo', href: WATCH_HREF, small: true }, inline: true });
  else recentBody = kit.emptyState({ text: 'No completed jobs yet.', action: { label: 'View jobs', href: '#/jobs', small: true }, inline: true });
  main.appendChild(panelWith([h('h2', null, 'Recent completed jobs')], recent.length ? allJobs : null, recentBody, true));
  // The wide table of runners by label set: detail behind the cards above.
  const capability = capabilityPanel(d, win, ls.stale);
  if (capability) main.appendChild(capability);
  // A detail of a setting, so last, whatever is above it.
  const dryRun = dryRunLine(d.burst, ls.stale, !!(d.runner_scope || (sel && sel.repos.length)));
  if (dryRun) main.appendChild(dryRun);
}
