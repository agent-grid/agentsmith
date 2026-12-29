// Scaler actions are fleet-wide even when the job or runner cards are filtered.
import { h, fmtDur, fmtNum, isNum, na } from './dom.js';
import { stamp, clockOrStamp } from './clock.js';
import { fig, mono } from './cardparts.js';
import { pctl, samplesFor, tooFew } from './pctl.js';
import { panel } from './ui.js';
import { pill } from './status.js';
import { infoTip, fold } from './kit/index.js';

const duration = s => isNum(s) ? fmtDur(s) : na();

export function timingPanel(t, period) {
  function row(name, end, n) {
    const noun = 'measured ' + name.toLowerCase();
    const time = (p, s) => fig(name + p, !isNum(s) ? null : n.measured < samplesFor(p) ? tooFew(p, noun) : fmtDur(s), pctl(p, noun));
    const count = (k, tone) => h('span', { class: ['nowrap', n[k] && tone] }, mono(fmtNum(n[k])), ' ' + k);
    return h('div', { class: 'timing-row' },
      h('div', null, h('strong', null, name), h('div', { class: 'small muted' }, 'Sent → ' + end)),
      time(50, n.p50_s), time(95, n.p95_s),
      h('div', { class: 'timing-counts small muted' },
        h('span', null, mono(fmtNum(n.measured)), ' of ', mono(fmtNum(n.total)), ' measured'),
        count('failed', 'timing-fail'), count('slow', 'timing-warn'), count('retried'),
        n.unknown ? count('unknown') : null, n.pending ? count('pending') : null));
  }
  return panel('Machine timing', h('div', { class: 'timing' },
    row('Starts', 'first runner seen online', t.starts), row('Stops', 'deallocated', t.stops)), {
    flush: true, right: [h('span', { class: 'muted small' }, period + ' · fleet-wide · polls can lag by minutes'), infoTip([
      'Each action counts once, by first send or first attempt if the send time is unknown. Polling can add several minutes.',
      '95% of measured actions took at most the p95 time. Both figures include slow and retried successes.',
      'Slow starts take at least 120s. Slow stops take at least 60s.',
    ], { key: 'machine-timing', label: 'About machine timing' })],
  });
}

function steps(r) {
  const start = r.action === 'start';
  const sent = Date.parse(r.sent_at);
  function step(label, at) {
    const seconds = (Date.parse(at) - sent) / 1000;
    return h('div', null, h('dt', null, label), h('dd', { class: 'mono' }, stamp(at, '2-digit', true) || 'Unknown'),
      h('dd', { class: 'num muted' }, isNum(seconds) ? (seconds < 0 ? '−' : '+') + fmtDur(Math.abs(seconds)) : null));
  }
  return h('dl', { class: 'timing-steps small' },
    start ? null : step('Stop due', r.due_at), step('Decided', r.at),
    r.attempt_at ? step('First attempt', r.attempt_at) : null, step('First sent', r.sent_at),
    r.tries > 1 ? step('Last retry check', r.tried_at) : null,
    step(start ? 'Azure running' : 'Azure deallocated', r.azure_at),
    start ? [step('First runner seen online', r.ready_at), step('Matching runner seen online', r.matching_at),
      step('First job on this machine', r.first_job_at)] : null);
}

export function recentTiming(m) {
  const rows = m.machine_timing.map(r => {
    const start = r.action === 'start';
    const key = ['timing', m.id, r.id].join(':');
    const status = r.outcome === 'measured' ? null : pill(r.outcome === 'failed' ? 'fail' : 'neutral', r.outcome);
    const item = fold({ key, label: [
      h('strong', null, start ? 'Start' : 'Stop'), mono(r.sent_at ? clockOrStamp(r.sent_at) : 'Send unknown'), h('span', null, r.source),
      h('span', { class: 'timing-size' }, r.vm_size),
      h('strong', { class: 'mono' }, duration(r.duration_s)),
      h('span', null, status, r.slow ? pill('warn', 'slow') : null),
      h('span', null, r.tries > 1 ? [mono(r.tries), ' tries'] : null),
      start ? h('span', null, r.cancelled_waiting ? 'Cancelled after ' : 'Job wait ', mono(duration(r.wait_s))) : null,
    ], body: steps(r) });
    // The status, send time and duration can all change on refresh.
    item.firstChild.dataset.key = key;
    return h('div', { class: 'timing-event' }, item);
  });
  const earlier = fold({ key: 'earlier-actions:' + m.id, label: 'Earlier actions', body: rows.slice(6) });
  return panel('Recent starts and stops', h('div', { class: 'timing timing-history' }, rows.slice(0, 6), earlier), {
    flush: true, right: [h('span', { class: 'small muted' }, 'Polls can lag by minutes'), infoTip([
      'Times are relative to the first send. Polling can add several minutes. A dash means unknown.',
      'Start ends at the first runner seen online. Stop ends at deallocation.',
      'Job wait runs from GitHub creating the triggering job, or letting it go if it was held, to pickup anywhere or cancellation while waiting.',
    ], { key: 'timing-steps', label: 'About starts and stops' })],
  });
}
