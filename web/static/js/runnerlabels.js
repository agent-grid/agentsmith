import { h, fmtNum } from './dom.js';
import { api } from './api.js';
import { lucide } from './icons/lucide.js';
import { filterPicker } from './filterpicker.js';
import { MAX } from './projectstate.js';
import { isCurrent } from './navstate.js';
import { panel } from './ui.js';

const PARAM = 'runner_labels';
const STORAGE = 'agentsmith.runnerLabels';
const normalize = label => label.trim().toLowerCase();
const valid = label => label && new TextEncoder().encode(label).length <= 256 && !/[\u0000-\u001f\u007f-\u009f,]/.test(label);
const parse = value => [...new Set((value || '').split(',').map(normalize).filter(valid))].sort().slice(0, MAX);

function stored() {
  try { return localStorage.getItem(STORAGE); } catch { return ''; }
}

function remember(value) {
  try {
    if (value) localStorage.setItem(STORAGE, value); else localStorage.removeItem(STORAGE);
  } catch { /* the URL still carries the filter */ }
}

export async function selection(ctx, repos) {
  const entry = history.state && history.state.runnerLabels;
  const raw = ctx.query.get(PARAM) ?? (typeof entry === 'string' ? entry : stored());
  const selected = parse(raw);
  const value = selected.join(',');
  if (isCurrent(ctx.nav)) {
    if (value) ctx.query.set(PARAM, value); else ctx.query.delete(PARAM);
    const base = location.hash.split('?')[0];
    const qs = ctx.query.toString().replace(/%2F/gi, '/').replace(/%2C/gi, ',');
    const url = qs ? `${base}?${qs}` : base;
    if (url !== location.hash || entry !== value) {
      history.replaceState({ ...history.state, runnerLabels: value }, '', url);
    }
    remember(value);
  }
  const snapshot = await api.runnerLabels(repos, selected);
  const options = [...new Set([...snapshot.options, ...selected])].sort();
  return { selected, options, matching: snapshot.matching, byMachine: snapshot.by_machine };
}

let refocus = false;
function apply(ctx, labels) {
  refocus = true;
  const value = [...labels].sort().join(',');
  remember(value);
  const before = location.hash;
  ctx.setQuery({ [PARAM]: value });
  if (before === location.hash) ctx.reload();
}

const caption = labels => labels.length === 1 ? labels[0] : labels.length ? `${labels.length} labels` : 'All labels';

export function picker(ctx, sel) {
  if (!sel || !sel.options.length) return null;
  const node = filterPicker(ctx, {
    key: 'runner-labels', kind: 'label', itemName: 'labels', icon: 'tag',
    options: sel.options, selected: sel.selected, caption: caption(sel.selected),
    onApply: labels => apply(ctx, labels), refocus,
  });
  refocus = false;
  return node;
}

function chip(ctx, sel) {
  if (!sel || !sel.selected.length) return null;
  return h('ul', { class: 'chip-list', 'aria-label': 'Runner label filter' }, h('li', { class: 'chip' },
      h('span', { class: 'chip-k' }, 'Labels:'),
      h('span', { class: 'chip-v', title: sel.selected.join(', ') }, sel.selected.join(', ')),
      h('button', {
        type: 'button', class: 'chip-x', 'aria-label': 'Clear the label filter', title: 'Clear',
        onclick: () => apply(ctx, []),
      }, lucide('x', { size: 12 }))));
}

export function chips(ctx, project, labels) {
  const active = chip(ctx, labels);
  if (!active) return project;
  if (project?.classList.contains('filter-chips')) {
    project.appendChild(active);
    return project;
  }
  return h('div', { class: 'filter-chips proj-chip' }, project, active);
}

export function requested(have, selected) {
  const labels = new Set((have || []).map(normalize));
  return selected.every(label => labels.has(label));
}

export function summary(sel, waiting) {
  if (!sel || !sel.selected.length) return null;
  const counts = sel.matching;
  const groups = (waiting && waiting.groups || []).filter(g => requested(g.labels, sel.selected));
  const jobs = groups.reduce((sum, g) => sum + g.jobs, 0);
  return panel('Matching runners now', h('div', null,
    h('div', null, counts.total
      ? `${fmtNum(counts.total)} matching · ${fmtNum(counts.online)} online · ${fmtNum(counts.busy)} busy · ${fmtNum(counts.reserved)} reserved`
      : 'No runners match all selected labels and projects.'),
    waiting ? h('div', { class: 'small' }, `${fmtNum(jobs)} waiting ${jobs === 1 ? 'job requests' : 'jobs request'} all selected labels.`) : null,
    h('div', { class: 'small muted' }, 'Other figures keep their project or fleet scope.')));
}
