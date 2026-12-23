// On-demand cloud runners (SPEC.md §3.7): the Settings card and the Overview
// panel. The server decides and matches; this only puts it in words. This
// version has the dry run only: nothing here can start a VM.
import { h, fmtDur, fmtNum } from './dom.js';
import * as kit from './kit/index.js';
import * as ui from './ui.js';
import { withIcon } from './icons/lucide.js';
import { burstStatus } from './burststatus.js';
import { clockOrStamp } from './clock.js';
import { asOfClock, staleLine, waitsTo } from './stale.js';
import { noAgentUnknownWords, oldListWords } from './waiting.js';

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;

// Why a label set gets fewer VMs than it has overdue jobs, in words.
const REASONS = {
  not_overdue: 'Not waiting long enough yet',
  public_repo: 'Public repositories get no on-demand VMs',
  no_pool: 'Not allowed in Settings',
  idle_runner: 'Left to your free runners',
  max_vms: 'VM limit reached',
  hours_cap: 'The day\'s VM-hours are used',
  spend_cap: 'The day\'s spend limit is reached',
  stale: 'GitHub was not read recently',
};
export const burstReason = code => (code ? REASONS[code] || code : '');

// Jobs left waiting: "more" only beside jobs that would get a VM.
const left = (n, served) => (served ? plural(n, 'more job', 'more jobs') : plural(n, 'job', 'jobs'));

const usd = v => `$${Number(v).toFixed(2)}`;

// The panel's notes: now, the last 24 hours, and what the count can't see.
export function burstWords(b) {
  const now = `${b.wanted ? `Would run ${plural(b.wanted, 'cloud VM', 'cloud VMs')} now` : 'Would run no cloud VM now'}${
    b.reason ? ` (${burstReason(b.reason).replace(/^(?!GitHub|VM)[A-Z]/, c => c.toLowerCase())})` : ''}.${
    b.unserved ? ` ${left(b.unserved, b.wanted)} would still wait.` : ''}${
    b.earlier_read ? ` ${b.earlier_read.jobs} of the waiting jobs ${b.earlier_read.jobs === 1 ? 'was' : 'were'} last read ${clockOrStamp(b.earlier_read.read_at)}.` : ''}`;
  const n = b.existing_no_agent || 0;
  const exist = n ? ` ${plural(n, 'runner', 'runners')} without an agent already ${n === 1 ? 'has' : 'have'} these labels: counted as ${n === 1 ? 'a VM that exists' : 'VMs that exist'}, within your VM limit.` : '';
  const unread = noAgentUnknownWords(b.no_agent_unknown), old = oldListWords(b);
  const unseen = [unread ? `${unread}. So this may ask for more VMs than you need.` : null,
    old && b.reason !== 'stale' ? `${old}, and those on it are not counted here. So this may ask for more VMs than you need.` : null].filter(Boolean);
  const d = b.day;
  if (!d || !d.hours_covered) return [now + exist, 'Nothing recorded yet for the last 24 hours.', ...unseen];
  const part = d.hours_covered < 23.5 ? `, from the ${fmtNum(d.hours_covered, 1)} h recorded` : '';
  return [now + exist, `Last 24 hours: at most ${plural(d.peak_vms, 'VM', 'VMs')} at once, about ${fmtNum(d.vm_hours, 1)} VM-hours${part}, about ${usd(d.usd)} of the ${usd(b.max_usd_per_day)} a day allowed.${
    d.peak_unserved ? ` At the worst moment ${left(d.peak_unserved, d.peak_vms)} would still have waited.` : ''}`, ...unseen];
}

