import { asOf } from './stale.js';
import { clockOrStamp } from './clock.js';
import { h, fmtNum } from './dom.js';
import { api } from './api.js';
import { lucide } from './icons/lucide.js';
import { filterPicker, filteredWords } from './filterpicker.js';
import { isCurrent, replaceCurrent } from './navstate.js';
import { panel } from './ui.js';
import { icon } from './status.js';

const MAX = 20;
const INVENTORY_TIMEOUT_MS = 10000;
const LABELS = { param: 'runner_labels', state: 'runnerLabels', key: 'runner-labels' };
const GROUPS = { param: 'runner_groups', state: 'runnerGroups', key: 'runner-groups' };
const normalize = label => label.trim().toLowerCase();
const labelKey = raw => {
  const label = normalize(raw);
  return new TextEncoder().encode(label).length <= 256 && !/[\u0000-\u001f\u007f-\u009f,]/.test(label) ? label : '';
};
function groupKey(raw) {
  const match = /^([a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?):0*([1-9][0-9]{0,18})$/.exec(normalize(raw));
  if (!match) return '';
  const [, owner, id] = match;
  return id.length === 19 && id > '9223372036854775807' ? '' : `${owner}:${id}`;
}
const parse = (value, key) => [...new Set((value || '').split(',').map(key).filter(Boolean))].sort().slice(0, MAX);

function stored(filter) {
  try { return localStorage.getItem(`agentsmith.${filter.state}`); } catch { return ''; }
}

function remember(filter, value) {
  try {
    const key = `agentsmith.${filter.state}`;
    if (value) localStorage.setItem(key, value); else localStorage.removeItem(key);
  } catch { /* the URL still carries the filter */ }
}

function read(ctx, filter, key) {
  const entry = history.state?.[filter.state];
  return parse(ctx.query.get(filter.param) ?? (typeof entry === 'string' ? entry : stored(filter)), key);
}

export function selection(ctx, repos) {
  const selected = read(ctx, LABELS, labelKey);
  const groups = read(ctx, GROUPS, groupKey);
  if (isCurrent(ctx.nav)) {
    const state = { ...history.state };
    for (const [filter, values] of [[LABELS, selected], [GROUPS, groups]]) {
      const value = values.join(',');
      if (value) ctx.query.set(filter.param, value); else ctx.query.delete(filter.param);
      state[filter.state] = value;
      remember(filter, value);
    }
    const base = location.hash.split('?')[0];
    const qs = ctx.query.toString().replace(/%2F/gi, '/').replace(/%2C/gi, ',');
    const url = qs ? `${base}?${qs}` : base;
    if (url !== location.hash || [LABELS, GROUPS].some(f => history.state?.[f.state] !== state[f.state])) {
      replaceCurrent(ctx.nav, state, url);
    }
  }
  const key = JSON.stringify([repos, selected, groups]);
  if (ctx.runnerLabels?.key !== key) {
    // The choices known so far stay until the new inventory is here, so the
    // pickers do not empty or go away after every tick.
    const known = ctx.runnerLabels;
    const sel = {
      key, selected, groups,
      options: [...new Set([...(known?.options || []), ...selected])].sort(),
      groupOptions: known?.groupOptions || new Map(),
    };
    sel.refresh = () => refresh(ctx, sel, repos);
    ctx.runnerLabels = sel;
  }
  const sel = ctx.runnerLabels;
  if (isCurrent(ctx.nav)) sel.refresh();
  return sel;
}

function refresh(ctx, sel, repos) {
  if (sel.pending || !isCurrent(ctx.nav)) return;
  sel.pending = true;
  api.runnerLabels(repos, sel.selected, sel.groups, AbortSignal.timeout(INVENTORY_TIMEOUT_MS)).then(snapshot => {
    if (ctx.runnerLabels !== sel || !isCurrent(ctx.nav)) return;
    const options = snapshot.options || [];
    sel.unreported = sel.selected.filter(label => !options.includes(label));
    sel.options = [...new Set([...options, ...sel.selected])].sort();
    sel.groupOptions = new Map((snapshot.group_options || []).map(option => [groupKey(option.key), option]).filter(([key]) => key));
    sel.groupsStatus = GROUP_STATUS.has(snapshot.groups_status) ? snapshot.groups_status : 'unavailable';
    sel.matching = snapshot.matching;
    sel.byMachine = snapshot.by_machine;
    sel.membershipAsOf = snapshot.membership_as_of || '';
    sel.loaded = true;
    sel.failed = false;
  }).catch(() => {
    if (isCurrent(ctx.nav)) sel.failed = true;
  }).finally(() => {
    sel.pending = false;
    if (ctx.runnerLabels === sel && isCurrent(ctx.nav)) ctx.repaint?.();
  });
}

const GROUP_STATUS = new Map([
  ['available', ''],
  ['partial', 'Runner group inventory is incomplete. Some matches may be missing.'],
  ['stale', 'Runner group inventory is stale. Showing matches from the last verified membership.'],
  ['unavailable', 'Runner group inventory is unavailable.'],
]);

// Old evidence is only about which runners are in a group; their states come
// from the agents (#507).
function groupStatusWords(sel) {
  const text = GROUP_STATUS.get(sel.groupsStatus);
  return text && sel.groupsStatus === 'stale' ? `${text} Busy and online counts are live, from the agents.` : text;
}

// "group membership as of 23:21 PT", for kept of a machine's total matching
// runners counted through a membership GitHub has not verified recently.
export function membershipWords(sel, counts) {
  const kept = counts?.membership_last_known || 0;
  if (!kept) return '';
  return `${kept < counts.total ? `${kept} by ` : ''}group membership ${sel.membershipAsOf ? `as of ${clockOrStamp(sel.membershipAsOf)}` : 'as last verified'}`;
}

// The runner group inventory notice as an Overview Warnings row, or null.
export function groupNoticeItem(sel) {
  const text = sel && groupStatusWords(sel);
  if (!text) return null;
  return { key: `runner-groups:${sel.groupsStatus}`, kind: 'warn', what: text };
}

// groupNotice: false leaves the inventory notice out (the Overview shows it
// under Warnings).
export function status(ctx, sel, { groupNotice: withNotice = true } = {}) {
  if (!sel) return null;
  const inventory = sel.groups.length ? 'runner filters' : 'runner labels';
  const subject = sel.groups.length ? 'Runner filters' : 'Runner labels';
  const retry = sel.groups.length ? 'runner filters' : 'labels';
  const groupNotice = withNotice ? groupStatusWords(sel) : '';
  const lines = [];
  if (sel.failed) {
    lines.push(h('div', { class: 'statusline', role: 'status', 'data-scope': 'runner-label-status' },
      h('span', null, sel.loaded ? `${subject} could not refresh. Showing the last results.` : `${subject} could not load.`),
      h('span', { class: 'spacer' }),
      h('button', { type: 'button', class: 'btn small', 'data-key': 'runner-labels:retry', disabled: sel.pending, onclick: () => {
        sel.refresh();
        ctx.repaint?.();
      } }, sel.pending ? `Retrying ${retry}…` : `Retry ${retry}`)));
  } else if (sel.pending) {
    lines.push(h('div', { class: 'statusline', role: 'status', 'data-scope': 'runner-label-status' },
      sel.loaded ? `Refreshing ${inventory}. Showing the last results.` : `Loading ${inventory}…`));
  } else if (sel.loaded && !sel.options.length) {
    lines.push(h('div', { class: 'statusline', role: 'status' }, 'No runner labels reported.'));
  }
  if (groupNotice) lines.push(h('div', { class: 'statusline', role: 'status' }, groupNotice));
  return lines.length ? h('div', null, lines) : null;
}

let refocus;
function apply(ctx, filter, values, { replace = false, said } = {}) {
  if (!isCurrent(ctx.nav)) return;
  refocus = ctx.openFilter ? undefined : filter;
  const value = [...values].sort().join(',');
  remember(filter, value);
  ctx.setFilter({ [filter.param]: value }, { replace, said });
}

const caption = labels => labels.length === 1 ? labels[0] : labels.length ? `${labels.length} labels` : 'All labels';

export function picker(ctx, sel) {
  if (!sel || !sel.options.length) return null;
  return pickerFor(ctx, LABELS, {
    kind: 'label', itemName: 'labels', icon: 'tag', options: sel.options,
    selected: sel.selected, unreported: sel.unreported, caption,
  });
}

const groupName = (sel, key) => sel.groupOptions.get(key)?.name || key;
const missingGroups = sel => sel.loaded ? sel.groups.filter(key => !sel.groupOptions.has(key)) : [];
const missingText = sel => sel.groupsStatus === 'available' ? 'unreported' : 'unverified';

export function groupPicker(ctx, sel) {
  if (!sel) return null;
  const display = key => groupName(sel, key);
  const options = [...new Set([...sel.groupOptions.keys(), ...sel.groups])]
    .sort((a, b) => display(a).localeCompare(display(b)) || a.localeCompare(b));
  return pickerFor(ctx, GROUPS, {
    kind: 'runner group', itemName: 'runner groups', icon: 'server', options, selected: sel.groups,
    caption: keys => keys.length === 1 ? display(keys[0]) : keys.length ? `${keys.length} runner groups` : 'Runner groups',
    selectionLabel: 'Runner groups',
    display, detail: key => sel.groupOptions.get(key)?.owner,
    unreported: missingGroups(sel), missingText: missingText(sel),
    emptyText: GROUP_STATUS.get(sel.groupsStatus) || (sel.pending ? 'Loading runner groups…'
      : sel.failed ? 'Runner groups could not load.' : 'No runner groups reported.'),
  });
}

function pickerFor(ctx, filter, props) {
  const node = filterPicker(ctx, {
    ...props, key: filter.key, limit: MAX, searchAt: 8,
    onApply: (values, how) => apply(ctx, filter, values, { ...how, said: filteredWords(props.kind, values.map(props.display || String)) }),
    refocus: refocus === filter,
  });
  if (refocus === filter) refocus = undefined;
  return node;
}

function chip(ctx, filter, kind, values, missing, missingLabel) {
  if (!values.length) return null;
  const names = values.join(', ');
  return h('ul', { class: 'chip-list', 'aria-label': `Runner ${kind} filter` }, h('li', { class: 'chip' },
    h('span', { class: 'chip-k' }, kind === 'label' ? 'Labels:' : 'Groups:'),
    h('span', { class: 'chip-v', title: names }, names),
    h('button', {
      type: 'button', class: 'chip-x', 'aria-label': `Clear the ${kind} filter`, title: 'Clear', 'data-key': `${filter.key}:clear`,
      onclick: () => apply(ctx, filter, [], { said: filteredWords(kind === 'label' ? 'label' : 'runner group', []) }),
    }, lucide('x', { size: 12 }))),
  missing?.length ? h('li', { class: 'muted small unreported-labels' }, `${missingLabel}: ${missing.join(', ')}`) : null);
}

export function chips(ctx, project, sel) {
  if (!sel) return project;
  const labelChip = chip(ctx, LABELS, 'label', sel.selected, sel.unreported, 'Unreported');
  const groupChip = chip(ctx, GROUPS, 'group', sel.groups.map(key => groupName(sel, key)), missingGroups(sel),
    missingText(sel) === 'unreported' ? 'Unreported groups' : 'Unverified groups');
  if (!labelChip && !groupChip) return project;
  if (project?.classList.contains('filter-chips')) {
    for (const active of [labelChip, groupChip].filter(Boolean)) project.appendChild(active);
    return project;
  }
  return h('div', { class: 'filter-chips proj-chip' }, project, labelChip, groupChip);
}

export function requested(have, selected) {
  const labels = new Set((have || []).map(normalize));
  return selected.every(label => labels.has(label));
}

export function active(sel) {
  return !!(sel?.selected.length || sel?.groups.length);
}

export function complete(sel) {
  return !sel.groups.length || (sel.groupsStatus === 'available' && !sel.failed);
}

export function matchInventory(sel) {
  if (!active(sel) || (sel.groups.length && sel.groupsStatus === 'unavailable')) return null;
  return sel.matching;
}

// What the runner filter picks, after "runners": "in this group", "with these
// labels". Runners are never called "matching": that read as jobs (#649).
export function scopeWords(sel) {
  const g = sel.groups.length, l = sel.selected.length;
  return [g ? (g === 1 ? 'in this group' : 'in these groups') : null, l ? (l === 1 ? 'with this label' : 'with these labels') : null].filter(Boolean).join(' ') || 'in this filter';
}

// The runners of counts that are not online, in two kinds (SPEC §7 "Held on
// purpose"). Held: service stopped on purpose, or on a machine that is
// draining or was stopped on purpose (stoppedMachines: counts of those
// machines, whose runners that are down are held). Offline: the rest, the
// only ones that are a fault.
export function notOnline(counts, stoppedMachines = []) {
  const down = c => Math.max(0, c.total - c.online - (c.stopped || 0) - (c.draining || 0) - (c.unknown || 0));
  const machine = stoppedMachines.reduce((a, c) => a + down(c), 0);
  const why = [[counts.stopped || 0, 'service stopped'], [counts.draining || 0, 'machine draining'], [machine, 'machine stopped']].filter(([n]) => n > 0);
  const held = why.reduce((a, [n]) => a + n, 0);
  return { held, offline: down(counts) - machine, why: why.length === 1 ? why[0][1] : why.map(([n, w]) => `${fmtNum(n)} ${w}`).join(', ') };
}

// The line of counts: "65 runners in this group · 60 online · 47 busy · 3
// held on purpose (service stopped) · 2 offline". Held is neutral; only
// offline has the warning colour, a shape and its word.
function countsLine(sel, counts, stoppedMachines) {
  const { held, offline, why } = notOnline(counts, stoppedMachines);
  const parts = [`${fmtNum(counts.total)} ${counts.total === 1 ? 'runner' : 'runners'} ${scopeWords(sel)}`, `${fmtNum(counts.online)} online`, `${fmtNum(counts.busy)} busy`,
    counts.reserved ? `${fmtNum(counts.reserved)} reserved` : null,
    held ? h('span', { class: 'runners-held', 'data-scope': 'runners-held' }, `${fmtNum(held)} held on purpose `, h('span', { class: 'muted' }, `(${why})`)) : null,
    offline ? h('span', { class: 'flag warn', 'data-scope': 'runners-offline' }, icon('warn'), ` ${fmtNum(offline)} offline`) : held ? h('span', { 'data-scope': 'runners-offline' }, '0 offline') : null,
    counts.unknown ? `${fmtNum(counts.unknown)} status unknown` : null];
  return h('div', { class: 'runners-line', 'data-scope': 'runners-line' }, parts.filter(Boolean).flatMap((p, i) => (i ? [' · ', p] : [p])));
}

// note: what the page's other figures cover (Overview: its runner scope).
// machines: the page's machine list when it has one, for those stopped on
// purpose (Machine.stopped).
export function summary(sel, waiting, note = 'Other figures keep their project or fleet scope.', machines = []) {
  if (!active(sel)) return null;
  const counts = matchInventory(sel);
  const groups = (waiting && waiting.groups || []).filter(g => requested(g.labels, sel.selected));
  const jobs = groups.reduce((sum, g) => sum + g.jobs, 0);
  let result = sel.pending && !sel.loaded ? 'Loading runners…' : 'Runner counts unavailable.';
  if (counts?.total) {
    result = countsLine(sel, counts, (Array.isArray(machines) ? machines : []).filter(m => m.stopped && Object.hasOwn(sel.byMachine || {}, m.id)).map(m => sel.byMachine[m.id]));
  } else if (counts && complete(sel)) {
    result = sel.groups.length ? 'No runners match the selected filters.' : 'No runners match all selected labels and projects.';
  }
  // They might match: said apart, never as no match.
  const n = counts?.labels_unknown || 0;
  if (n && !counts.total && complete(sel)) result = 'No runner is known to match the selected filters.';
  // Membership GitHub has not verified recently: the runners are live, the
  // group they are counted through is last known.
  const kept = counts?.membership_last_known || 0;
  const old = waiting && waiting.stale;
  const line = !old ? `${fmtNum(jobs)} waiting ${jobs === 1 ? 'job requests' : 'jobs request'} all selected labels.`
    : waiting.as_of ? `${fmtNum(jobs)} ${jobs === 1 ? 'job' : 'jobs'} waiting ${asOf(waiting.as_of)}, requested all selected labels; GitHub sync is not current.`
      : 'Waiting jobs that request these labels are not known: GitHub has not synced yet.';
  return panel(`Runners ${scopeWords(sel)} now`, h('div', null, typeof result === 'string' ? h('div', null, result) : result,
    counts?.total ? h('div', { class: 'small muted', 'data-scope': 'labels-source' }, `Runner states are live, from the agents.${kept ? ` ${kept === counts.total ? 'Runner group membership is' : `For ${fmtNum(kept)} of them, runner group membership is`} as GitHub last verified it${sel.membershipAsOf ? `, ${asOf(sel.membershipAsOf)}` : ''}.` : ''}`) : null,
    n ? h('div', { class: 'small' }, `${fmtNum(n)}${counts.total ? ' more' : ''} might match: ${n === 1 ? 'its' : 'their'} labels are not known.`) : null,
    waiting && sel.selected.length ? h('div', { class: 'small', 'data-scope': 'labels-waiting' }, line) : null,
    h('div', { class: 'small muted' }, note)));
}
