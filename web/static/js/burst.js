// On-demand cloud runners (SPEC.md §3.7): the Settings card, the panel below
// it with what a dry run would do, and the Overview's line about that. The
// server decides and matches; this only puts it in words. This version has the
// dry run only: nothing here can start a VM.
import { h, fmtNum } from './dom.js';
import * as kit from './kit/index.js';
import * as ui from './ui.js';
import { api } from './api.js';
import { withIcon } from './icons/lucide.js';
import { azureFold, azureLabel } from './burstazure.js';
import { burstStatus } from './burststatus.js';
import { confirmPassword } from './confirmpw.js';
import { clockOrStamp } from './clock.js';
import { staleLine, staleSync } from './stale.js';
import { noAgentUnknownWords, oldListWords } from './waiting.js';

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;

const usd = v => `$${Number(v).toFixed(2)}`;
const minutes = s => `${+(s / 60).toFixed(2)} min`;

// Each limit as a reader knows it, and the field of the card that sets it.
const LIMIT = {
  max_vms: b => [`${plural(b.max_vms, 'VM', 'VMs')} at once`, '“VMs at once, at most”'],
  hours_cap: b => [`${plural(b.max_vm_hours_per_day, 'VM-hour', 'VM-hours')} a day`, '“VM-hours a day, at most”, under “More limits”'],
  spend_cap: b => [`${usd(b.max_usd_per_day)} a day`, '“Spend a day, at most, US$”'],
};

// burstReason is what a row (BurstGroup) says about its number of VMs. set:
// the saved settings.
export function burstReason(g, set) {
  const free = g.overdue - g.wanted;
  switch (g.reason) {
    case undefined: case '': return g.wanted === 1 ? 'One for the job that waited that long.' : 'One for each job that waited that long.';
    case 'not_overdue': return `No job has waited over ${minutes(set.wait_s)} yet.`;
    case 'public_repo': return 'Public repositories get no cloud VMs.';
    case 'no_pool': return 'This repository with these labels is not in the list “Jobs that may use them” above.';
    case 'idle_runner': return free === 1 ? 'A free runner of yours can take 1 of these jobs.' : `Free runners of yours can take ${free} of these jobs.`;
    case 'max_vms': return `Your limit of ${LIMIT.max_vms(set)[0]} allows no more.`;
    case 'hours_cap': case 'spend_cap': return `Your limit of ${LIMIT[g.reason](set)[0]} would be used up.`;
    case 'stale': return 'GitHub was not read recently.';
    default: return g.reason;
  }
}

// atMost goes before n VMs when they may be too many: runners without an agent
// can be missing from the count (burstWords says why).
const atMost = (b, n) => (n && (noAgentUnknownWords(b.no_agent_unknown) || oldListWords(b)) ? (n === 1 ? 'at most ' : 'up to ') : '');

// startNow: how many VMs would start, for jobs that waited so long.
const startNow = (b, st, long) => (st || b.reason === 'stale' ? 'How many cloud VMs would start now is not known: the list of waiting jobs is not up to date.'
  : `If cloud VMs were turned on, ${b.wanted ? `${atMost(b, b.wanted)}${b.wanted} would start now for ${b.wanted === 1 ? 'a job that has' : 'jobs that have'} waited ${long}` : 'none would start now'}.`);

// burstWords is the panel in sentences: how many VMs would start, which goes
// above the table, then what holds the rest back, what the last 24 hours would
// have cost, and what the numbers can't see. set: the saved settings.
export function burstWords(b, set, st = null) {
  const out = [`${startNow(b, st, `over ${minutes(set.wait_s)}`)} This is a dry run: nothing is started and nothing is spent.${b.as_of ? ` Read at ${clockOrStamp(b.as_of)}.` : ''}`];
  const [limit, field] = LIMIT[b.reason]?.(set) || [];
  if (b.unserved && limit) out.push(`${plural(b.unserved, b.wanted ? 'more job' : 'job', b.wanted ? 'more jobs' : 'jobs')} would keep waiting, because your limit is ${limit}${b.reason === 'max_vms' ? '' : ' and the last 24 hours would have used it up'}. To change it, see ${field} above.`);
  const n = b.existing_no_agent || 0;
  if (n) out.push(`${n === 1 ? '1 runner has the labels of your cloud VMs but no AgentSmith agent. It counts' : `${n} runners have the labels of your cloud VMs but no AgentSmith agent. They count`} toward your limit of ${LIMIT.max_vms(set)[0]}.`);
  const d = b.day;
  if (!d || !d.hours_covered) out.push('Nothing was recorded in the last 24 hours, so there is no cost to show.');
  else out.push(`${d.peak_vms ? `The last 24 hours would have cost about ${usd(d.usd)}; your limit is ${usd(b.max_usd_per_day)} a day. That is ${fmtNum(d.vm_hours, 1)} VM-hours (the hours of all VMs added up), with at most ${plural(d.peak_vms, 'VM', 'VMs')} at once.` : 'In the last 24 hours no cloud VM would have started.'}${
    d.peak_unserved ? ` Your limits would have kept up to ${plural(d.peak_unserved, 'job', 'jobs')} waiting at a time.` : ''}${
    d.hours_covered < 23.5 ? ` Only ${fmtNum(d.hours_covered, 1)} of the 24 hours were recorded, so the real numbers may be higher.` : ''}`);
  if (b.earlier_read) out.push(`${b.earlier_read.jobs} of the waiting jobs ${b.earlier_read.jobs === 1 ? 'was' : 'were'} last seen on GitHub at ${clockOrStamp(b.earlier_read.read_at)} and may have started since.`);
  const unread = noAgentUnknownWords(b.no_agent_unknown), old = oldListWords(b);
  if (unread) out.push(`${unread}. So fewer VMs may be enough.`);
  if (old && b.reason !== 'stale') out.push(`${old}, and those on it are not counted here. So fewer VMs may be enough.`);
  return out;
}