// burstPanel is the Overview's panel; null while burst is off. fleetWide is
// the page's "fleet-wide" tag under a project or runner filter, which never
// narrows it. st: staleSync, while the waiting jobs are only last known; waits
// are then as they were at the last sync.
export function burstPanel(b, fleetWide = null, st = null) {
  if (!b) return null;
  const at = waitsTo(st);
  const chips = labels => h('span', { class: 'cap-labels', title: labels.join(', ') }, labels.slice(0, 8).map(l => h('span', { class: 'chip' }, l)),
    labels.length > 8 ? h('span', { class: 'muted small' }, `and ${labels.length - 8} more`) : null);
  const cols = [
    { label: 'Jobs ask for', cell: g => chips(g.labels) },
    { label: 'Repository', cell: g => h('span', { class: 'mono' }, g.repo) },
    { label: st ? 'Waiting, last known' : 'Waiting', num: true, cell: g => String(g.waiting) },
    { label: 'Too long', full: 'Waiting too long', num: true, cell: g => String(g.overdue) },
    { label: st ? 'Oldest wait, last known' : 'Oldest wait', num: true, cell: g => {
      const wait = fmtDur(Math.max(0, (at - Date.parse(g.oldest_created_at)) / 1000));
      return st ? h('span', { title: `Had waited ${wait} ${asOfClock(st)}` }, wait) : wait;
    } },
    { label: 'VMs', full: 'Cloud VMs it would run', num: true, cell: g => String(g.wanted) },
    { label: 'Why not more', cell: g => burstReason(g.reason) || kit.dash() },
  ];
  let table = null;
  if (b.groups.length) {
    table = ui.table(cols, b.groups, { rowKey: g => `burst:${g.repo}:${g.labels.join(',')}`.toLowerCase() });
    for (const [k, v] of [['tabindex', '0'], ['role', 'region'], ['aria-label', 'On-demand runners, table']]) table.setAttribute(k, v);
  }
  return h('section', { class: 'panel capability-panel', 'data-scope': 'panel:On-demand runners' },
    h('div', { class: 'panel-head' }, h('h2', null, 'On-demand runners'), h('span', { class: 'tag' }, 'Dry run'), fleetWide,
      kit.infoTip([
        'What would start for the jobs waiting now. No VM is created and nothing is spent.',
        'One VM per job that has waited too long, oldest first, up to your limits. Each of your free runners that can take one of these jobs saves one VM.',
        'Online runners that GitHub lists and no agent reports count too: an idle one takes a job, and one with the labels of an allowed set counts as a VM that exists.',
        'VM-hours and money are estimates: the number of VMs over time, at the hourly price in Settings. Not a bill. Jobs on GitHub-hosted labels and jobs that name no label are left out.',
      ], { label: 'About on-demand runners', key: 'burst' }),
      h('span', { class: 'spacer', style: 'flex:1' }), h('a', { class: 'small', href: '#/settings?burst=1' }, 'Settings')),
    h('div', { class: 'panel-body flush' }, table,
      st ? h('div', { class: 'small cap-note', 'data-scope': 'burst-stale' }, `Waiting jobs: ${staleLine(st)}`) : null,
      burstWords(b).map(t => h('div', { class: 'small cap-note', 'data-scope': 'burst-note' }, t))));
}

// The server's default limits (api.DefaultBurstSettings).
const LIMITS = { max_vms: 6, max_usd_per_day: 10, max_vm_hours_per_day: 48 };

// raisedLimits says that a dry run's limits are above the defaults, as they
// are while the real demand is measured; '' when they are not.
export function raisedLimits(b) {
  if (b.mode !== 'dry_run' || !Object.keys(LIMITS).some(k => b[k] > LIMITS[k])) return '';
  const say = x => `${plural(x.max_vms, 'VM', 'VMs')} at once, ${usd(x.max_usd_per_day)} and ${fmtNum(x.max_vm_hours_per_day, 0)} VM-hours a day`;
  return `These limits are raised for measuring: ${say(b)}. The defaults are ${say(LIMITS)}. A dry run spends nothing, but lower them before cloud VMs can be turned on.`;
}

const MAX_POOLS = 10;
const split = v => v.split(/[\s,]+/).filter(Boolean);

