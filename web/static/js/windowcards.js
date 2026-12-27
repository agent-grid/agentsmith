// The Overview's cards for the picked window ("Last hour"): Jobs, Job length,
// Queue time, Utilization, Minutes (SPEC.md §7). A card is a number, its
// figures and a bar; the other figures are rows in its info button. No
// sentences, no toggles.
import { h, fmtDur, fmtNum, fmtPct, isNum, na } from './dom.js';
import { icon } from './status.js';
import * as kit from './kit/index.js';
import { mono, dots, line, fig, figures, row, facts } from './cardparts.js';
import { staleQueue } from './stale.js';
import { pctl, PCTL_ABOUT } from './pctl.js';
import { providerName, OWN_NO_AGENT, OWN_NO_AGENT_HELP } from './providers.js';
import { fleetGroups, outOfReach, unlabelledGroups, WAIT_WARN_S } from './waiting.js';

// Utilization above this is where jobs start to queue (SPEC §6).
export const UTIL_THRESHOLD = 70;
// Telemetry coverage below this is partial data, said on the card.
const LOW_COVERAGE = 80;

// The percentiles, in order. card: on the card, else a row in the info
// button.
// p50 is the card's large number. low and high colour the figure; its label
// always says which it is.
const PERCENTILES = [
  { p: 5 },
  { p: 10, card: true, shade: 'low' },
  { p: 50, card: true },
  { p: 95, card: true, shade: 'high' },
  { p: 99, card: true, shade: 'high' },
];
// The fewest jobs of which one can be past the percentile: 20 for p5 and p95,
// 100 for p99. With fewer it would be one job's value under a big name.
const jobsFor = p => (p === 50 ? 1 : Math.ceil(100 / Math.min(p, 100 - p)));

const dur = v => (isNum(v) ? mono(fmtDur(v)) : na());

// The durations of kind ('duration' or 'queue') in Overview.jobs: every number
// that enough of the n jobs back, and few(p), why another is a dash.
function lengths(j, kind, n) {
  const at = p => (n >= jobsFor(p) && isNum(j[`${kind}_p${p}_s`]) ? j[`${kind}_p${p}_s`] : null);
  const cell = p => (at(p) === null && n > 0 && n < jobsFor(p)
    ? h('span', { class: 'na', title: `Needs ${jobsFor(p)} jobs` }, h('span', { 'aria-hidden': 'true' }, '–'), h('span', { class: 'sr' }, `needs ${jobsFor(p)} jobs`)) : dur(at(p)));
  return { at, cell, mean: j[`${kind}_mean_s`] };
}

// The figures under the large number: each a value over its label.
const ladder = (l, shadeOf) => figures(PERCENTILES.filter(x => x.card && x.p !== 50)
  .map(x => fig(`p${x.p}`, l.cell(x.p), pctl(x.p), l.at(x.p) === null ? null : shadeOf(x))));

const lengthRows = l => [row('avg', 'Average', dur(l.mean)), ...PERCENTILES.filter(x => !x.card).map(x => row(`p${x.p}`, pctl(x.p), l.cell(x.p)))];

// ---------------------------------------------------------------------------

// Jobs: how many, and the share that succeeded of those that succeeded or
// failed. Only as round as it is true: one failure is never "100%".
function jobsTile(j, props) {
  const ok = j.success_pct, failed = j.failed || 0;
  const share = isNum(ok) ? (failed && ok > 99.9 ? '>99.9%' : fmtPct(ok, 1)) : null;
  return kit.statTile({
    label: 'Jobs', value: isNum(j.count) ? fmtNum(j.count) : null, ...props,
    bar: share ? kit.stackBar({ label: 'Jobs', legend: false, minPct: 2, segments: [
      { label: 'Ok', value: ok, tone: 'pass', title: `Ok: ${share}` }, { label: 'Failed', value: 100 - ok, tone: 'fail', title: `Failed: ${fmtNum(failed)}` }], format: v => (v === ok ? share : fmtNum(failed)) }) : null,
    sub: share ? line(h('span', { class: 'mono stat-ok' }, share), ' ok') : line(j.count > 0 ? 'None ok or failed' : 'No jobs'),
    info: ['Jobs on this fleet, created in this window. Skipped jobs and re-run copies are left out.', facts([row('failed', 'Failed or timed out', mono(fmtNum(failed))), row('cancelled', 'Cancelled', mono(fmtNum(j.cancelled || 0)))]), 'Ok: success ÷ (success + failed + timed out). Cancelled is left out.'],
  });
}