// dryRunLine is the last line of the Overview, for somebody who does not know
// the feature; null while there is no dry run. st: staleSync. filtered: a
// project or runner filter is on, which never narrows the decision.
export function dryRunLine(b, st = null, filtered = false) {
  if (!b || b.mode !== 'dry_run') return null;
  return h('p', { class: 'small muted', 'data-scope': 'on-demand-line' }, `${startNow(b, st, 'too long')}${filtered ? ' This is for the whole fleet, whatever the filter.' : ''} Dry run: nothing is started. `,
    h('a', { href: '#/settings?burst=dry_run' }, 'Details'));
}

// burstDetail is what the dry run would do: how many VMs would start, for which
// jobs, and the notes. set: the saved settings. st: staleSync, while the waiting
// jobs are only last known; how long they waited is then as of the last sync.
export function burstDetail(b, set, st = null) {
  const unknown = st || b.reason === 'stale';
  const cols = [
    { label: 'Repository and labels', cell: g => [h('div', { class: 'mono' }, g.repo),
      h('span', { class: 'cap-labels', title: g.labels.join(', ') }, g.labels.slice(0, 8).map(l => h('span', { class: 'chip' }, l)),
        g.labels.length > 8 ? h('span', { class: 'muted small' }, `and ${g.labels.length - 8} more`) : null)] },
    { label: `Waited over ${minutes(set.wait_s)}${st ? ', last known' : ''}`, cell: g => `${g.overdue} of ${plural(g.waiting, 'job', 'jobs')}` },
    { label: 'Would start', cell: g => (unknown ? 'Not known' : g.wanted ? `${atMost(b, g.wanted)}${plural(g.wanted, 'VM', 'VMs')}` : 'No VM') },
    { label: 'Why', cls: 'burst-why', cell: g => burstReason(g, set) },
  ];
  const note = scope => t => h('div', { class: 'small cap-note', 'data-scope': scope }, t);
  const [now, ...rest] = burstWords(b, set, st).map(note('burst-note'));
  let table = null;
  if (b.groups.length) {
    table = ui.table(cols, b.groups, { rowKey: g => `burst:${g.repo}:${g.labels.join(',')}`.toLowerCase(), cls: 'burst-vms' });
    for (const [k, v] of [['tabindex', '0'], ['role', 'region'], ['aria-label', 'What would start, table']]) table.setAttribute(k, v);
  } else if (!unknown) table = note('burst-none')('No waiting job could use a cloud VM.');
  return [now, table, st ? note('burst-stale')(`Waiting jobs: ${staleLine(st)}`) : null, ...rest].filter(Boolean);
}

