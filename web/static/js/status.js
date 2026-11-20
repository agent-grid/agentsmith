// Status pills: every status has its own shape and a word, never colour alone.
import { h, s } from './dom.js';

// Shapes are 10x10 SVGs drawn with currentColor.
const SHAPES = {
  // filled circle
  pass: () => [s('circle', { cx: 5, cy: 5, r: 4, fill: 'currentColor' })],
  // X
  fail: () => [s('path', { d: 'M1.5 1.5 L8.5 8.5 M8.5 1.5 L1.5 8.5', stroke: 'currentColor', 'stroke-width': 2, 'stroke-linecap': 'round' })],
  // play triangle
  running: () => [s('path', { d: 'M2 1 L9 5 L2 9 Z', fill: 'currentColor' })],
  // hollow circle
  queued: () => [s('circle', { cx: 5, cy: 5, r: 3.5, fill: 'none', stroke: 'currentColor', 'stroke-width': 1.5 })],
  // triangle with notch
  warn: () => [s('path', { d: 'M5 0.8 L9.5 9 L0.5 9 Z', fill: 'currentColor' })],
  // hollow square
  offline: () => [s('rect', { x: 1.5, y: 1.5, width: 7, height: 7, fill: 'none', stroke: 'currentColor', 'stroke-width': 1.5 })],
  // short bar
  cancelled: () => [s('rect', { x: 1, y: 4, width: 8, height: 2, fill: 'currentColor' })],
  // chevrons
  skipped: () => [s('path', { d: 'M1.5 2 L4.5 5 L1.5 8 M5.5 2 L8.5 5 L5.5 8', fill: 'none', stroke: 'currentColor', 'stroke-width': 1.4 })],
  // diamond
  neutral: () => [s('path', { d: 'M5 1 L9 5 L5 9 L1 5 Z', fill: 'none', stroke: 'currentColor', 'stroke-width': 1.4 })],
};

export function icon(kind) {
  const make = SHAPES[kind] || SHAPES.neutral;
  return s('svg', { width: 10, height: 10, viewBox: '0 0 10 10', 'aria-hidden': 'true' }, make());
}

export function pill(kind, word, title) {
  return h('span', { class: ['pill', kind], title: title || word }, icon(kind), h('span', { class: 'word' }, word));
}

// Job status → [kind, word]. Status and conclusion are GitHub's values.
export function jobState(job) {
  const st = job.status;
  if (st === 'in_progress') return ['running', 'running'];
  if (st === 'queued' || st === 'waiting' || st === 'pending' || st === 'requested') return ['queued', st === 'queued' ? 'queued' : st];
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

export function machinePill(status) {
  if (status === 'busy') return pill('running', 'busy');
  if (status === 'online') return pill('pass', 'online');
  if (status === 'offline') return pill('offline', 'offline');
  return pill('neutral', status || 'unknown');
}

export function runnerPill(r, machineOnline = true) {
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

export function ranOnWord(job) {
  if (job.ran_on === 'fleet') return job.machine_name || 'fleet';
  if (job.ran_on === 'hosted') return 'GitHub-hosted';
  if (job.ran_on === 'other') return 'other (unclassified)';
  return '';
}