// Job length: from start to finish.
function lengthTile(j) {
  const l = lengths(j, 'duration', j.duration_jobs || 0);
  return kit.statTile({
    label: 'Job length', value: l.at(50) === null ? null : fmtDur(l.at(50)), unit: pctl(50),
    sub: [ladder(l, x => x.shade), isNum(j.duration_max_s) ? line('max ', mono(fmtDur(j.duration_max_s))) : line('No finished jobs')],
    info: ['From start to finish, without queue time. Every finished job that ran, also failed and cancelled ones.',
      facts([...lengthRows(l), row('jobs', 'Finished jobs', mono(fmtNum(j.duration_jobs || 0)))]), PCTL_ABOUT],
  });
}

// Queue time: from created to started. A p95 past the long-wait mark is the
// problem here, so it alone takes the colour, with its shape and word.
function queueTile(j) {
  const l = lengths(j, 'queue', j.queue_jobs || 0), c = j.cancelled_waiting;
  const long = l.at(95) !== null && l.at(95) > WAIT_WARN_S;
  return kit.statTile({
    label: 'Queue time', value: l.at(50) === null ? null : fmtDur(l.at(50)), unit: pctl(50),
    flag: long ? h('span', { class: 'flag warn', title: `p95 over ${WAIT_WARN_S / 60} min` }, icon('warn'), ' long waits') : null,
    sub: [ladder(l, x => (x.p === 95 && !long ? null : x.shade)),
      line(j.queue_jobs > 0 ? [mono(fmtNum(j.queue_over_5m)), ` ${j.queue_over_5m === 1 ? 'job' : 'jobs'} over 5m`] : 'No jobs started')],
    info: ['From created to started, on your own runners, with or without an agent.', facts([...lengthRows(l), isNum(j.queue_over_5m_pct) ? row('over-5m', 'Over 5m', [mono(fmtPct(j.queue_over_5m_pct, 1)), ` of ${fmtNum(j.queue_jobs)} jobs`]) : null,
      c && c.count ? row('cancelled-waiting', 'Cancelled while waiting', mono(fmtNum(c.count))) : null,
      c && c.count ? row('superseded', 'of them, for a newer run', mono(fmtNum(c.superseded))) : null]),
      'Cancelled while waiting counts up to the cancel; it may have waited for an approval, not a runner. Jobs still waiting are left out.', PCTL_ABOUT],
  });
}

// What the waiting jobs say about the room there is, whatever the average, or
// null: under a runner filter that none of those runners can take them, else
// that some wait.
function waitingWords(d) {
  if (staleQueue(d.github)) return null;
  const fleet = fleetGroups(d.waiting), away = outOfReach(d.waiting), bare = unlabelledGroups(d.waiting), old = d.github.stale;
  if (away.length && away.length === fleet.length && !bare.length) return old ? 'Waiting jobs needed other runners' : 'Waiting jobs need other runners';
  if (!bare.length && !fleet.some(g => g.cause !== 'idle_match')) return null;
  return old ? 'Jobs waited at the last sync' : 'Jobs are waiting now';
}

