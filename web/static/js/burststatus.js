// The on-demand VMs that exist, on top of the Settings card (SPEC.md §3.8):
// whether they run, are paused or blocked and why, with Resume and Delete all.
// One prominent line; its first word says the state without any colour.
import { h, fmtDur, fmtNum } from './dom.js';
import * as kit from './kit/index.js';
import * as ui from './ui.js';
import { api } from './api.js';
import { clockOrStamp } from './clock.js';
import { confirmPassword } from './confirmpw.js';

const vmsOf = n => `${n} cloud ${n === 1 ? 'VM' : 'VMs'}`;
const count = n => `${n} ${n === 1 ? 'VM' : 'VMs'}`;

// BurstStatus.blocked, with what to do. A delete needs all but the last two.
const BLOCKED = {
  unavailable: 'This server can\'t create or delete cloud VMs: this version can\'t yet, or it is a demo or development server.',
  azure_unset: 'The Azure settings are missing.',
  azure_secret_missing: 'The Azure client secret is not stored. On the server, run agentsmith server burst set-credential azure.',
  github_token_missing: 'The GitHub token for on-demand runners is not stored. On the server, run agentsmith server burst set-credential github.',
  clients_failed: 'The connection to Azure and GitHub could not be set up. The server\'s log says why.',
  sync_stale: 'GitHub was not read recently, so what waits is not known.',
  no_pools: 'No jobs may use them yet. Add some below.',
};
const NO_DELETE = ['unavailable', 'azure_unset', 'azure_secret_missing', 'github_token_missing', 'clients_failed'];
const blockedWords = codes => codes.map(c => BLOCKED[c] || c);

const PAUSED = {
  failures: ['three VMs in a row failed', 'The server\'s log says why. Fix that, then resume.'],
  quota: ['Azure\'s quota is used up', 'Raise it or choose a smaller VM size, then resume.'],
  credential: ['Azure or GitHub refused the stored credential', 'Store a new one on the server, then resume.'],
  delete_all: ['Delete all was asked for', 'Resume when new VMs may start again.'],
};

const HELD = {
  backoff: 'waiting after a failed or ended VM', hours_cap: 'the day\'s VM-hours are used',
  spend_cap: 'the day\'s spend limit is reached', max_vms: 'the limit of VMs at once is reached',
};
const poolName = p => `${p.org}, ${p.labels.join(' ')}`;

const STATE = { planned: 'starting', creating: 'starting', booting: 'starting', idle: 'idle', busy: 'busy', deleting: 'being deleted' };
const stateOf = v => STATE[v.state] || v.state;

function counts(vms) {
  const n = new Map();
  for (const v of vms) n.set(stateOf(v), (n.get(stateOf(v)) || 0) + 1);
  return [...n].map(([s, k]) => `${k} ${s}`).join(', ');
}

// statusWords is what the card says of a BurstStatus: tag and line, the
// prominent text; notes under it; bad: VMs may cost money unseen or undeleted.
// null when there is nothing to say: no VM known, not paused, not on.
export function statusWords(s) {
  const n = s.vms.length, list = s.last_list, listed = list ? list.vms : 0;
  const named = list && `The cloud's list of ${clockOrStamp(list.at)} named ${count(listed)}`;
  const notes = [];
  let pause = '';
  if (s.pause) {
    const [why, then] = PAUSED[s.pause.reason] || [s.pause.reason, ''];
    pause = `No new VM starts since ${clockOrStamp(s.pause.since)}: ${why}${s.pause.pool ? ` (${poolName(s.pause.pool)})` : ''}.`;
    notes.push(then);
  }
  const cant = s.blocked.filter(c => NO_DELETE.includes(c));
  if ((n || listed) && cant.length) {
    return { tag: 'Problem', bad: true, line: `${n ? `${vmsOf(n)} may cost money` : `${named}, which may cost money`}, and deleting may not work.`,
      notes: [...blockedWords(cant), ...(n && listed > n ? [`${named}.`] : []), pause, ...notes].filter(Boolean) };
  }
  const extra = listed > n ? `${named}${n ? '' : ', but no record of them is left here'}. What is not in use is deleted within minutes, if it is still there.` : '';
  const have = n ? `${vmsOf(n)}: ${counts(s.vms)}.` : '';
  if (s.pause) return { tag: 'Paused', line: pause, notes: [...notes, have, extra].filter(Boolean) };
  if (s.mode !== 'on') {
    if (n) return { tag: s.mode === 'off' ? 'Off' : 'Dry run', line: `No new VM starts. Still there: ${have}`, notes: [extra].filter(Boolean) };
    return extra ? { tag: 'Cleaning up', line: extra, notes: [] } : null;
  }
  if (s.blocked.length) return { tag: 'On, but blocked', line: 'No VM can start.', notes: [...blockedWords(s.blocked), have, extra].filter(Boolean) };
  if (s.pools.length && s.pools.every(p => p.reason)) {
    return { tag: 'On', line: 'No new VM starts now.', notes: [...s.pools.map(p => `${poolName(p)}: ${HELD[p.reason] || p.reason}.`), have, extra].filter(Boolean) };
  }
  return { tag: 'On', line: have || 'No cloud VM now. One starts when a job waits too long.', notes: [extra].filter(Boolean) };
}

