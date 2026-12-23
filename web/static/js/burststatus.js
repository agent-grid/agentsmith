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
  azure_unset: 'The Azure settings are missing. Set them under Azure below.',
  azure_secret_missing: 'The Azure client secret is not stored. The command for it is under Azure below.',
  github_token_missing: 'The GitHub token for on-demand runners is not stored. The command for it is under Azure below.',
  clients_failed: 'The connection to Azure and GitHub could not be set up. The server\'s log says why.',
  sync_stale: 'GitHub was not read recently, so what waits is not known. See the GitHub card above.',
  no_pools: 'No jobs may use them yet. Add some below.',
};
const NO_DELETE = ['unavailable', 'azure_unset', 'azure_secret_missing', 'github_token_missing', 'clients_failed'];
const blockedWords = codes => codes.map(c => BLOCKED[c] || c);

const PAUSED = {
  failures: ['three VMs in a row failed', 'The server\'s log says why. Fix that, then resume.'],
  quota: ['Azure\'s quota is used up', 'Raise it or choose a smaller VM size, then resume.'],
  credential: ['Azure or GitHub refused the stored credential', 'On the server, pipe a new one into agentsmith server burst set-credential azure, or github. Then resume.'],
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

// In every mode the server lists the cloud every 5 minutes while it can. When
// it did not for this long, as burst_cleanup counts it, deletes may fail too.
const LIST_OLD_MS = 30 * 60e3;
const REFUSED = 'Azure or GitHub refused the stored credential.';
const oldList = s => !!s.last_list && Date.parse(s.as_of) - Date.parse(s.last_list.at) > LIST_OLD_MS;

const named = s => `The cloud's list of ${clockOrStamp(s.last_list.at)} named ${count(s.last_list.vms)}`;
const lastLook = s => (s.last_list ? `The cloud was last listed at ${clockOrStamp(s.last_list.at)}.` : 'The cloud was never listed, so one could exist all the same.');

// troubles is every sign that a delete may not work, in words. The server does
// not say it outright: clients made earlier can still serve.
function troubles(s) {
  const out = blockedWords(s.blocked.filter(c => NO_DELETE.includes(c)));
  if (s.pause && s.pause.reason === 'credential') out.push(REFUSED);
  if (oldList(s)) out.push(`The cloud was last listed at ${clockOrStamp(s.last_list.at)}, so clean-up may not work.`);
  if (!s.last_list && s.vms.some(v => Date.parse(s.as_of) - Date.parse(v.created_at) > LIST_OLD_MS)) out.push('The cloud was never listed, so clean-up may not work.');
  return out;
}

// statusWords is what the card says of a BurstStatus: tag and line, the
// prominent text; notes under it; bad: VMs may cost money unseen or undeleted.
// null when there is nothing to say: no VM known, not paused, not on.
export function statusWords(s) {
  const n = s.vms.length, listed = s.last_list ? s.last_list.vms : 0, on = s.mode === 'on';
  let pause = '', then = '';
  if (s.pause) {
    const [why, advice] = PAUSED[s.pause.reason] || [s.pause.reason, ''];
    pause = `No new VM starts since ${clockOrStamp(s.pause.since)}: ${why}${s.pause.pool ? ` (${poolName(s.pause.pool)})` : ''}.`;
    then = advice;
  }
  const say = (tag, line, notes = [], bad = false) => ({ tag, line, bad, notes: notes.filter(Boolean) });
  const cant = n || listed ? troubles(s) : []; // of a refusal the pause tells
  if (cant.length) {
    return say('Problem', `${n ? `${vmsOf(n)} may cost money` : `${named(s)}, which may cost money`}, and deleting may not work.`,
      [...cant.filter(t => t !== REFUSED), n && listed > n ? `${named(s)}.` : '', pause, then], true);
  }
  const extra = listed > n ? `${named(s)}${n ? '' : ', but no record of them is left here'}. A VM without a record is deleted within minutes, also while it runs a job.` : '';
  const have = n ? `${vmsOf(n)}: ${counts(s.vms)}.` : '';
  if (s.pause) return say('Paused', pause, [then, ...blockedWords(s.blocked), have, extra]);
  const leftover = say(on ? 'On' : 'Cleaning up', extra);
  if (!on) {
    if (n) return say(s.mode === 'off' ? 'Off' : 'Dry run', `No new VM starts. Still there: ${have}`, [extra]);
    return extra ? leftover : null;
  }
  if (s.blocked.length) return say('On, but blocked', 'No VM can start.', [...blockedWords(s.blocked), have, extra]);
  if (s.pools.length && s.pools.every(p => p.reason)) {
    return say('On', 'No new VM starts now.', [...s.pools.map(p => `${poolName(p)}: ${HELD[p.reason] || p.reason}.`), have, extra]);
  }
  if (n) return say('On', have, [extra]);
  return extra ? leftover : say('On', 'No cloud VM is known. One may start when a job waits too long.', [lastLook(s)]);
}

// deleteAllWords is what Delete all did, as [kind of message, text].
export function deleteAllWords({ result, unmarked, status: s }) {
  const n = s.vms.length, list = s.last_list, cant = troubles(s), paused = 'New VMs are paused.';
  const say = (kind, ...parts) => [kind, [...parts, paused].filter(Boolean).join(' ')];
  const rest = list && list.vms > n;
  switch (result) {
    case 'deleting':
      return cant.length ? say('err', `${vmsOf(n)} marked for deletion, but deleting may not work.`, ...cant, rest && `${named(s)}.`)
        : say('ok', `Deleting ${vmsOf(n)}.`, rest && `${named(s)}; the rest are deleted too.`);
    case 'incomplete': return say('err', `${count(unmarked)} could not be marked for deletion. Press Delete all again.`, ...cant);
    case 'unreachable': return say('err', 'No VM can be deleted now.', ...cant, 'What is marked is deleted once that works.',
      unmarked && `${count(unmarked)} could not be marked: press Delete all again then.`);
    case 'leftover': return cant.length ? say('err', `${named(s)}, and deleting may not work.`, ...cant) : say('ok', `${named(s)}. They are deleted within minutes, if they are still there.`);
    case 'nothing': return say('ok', 'No cloud VM is known.', lastLook(s));
    default: return say('err', `The server answered "${result}", which this page does not know.`);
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
    { label: 'Should end by', num: true, cell: v => clockOrStamp(v.expires_at) },
  ], s.vms, { rowKey: v => `burst-vm:${v.name}`, cls: 'burst-vms' });
}