function utilizationTile(d, props) {
  const expired = d.range && !d.range.sample_from;
  const clipped = d.range && Date.parse(d.range.sample_from) > Date.parse(d.range.from);
  const v = d.utilization_pct, cov = expired ? null : d.coverage_pct, known = isNum(v), full = known && v > UTIL_THRESHOLD, partial = known && isNum(cov) && cov < LOW_COVERAGE;
  const words = expired ? ['Samples expired'] : !known ? ['No runner data'] : [full ? 'Close to full' : null, partial ? [mono(fmtPct(cov, 0)), ' telemetry'] : null, clipped ? 'Retained samples only' : full || partial || d.range ? null : waitingWords(d)];
  return kit.statTile({
    label: 'Utilization', value: known ? fmtNum(v, 0) : null, unit: '%', ...props,
    bar: expired ? null : kit.gauge({ value: v, threshold: UTIL_THRESHOLD, label: 'Utilization' }),
    sub: words.some(Boolean) ? h('div', { class: ['stat-line', full || partial ? 'warn' : null] }, full || partial ? icon('warn') : null, h('span', null, dots(words))) : null,
    info: ['Busy ÷ online runner time, from machine samples. Samples are kept 7 days.',
      facts([row('coverage', 'Time with samples', isNum(cov) ? mono(fmtPct(cov, 0)) : na())]), `Above the mark, ${UTIL_THRESHOLD}%, jobs start to queue.`],
  });
}

// ---------------------------------------------------------------------------
// Minutes.

// Overview.providers, falling back to hosted/other minutes from an older
// server (no job counts then).
export function outsideProviders(d) {
  if (Array.isArray(d.providers)) return d.providers;
  return [['github', d.hosted_minutes], ['other', d.other_minutes]]
    .filter(([, m]) => m > 0).map(([provider, minutes]) => ({ provider, name: providerName(provider), minutes, jobs: null }));
}

// minutesSplit is the window's runner minutes (SPEC §3.1.1), as whole
// seconds. Job durations are whole seconds, so minutes × 60 rounds back to
// them exactly; from there everything is integer math, the same rule as
// fleet_summary's runner_minutes (mcp_tools.go runnerMins):
//   - shown minutes round half up: (s + 30) / 60, so 30 s is 1 min, and
//     "<1 min" only under 30 s. Each figure is rounded on its own, so the
//     parts may not add up exactly (the info tip says so);
//   - ownS, the operator's runners without an agent, counts as theirs: the
//     majority warning is (outside − own) × 2 > total, never a float share;
//   - shares and the bar's widths are exact, all of totalS; a share above 0
//     that rounds to 0 reads "<1%".
const secs = m => Math.round((m || 0) * 60);
export const minText = s => (s > 0 && s < 30 ? '<1' : fmtNum(Math.floor((s + 30) / 60), 0));
export const shareText = (s, totalS) => {
  if (!(totalS > 0)) return null;
  const p = (s / totalS) * 100;
  return s > 0 && p < 0.5 ? '<1%' : fmtPct(p, 0);
};
export function minutesSplit(d) {
  const providers = outsideProviders(d).map(p => ({ ...p, name: p.name || providerName(p.provider), secs: secs(p.minutes) }));
  const rm = d.runner_minutes || {};
  const fleetS = secs(isNum(rm.fleet) ? rm.fleet : d.jobs && d.jobs.minutes);
  const outsideS = providers.reduce((a, p) => a + p.secs, 0);
  const ownS = providers.reduce((a, p) => a + (p.provider === OWN_NO_AGENT ? p.secs : 0), 0);
  const othersS = outsideS - ownS;
  const totalS = fleetS + outsideS;
  return { fleetS, providers, ownS, othersS, totalS, mostlyOthers: othersS * 2 > totalS };
}

// The bar: with agent, each provider with 30 s or more, and every provider
// under 30 s merged into one sliver, so many tiny providers don't each take
// the bar's minimum width.
function barSegments({ fleetS, providers }) {
  const segs = [{ label: 'With agent', value: fleetS, tone: 'busy' }];
  const tiny = providers.filter(p => p.secs > 0 && p.secs < 30);
  providers.filter(p => p.secs >= 30).forEach((p, i) => segs.push({ label: p.name, value: p.secs, tone: i % 2 ? 'weak' : 'mid' }));
  if (tiny.length === 1) segs.push({ label: tiny[0].name, value: tiny[0].secs, tone: 'weak' });
  if (tiny.length > 1) segs.push({ label: `${tiny.length} providers`, value: tiny.reduce((a, p) => a + p.secs, 0), tone: 'weak', title: `${tiny.length} providers, <1 min each` });
  return segs;
}