// deleteAllWords is what Delete all did, as [kind of message, text].
export function deleteAllWords({ result, unmarked, status: s }) {
  const list = s.last_list, paused = ' New VMs are paused.';
  const more = list && list.vms > s.vms.length ? ` The cloud's list of ${clockOrStamp(list.at)} named ${count(list.vms)}; the rest are deleted too.` : '';
  switch (result) {
    case 'deleting': return ['ok', `Deleting ${vmsOf(s.vms.length)}.${more}${paused}`];
    case 'incomplete': return ['err', `${count(unmarked)} could not be marked for deletion. Press Delete all again.${paused}`];
    case 'unreachable': return ['err', `No VM can be deleted now. ${blockedWords(s.blocked.filter(c => NO_DELETE.includes(c))).join(' ')}${paused}`];
    case 'leftover': return ['ok', `The cloud's list of ${clockOrStamp(list.at)} named ${count(list.vms)}. They are deleted within minutes, if they are still there.${paused}`];
    case 'nothing': return ['ok', `No cloud VM is known. ${list ? `The cloud was last listed at ${clockOrStamp(list.at)}.` : 'The cloud was never listed, so one could exist all the same.'}${paused}`];
    default: return ['ok', `Delete all: ${result}.${paused}`];
  }
}

// dayWords is the small line: what the last 24 hours cost.
export function dayWords(s) {
  const cost = typeof s.day.usd === 'number' ? `about $${s.day.usd.toFixed(2)}` : 'cost unknown, as a VM has no price';
  return `Last 24 hours: ${fmtNum(s.day.vm_hours, 2)} VM-hours, ${cost}. Read at ${clockOrStamp(s.as_of)}.`;
}

function vmTable(s) {
  const now = Date.parse(s.as_of);
  return ui.table([
    { label: 'Name', cell: v => h('span', { class: 'mono' }, v.name) },
    { label: 'State', cell: stateOf },
    { label: 'Started for', cell: v => h('span', { class: 'mono' }, v.repo) },
    { label: 'Age', num: true, cell: v => fmtDur((now - Date.parse(v.created_at)) / 1000) },
    { label: 'Deleted by', full: 'Deleted at the latest', num: true, cell: v => clockOrStamp(v.expires_at) },
  ], s.vms, { rowKey: v => `burst-vm:${v.name}` });
}

const WHY = 'Asked again so a signed-in browser alone cannot start or delete cloud VMs.';

// burstStatus is { top, foot, refresh }: top goes first in the card, foot
// last. With nothing to say, top is empty and foot folds what is left.
export function burstStatus(ctx) {
  const top = h('div', { class: 'burst-state', 'data-scope': 'burst-state' }), foot = h('div');
  let turn = 0;

  const button = (label, cls, onClick) => {
    const b = h('button', { class: `btn small ${cls}`, type: 'button' }, label);
    b.addEventListener('click', () => onClick(b));
    return b;
  };
  const check = () => button('Check again', 'link', () => refresh(null, true));

  // act asks for the password and does it. After any try the state is read
  // again: also a refused one can have changed it (500 burst_state_unknown).
  async function act(opener, spec, call, words) {
    let tried = false;
    const out = await confirmPassword({ ctx, opener, why: WHY, ...spec, action: pw => { tried = true; return call(pw); } });
    if (out) show(out.value.status || out.value, words(out.value), true);
    else if (tried) await refresh(null, true);
  }
  const deleteAll = () => button('Delete all…', 'danger', b => act(b, { danger: true, confirmLabel: 'Delete all',
    detail: 'Delete every cloud VM, also one that runs a job, and start no new one until you press Resume.' }, api.burstDeleteAll, deleteAllWords));
  const resume = () => button('Resume…', '', b => act(b, { confirmLabel: 'Resume', detail: 'New cloud VMs may start again when jobs wait too long and the settings allow it.' },
    api.burstResume, () => ['ok', 'Resumed.']));

  // draw replaces what is shown. focus: the button that was pressed is gone.
  function draw({ tag, line, bad, notes = [] }, body, said, focus) {
    const first = h('p', { class: ['burst-line', bad ? 'bad' : null], tabindex: '-1' }, h('strong', null, `${tag}:`), ' ', line);
    top.replaceChildren(first, notes.length ? h('ul', { class: 'burst-notes small' }, notes.map(t => h('li', null, t))) : '', message(said), ...body);
    foot.replaceChildren();
    if (focus) first.focus();
  }
  const message = said => h('div', { class: `msg ${said ? said[0] : ''}`, role: 'status', tabindex: '-1' }, said ? said[1] : '');

  function show(s, said = null, focus = false) {
    turn++; // an older read may still be on its way
    const w = statusWords(s);
    const day = h('div', { class: 'row small muted' }, dayWords(s), check());
    if (w) {
      draw(w, [h('div', { class: 'row' }, s.pause ? resume() : null, deleteAll()),
        s.vms.length ? kit.fold({ key: 'settings:burst-vms', label: `Show ${count(s.vms.length)}`, body: vmTable(s) }) : '', day], said, focus);
      return;
    }
    top.replaceChildren(message(said));
    if (focus) top.firstChild.focus();
    foot.replaceChildren(kit.fold({ key: 'settings:burst-none', label: 'Cloud VMs', body: [h('p', { class: 'small' }, 'None is known.'), h('div', { class: 'row' }, deleteAll()), day] }));
  }

  async function refresh(said = null, focus = false) {
    const mine = ++turn;
    let s;
    try {
      s = await api.burst();
    } catch (err) {
      if (mine !== turn) return;
      draw({ tag: 'Unknown', bad: true, line: err && err.status === 0 ? 'Can\'t reach the server, so cloud VMs may be running.' : 'Can\'t read whether cloud VMs are running.' },
        [h('div', { class: 'row' }, button('Try again', '', () => refresh(null, true)), deleteAll(), kit.errorTip(err))], said, focus);
      return;
    }
    if (mine === turn) show(s, said, focus);
  }
  refresh();
  return { top, foot, refresh };
}