// burstCard is the Settings card, saved whole with PATCH {burst}.
export function burstCard(store, ctx) {
  const status = burstStatus(ctx);
  const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite' });
  const say = (kind, text) => { msg.className = `msg ${kind}`; msg.textContent = text; };
  const b = store.st.burst;
  const mode = h('select', { id: 'burst-mode' },
    [['off', 'Off'], ['dry_run', 'Dry run: show what would start'], ...(b.mode === 'on' ? [['on', 'On']] : [])].map(([v, t]) => h('option', { value: v, selected: v === b.mode }, t)));
  // A number field in a friendlier unit than the API's.
  const num = (id, label, value, min, max, per = 1, help) => {
    const input = h('input', { id: `burst-${id}`, type: 'number', value: String(value / per), min: String(min), max: String(max), step: id === 'max' ? '1' : 'any', required: true });
    return { field: h('div', { class: 'field' }, h('label', { for: `burst-${id}` }, label), input, help ? h('div', { class: 'help' }, help) : null),
      get: () => (per === 1 ? Number(input.value) : Math.round(Number(input.value) * per)) };
  };
  const f = {
    max_vms: num('max', 'VMs at once, at most', b.max_vms, 1, 50),
    wait_s: num('wait', 'Wait before starting one, minutes', b.wait_s, 1, 360, 60),
    max_lifetime_s: num('life', 'Longest life of a VM, hours', b.max_lifetime_s, 0.5, 24, 3600, 'Not used by the dry run.'),
    idle_timeout_s: num('idle', 'Delete an unused VM after, minutes', b.idle_timeout_s, 2, 60, 60, 'Not used by the dry run.'),
    max_usd_per_day: num('usd', 'Spend a day, at most, US$', b.max_usd_per_day, 1, 1000),
    vm_usd_per_hour: num('price', 'Price of a VM an hour, US$', b.vm_usd_per_hour, 0.01, 50, 1, 'Used for every estimate. Enter your provider\'s price for your VM size and region.'),
    max_vm_hours_per_day: num('hours', 'VM-hours a day, at most', b.max_vm_hours_per_day, 1, 480),
  };
  const list = h('div', { class: 'burst-pools' });
  const none = h('p', { class: 'muted small' }, 'None yet, so nothing would start.');
  const add = h('button', { class: 'btn small', type: 'button', id: 'burst-add' }, withIcon('plus', 'Add jobs'));
  const sync = () => { none.hidden = list.children.length > 0; add.disabled = list.children.length >= MAX_POOLS; };
  let seq = 0;
  const row = (p = { repos: [], labels: [], group: '' }) => {
    const n = ++seq;
    const text = (cls, label, value, placeholder) => h('div', { class: 'field' }, h('label', { for: `burst-${cls}-${n}` }, label),
      h('input', { id: `burst-${cls}-${n}`, class: `mono pool-${cls}`, type: 'text', value, placeholder, autocomplete: 'off', spellcheck: 'false' }));
    const remove = h('button', { class: 'btn ghost small', type: 'button', 'aria-label': 'Remove these jobs' }, withIcon('trash-2', 'Remove'));
    const el = h('div', { class: 'burst-pool' }, text('repos', 'Repositories', p.repos.join(', '), 'acme/web, acme/api'),
      text('labels', 'Labels', p.labels.join(', '), 'self-hosted, linux, x64'), text('group', 'Runner group', p.group, 'ci'), remove);
    remove.addEventListener('click', () => { el.remove(); sync(); add.focus(); });
    list.appendChild(el);
    sync();
    return el;
  };
  (b.pools || []).forEach(p => row(p));
  sync();
  add.addEventListener('click', () => row().querySelector('input').focus());

  const raised = h('div', { class: 'banner warn small burst-raised', 'data-scope': 'burst-raised' });
  const sayRaised = x => { raised.textContent = raisedLimits(x); raised.hidden = !raised.textContent; };
  sayRaised(b);

  const form = h('form', { novalidate: true },
    h('div', { class: 'field' }, h('label', { for: 'burst-mode' }, 'Mode'), mode),
    h('div', { class: 'burst-nums' }, f.max_vms.field, f.wait_s.field, f.max_usd_per_day.field),
    raised,
    h('div', { class: 'row' }, h('h3', null, 'Jobs that may use them'), kit.infoTip([
      'Only these repositories and labels. A job matches when all its labels are in the list. Public repositories get no on-demand VMs.',
      'The runner group is the organization\'s group that VMs would join. The dry run does not use it: GitHub does not say which group a job names.',
    ], { label: 'About jobs that may use them', key: 'settings:burst-pools' })),
    list, none, h('div', { class: 'row' }, add),
    kit.fold({ key: 'settings:burst-limits', label: 'More limits',
      body: h('div', { class: 'burst-nums' }, f.max_lifetime_s.field, f.idle_timeout_s.field, f.max_vm_hours_per_day.field, f.vm_usd_per_hour.field) }),
    h('div', { class: 'row' }, store.button(h('button', { class: 'btn', type: 'submit', id: 'burst-save' }, 'Save')), msg));
  form.addEventListener('submit', async e => {
    e.preventDefault();
    const value = c => el => el.querySelector(`.pool-${c}`).value.trim();
    const out = { mode: mode.value, pools: [...list.children].map(el => ({ repos: split(value('repos')(el)), labels: split(value('labels')(el)), group: value('group')(el) })) };
    for (const [k, x] of Object.entries(f)) out[k] = x.get();
    if (!Number.isInteger(out.max_vms)) {
      say('err', 'VMs at once must be a whole number.');
      return;
    }
    try {
      await store.burst(out);
      sayRaised(out);
      status.refresh();
      say('ok', out.mode === 'off' ? 'Saved.' : 'Saved. The Overview shows what would start.');
    } catch (err) {
      say('err', err.message);
    }
  });
  return h('section', { class: 'panel', id: 'burst', 'data-scope': 'panel:On-demand runners' },
    h('div', { class: 'panel-head' }, h('h2', null, 'On-demand runners')),
    h('div', { class: 'panel-body' }, status.top,
      h('p', { class: 'panel-lead' }, 'See which cloud VMs would start when jobs wait too long for your own runners. This version only shows it: it can\'t create VMs yet.'),
      form, status.foot));
}