// What a share is of: all runner minutes, or under a project filter the
// selected projects' (the server echoes repos).
function shareOf(d) {
  const repos = Array.isArray(d.repos) ? d.repos : [];
  if (repos.length === 1) return `${repos[0]}'s runner minutes`;
  return repos.length > 1 ? 'the selected projects\' runner minutes' : 'all runner minutes';
}

// The large number is every runner's minutes, and every share is of it. Those
// without an agent have a line, and so do the runners that are not the
// operator's, by name.
function minutesTile(d, providerHref) {
  const split = minutesSplit(d), { fleetS, ownS, othersS, totalS, mostlyOthers } = split;
  const others = split.providers.filter(p => p.provider !== OWN_NO_AGENT && p.secs > 0).sort((a, b) => b.secs - a.secs);
  // provider: the one whose jobs the line counts; its minutes open them.
  const part = (key, s, name, provider) => h('div', { class: 'stat-line', 'data-scope': `minutes-${key}`, title: `${minText(s)} of ${minText(totalS)} min: ${shareText(s, totalS)} of ${shareOf(d)}` },
    provider && providerHref ? h('a', { class: 'stat-link', ...providerHref(provider) }, mono(minText(s)), ` ${name}`) : [mono(minText(s)), ` ${name}`], ' · ', mono(shareText(s, totalS)));
  const fact = (key, name, s) => row(key, name, [mono(minText(s)), ' min · ', mono(shareText(s, totalS))]);
  return kit.statTile({
    label: 'Minutes', value: minText(totalS), unit: 'min',
    flag: mostlyOthers ? h('span', { class: 'flag warn', title: `Most of ${shareOf(d)} (${shareText(othersS, totalS)}) ran outside your runners` }, icon('warn'), ' mostly outside') : null,
    bar: kit.stackBar({ label: 'Runner minutes', format: v => `${minText(v)} min`, minPct: 2, // any minutes stay a visible sliver
      legend: false, segments: barSegments(split) }),
    sub: !totalS ? line('No finished jobs') : [ownS ? part('no-agent', ownS, 'without agent', OWN_NO_AGENT) : null,
      othersS ? part('others', othersS, others.length > 1 ? `${others[0].name} +${others.length - 1}` : others[0].name, others.length > 1 ? null : others[0].provider) : null,
      !ownS && !othersS ? line('All with agent') : null],
    info: ['Minutes of all jobs created in this window: your runners with and without an agent, GitHub-hosted and other runners.',
      totalS ? facts([fact('agent', 'With agent', fleetS), ownS ? fact('no-agent', 'Without agent', ownS) : null, ...others.map(p => fact(`provider-${p.provider}`, p.name, p.secs))]) : null,
      'Shares are of this total; rounded parts may not add up.', `Without agent: ${OWN_NO_AGENT_HELP} They count as your own.`].filter(Boolean),
  });
}

// The five cards. jobs, utilization: the page's own parts of those tiles
// (label, link, scope tag).
export function windowTiles(d, { jobs, utilization, providerHref } = {}) {
  const usage = utilizationTile(d, utilization);
  if (d.range && Date.parse(d.history_start) >= Date.parse(d.range.to)) {
    const missing = label => kit.statTile({ label, value: null, sub: line('Before job history') });
    return [missing(jobs?.label || 'Jobs'), missing('Job length'), missing('Queue time'), usage, missing('Minutes')];
  }
  return [jobsTile(d.jobs, jobs), lengthTile(d.jobs), queueTile(d.jobs), usage, minutesTile(d, providerHref)];
}