// dryRunPanel is the Settings panel below the card, hidden unless the saved
// mode is the dry run. It reads the Overview, again after each save of the card
// that changed something. leave() takes the focus when the panel goes away. It
// is { el, first }; first resolves once the first read is done, or none is due.
export function dryRunPanel(store, leave = () => {}) {
  const body = h('div', { class: 'panel-body flush' });
  const el = h('section', { class: 'panel capability-panel', id: 'burst-dry-run', tabindex: '-1', 'data-scope': 'panel:What would start' },
    h('div', { class: 'panel-head' }, h('h2', null, 'What would start'), h('span', { class: 'tag' }, 'Dry run'),
      kit.infoTip([
        'One cloud VM for each job that has waited too long, oldest first, up to your limits. A free runner of yours that can take one of these jobs saves a VM.',
        'Online runners that GitHub lists and no AgentSmith agent reports count too: a free one takes a job, and one with the labels of your cloud VMs counts as one of them.',
        'The cost is an estimate, not a bill: the hours VMs would have run, at “Price of a VM an hour” under “More limits”.',
        'Jobs on GitHub-hosted labels and jobs that name no label are left out.',
      ], { label: 'About on-demand runners', key: 'burst' })),
    body);
  let turn = 0, saved = '';
  const hide = on => {
    if (on && el.contains(document.activeElement)) leave();
    el.hidden = on;
  };
  const show = kids => {
    if (body.contains(document.activeElement)) el.focus(); // it goes away
    body.replaceChildren(...kids);
  };

  async function read() {
    const mine = ++turn;
    // As high as before, so that nothing on the page moves meanwhile; at first
    // about as high as two or three rows and the notes.
    body.style.minHeight = `${body.offsetHeight || 200}px`;
    show([kit.emptyState({ text: 'Reading what would start…', inline: true })]);
    let kids = null;
    try {
      // The decision is the same for each window. The settings are read with it:
      // those of the page may be older, when somebody else changed them.
      const [{ burst, github }, set] = await Promise.all([api.overview('1h'), api.settings()]);
      if (burst && burst.mode === 'dry_run') kids = burstDetail(burst, set.burst, staleSync(github)); // else: changed elsewhere
    } catch (err) {
      kids = [kit.errorState({ what: 'what would start', err, retry: read, inline: true })];
    }
    if (mine !== turn) return; // read again since, or turned off
    body.style.minHeight = '';
    hide(!kids);
    show(kids || []);
  }

  async function follow() {
    const now = JSON.stringify(store.st.burst);
    if (now === saved) return;
    saved = now;
    turn++;
    hide(store.st.burst.mode !== 'dry_run');
    if (!el.hidden) await read();
  }
  store.onChange(follow);
  return { el, first: follow() };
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

// costWords is what "on" allows: the limits as sent, never rounded, and what a
// VM that still runs when the day's cap is reached can add.
export function costWords(b) {
  const exact = v => (/\.\d{3}/.test(String(v)) ? `$${v}` : usd(v));
  return `At most ${plural(b.max_vms, 'VM', 'VMs')} at once, ${exact(b.max_usd_per_day)} and ${plural(b.max_vm_hours_per_day, 'VM-hour', 'VM-hours')} a day. VMs still running when that is reached can add, at your price of ${
    exact(b.vm_usd_per_hour)} an hour, up to ${usd(b.max_vms * b.max_lifetime_s / 3600 * b.vm_usd_per_hour)}.`;
}

const UNKNOWN = 'It is not known what is stored. Reload to see it.';
const elsewhere = to => `On-demand VMs were turned ${to} elsewhere, so nothing was saved. Reload to see the current settings.`;

// burstCard is the Settings card, saved with PATCH {burst}.
export function burstCard(store, ctx) {
  const msg = h('div', { class: 'msg', id: 'burst-said', role: 'status', 'aria-live': 'polite' });
  const say = (kind, text) => { msg.className = `msg ${kind}`; msg.textContent = text; };
  const b = store.st.burst;
  const mode = h('select', { id: 'burst-mode' },
    [['off', 'Off'], ['dry_run', 'Dry run: show what would start'], ...(b.mode === 'on' ? [['on', 'On']] : [])].map(([v, t]) => h('option', { value: v, selected: v === b.mode }, t)));
  const azure = azureFold(store.st);
  // On is offered once this server can make VMs; until then it refuses it.
  const status = burstStatus(ctx, b.mode === 'on', s => {
    azure.credentials(!s.blocked.includes('azure_secret_missing'), !s.blocked.includes('github_token_missing'));
    if (!s.blocked.includes('unavailable') && ![...mode.children].some(o => o.value === 'on')) mode.append(h('option', { value: 'on' }, 'On'));
  });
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

  const save = store.button(h('button', { class: 'btn', type: 'submit', id: 'burst-save' }, 'Save'));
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
    azure.el,
    h('div', { class: 'row' }, save, msg));
  // base is what the form was filled from: what differs from it was edited here.
  let base = b;
  // unsure: the modes that may be stored, once a save had no clear answer or the
  // mode was changed elsewhere. base may then be wrong until a reload.
  let unsure = null;
  const flat = pools => JSON.stringify((pools || []).map(p => [p.repos, p.labels, p.group]));

  // read is the request of a save, a sentence that says why not, or null
  // when nothing was edited.
  function read() {
    const value = c => el => el.querySelector(`.pool-${c}`).value.trim();
    const out = { mode: mode.value, pools: [...list.children].map(el => ({ repos: split(value('repos')(el)), labels: split(value('labels')(el)), group: value('group')(el) })) };
    for (const [k, x] of Object.entries(f)) out[k] = x.get();
    const az = azure.value();
    const rest = az !== undefined || flat(out.pools) !== flat(base.pools) || Object.keys(f).some(k => out[k] !== base[k]);
    // Off or dry run always gets out, alone. But beside other edits only when it
    // was picked: it may be here from before somebody else turned it on.
    if (unsure) return out.mode !== 'on' && (!rest || unsure.some(m => m !== out.mode)) ? { mode: out.mode } : UNKNOWN;
    if (!Number.isInteger(out.max_vms)) return 'VMs at once must be a whole number.';
    // Nothing, or the mode alone, to stop: no password, and nothing that another
    // admin changed since is written over.
    if (!rest) {
      if (out.mode === base.mode) return null;
      if (out.mode !== 'on') return { mode: out.mode };
    }
    return az === undefined ? out : { ...out, azure: az };
  }

  async function send(out, extra = {}) {
    const pressed = document.activeElement === save, sent = !store.busy;
    try {
      await store.burst(out, extra);
    } catch (err) {
      err.lost = sent && !(err.status >= 400 && err.status < 500);
      if (err.lost) unsure = [...(unsure || [base.mode]), out.mode];
      const [, name, rest] = /^burst azure\.(\w+) (.*?)\.?$/.exec(err.message) || [];
      if (err.status === 400 && azureLabel(name)) Object.assign(err, { message: `${azureLabel(name)} ${rest}.`, field: name });
      // This page thought it was on, so it sent no agreement to the limits.
      if (err.code === 'burst_limits' && !extra.confirm_limits) {
        err.message = elsewhere('off');
        unsure ||= [base.mode];
      }
      throw err;
    } finally {
      // Save was disabled meanwhile, and a disabled button loses the focus.
      if (pressed && document.activeElement === document.body) save.focus();
    }
  }

  // failed says it beside Save. All that was typed stays.
  function failed(err, asked) {
    if (!asked && (err.status === 401 && err.code === 'wrong_password' || err.status === 429)) {
      // The server wants a password that this page did not know of. Sending
      // again with one would write this page's old settings over the new.
      say('err', elsewhere('on'));
      unsure ||= [base.mode];
      return;
    }
    say('err', err.lost ? `${err.message.replace(/\.?$/, '.')} The change may have been saved. Reload to see what is stored.` : err.message);
    if (err.lost) status.refresh(); // it says whether it is on
    if (err.field) azure.mark(err.field, err.message);
    if (err.code !== 'burst_vms_exist') return;
    azure.mark();
    const undo = h('button', { class: 'btn small', type: 'button' }, 'Undo Azure changes');
    undo.addEventListener('click', () => { say('', ''); azure.undo(); });
    msg.append(' Nothing was saved, also not your other changes. ', undo);
    status.refresh();
  }

  form.addEventListener('submit', async e => {
    e.preventDefault();
    const out = read();
    if (typeof out === 'string') {
      say('err', out);
      return;
    }
    if (!out) {
      say('', 'Nothing was changed.');
      return;
    }
    say('', '');
    const whole = 'pools' in out, turnOn = out.mode === 'on' && base.mode !== 'on', ask = whole && (out.mode === 'on' || base.mode === 'on');
    try {
      if (ask) {
        let last = null;
        const done = await confirmPassword({ ctx, opener: save, confirmLabel: turnOn ? 'Turn on' : 'Save', detail: out.mode === 'on' ? costWords(out) : '',
          why: 'Asked again so a signed-in browser alone cannot change what on-demand VMs may cost.',
          action: async password => {
            last = null;
            try { await send(out, { password, ...(turnOn ? { confirm_limits: true } : {}) }); } catch (err) { last = err; throw err; }
          } });
        if (!done) {
          if (last && last.code !== 'wrong_password' && last.status !== 429) failed(last, true);
          else if (unsure) say('err', UNKNOWN);
          return;
        }
      } else await send(out);
    } catch (err) {
      failed(err, false);
      return;
    }
    if (whole) {
      base = { ...store.st.burst, pools: out.pools }; // as typed: the server tidies them
      azure.saved(base.azure);
      unsure = null;
    } else {
      base = { ...base, mode: out.mode };
      if (unsure) unsure = [out.mode];
    }
    azure.credentials(!!store.st.burst_azure_secret_set, !!store.st.burst_github_token_set);
    sayRaised({ ...base, mode: out.mode });
    status.refresh();
    if (unsure) say('ok', 'Only the mode was saved. Reload to see the other settings.');
    else say('ok', out.mode === 'dry_run' ? 'Saved. See below what would start.' : 'Saved.');
  });
  return h('section', { class: 'panel', id: 'burst', 'data-scope': 'panel:On-demand runners' },
    h('div', { class: 'panel-head' }, h('h2', null, 'On-demand runners')),
    h('div', { class: 'panel-body' }, status.top,
      h('p', { class: 'panel-lead' }, 'See which cloud VMs would start when jobs wait too long for your own runners. This version only shows it: it can\'t create VMs yet.'),
      form, status.foot));
}