const WHY = 'Asked again so a signed-in browser alone cannot start or delete cloud VMs.';

// An answer that is no BurstStatus, such as a proxy's page, is a failed read.
const usable = s => !!s && !!s.day && [s.vms, s.blocked, s.pools].every(Array.isArray);

// burstStatus is { top, foot, refresh }: top goes first in the card, foot
// last. With nothing to say, top is empty and foot folds what is left. onRead
// gets each state that could be read. on: it was on when the page was loaded,
// so there will be something to say on top.
export function burstStatus(ctx, on, onRead = () => {}) {
  // One message element for good: a screen reader announces a change in it.
  const head = h('div'), msg = h('div', { class: 'msg', role: 'status', tabindex: '-1' }), rest = h('div');
  const top = h('div', { class: 'burst-state', 'data-scope': 'burst-state' }, head, msg, rest), foot = h('div');
  let turn = 0, main = null; // main: takes the focus when a button is gone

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
    const s = out && out.value && (out.value.status || out.value);
    if (out && usable(s)) show(s, words(out.value), true);
    else if (!tried && !opener.isConnected) main.focus(); // cancelled, but a read replaced it
    else if (tried) await refresh(out ? ['err', 'The answer could not be read. This is the state now.'] : null, true);
  }
  const deleteAll = () => button('Delete all…', 'danger', b => act(b, { danger: true, confirmLabel: 'Delete all',
    detail: 'Every cloud VM is to be deleted, also one that runs a job, and no new one starts until you press Resume.' }, api.burstDeleteAll, deleteAllWords));
  const resume = () => button('Resume…', '', b => act(b, { confirmLabel: 'Resume', detail: 'New cloud VMs may start again when jobs wait too long and the settings allow it.' },
    api.burstResume, () => ['ok', 'Resumed.']));

  // draw replaces what is shown. focus: a button was pressed that is gone now.
  // The focus goes to the message, else to the line or at, but never away from
  // what the reader went on to. One that a read replaces moves the focus too.
  function draw(w, body, last, said, focus, at) {
    const a = document.activeElement, inside = top.contains(a) || foot.contains(a);
    const line = w && h('p', { class: ['burst-line', w.bad ? 'bad' : null], tabindex: '-1' }, w.tag ? h('strong', null, `${w.tag}: `) : null, w.line);
    head.replaceChildren(...(w ? [line, ...(w.notes && w.notes.length ? [h('ul', { class: 'burst-notes small' }, w.notes.map(t => h('li', null, t)))] : [])] : []));
    msg.className = `msg ${said ? said[0] : ''}`;
    msg.textContent = said ? said[1] : '';
    rest.replaceChildren(...body);
    foot.replaceChildren(...last);
    main = line || at;
    if (inside || focus && (!a || a === document.body)) (said ? msg : main).focus();
  }

  // none is the fold for when there is nothing to say on top. Delete all comes
  // first in it, so that it stays where it is when the answer adds the rest.
  function none(label, body, said, focus) {
    const fold = kit.fold({ key: 'settings:burst-none', label, body: [h('div', { class: 'row' }, deleteAll()), ...body] });
    draw(null, [], [fold], said, focus, fold.firstChild); // its toggle: the rest may be folded
  }

  function show(s, said = null, focus = false) {
    turn++; // an older read may still be on its way
    onRead(s);
    const w = statusWords(s);
    const day = h('div', { class: 'row small muted' }, dayWords(s), check());
    if (!w) {
      none('Cloud VMs', [h('p', { class: 'small' }, `No cloud VM is known. ${lastLook(s)}`), day], said, focus);
      return;
    }
    draw(w, [h('div', { class: 'row' }, s.pause ? resume() : null, deleteAll()),
      ...(s.vms.length ? [kit.fold({ key: 'settings:burst-vms', label: `Show ${count(s.vms.length)}`, body: vmTable(s) })] : []), day], [], said, focus);
  }

  async function refresh(said = null, focus = false) {
    const mine = ++turn;
    const [s, err] = await api.burst().then(x => (usable(x) ? [x] : [null, new Error('The answer is not the state of on-demand VMs.')]), e => [null, e]);
    if (mine !== turn) return; // something newer is shown
    if (s) show(s, said, focus);
    else {
      draw({ tag: 'Unknown', bad: true, line: err.status === 0 ? 'Can\'t reach the server, so cloud VMs may be running.' : 'Can\'t read whether cloud VMs are running.' },
        [h('div', { class: 'row' }, button('Try again', '', () => refresh(null, true)), deleteAll(), kit.errorTip(err))], [], said, focus);
    }
  }
  // Where the usual answer goes, so that nothing moves when it comes.
  const reading = 'Reading whether cloud VMs are running…';
  if (on) draw({ line: reading }, [h('div', { class: 'row' }, deleteAll())], []);
  else none(reading, []);
  refresh();
  return { top, foot, refresh };
}
