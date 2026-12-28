// Settings → Alarms (SPEC.md §3.11): the Telegram bot and the group that alarms
// will go to, in three steps. It names the one thing that is still missing.
import { h } from './dom.js';
import { api } from './api.js';
import { clock, clockOrStamp } from './clock.js';
import * as kit from './kit/index.js';
import { confirmPassword } from './confirmpw.js';

// Why a check or a message did not work, and what to do (api.AlarmResult).
const PROBLEM = {
  token: 'Telegram doesn\'t accept the token any more. Paste a new one.',
  group: 'The bot isn\'t in the group, or may not write there. Add it again.',
  no_write: 'Members may not write in this group. Allow it in the group\'s permissions.',
  busy: 'Another program reads this bot\'s messages. Stop it, or use another bot.',
  wait: 'Telegram asked for a pause. Try again in a few minutes.',
  refused: 'Telegram refused it. Add the bot to the group again.',
  unreachable: 'The server can\'t reach Telegram.',
  unclear: 'Telegram\'s answer confirmed nothing. Try again.',
};
const why = code => PROBLEM[code] || PROBLEM.unclear;

const MISSING = { token: 'Next: the bot.', group: 'Next: the group.', test: 'Next: the test message.', '': 'Telegram is set up.' };
const POLL_MS = 3000; // while a group is looked for

export function alarmsCard(ctx) {
  const body = h('div', null, h('div', { class: 'muted' }, 'Loading…'));
  const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite', id: 'alarms-said' });
  const say = (kind, text) => { msg.className = `msg ${kind}`; msg.textContent = text; };
  let busy = false, st = null, timer = null, replacing = false, drawn = '';

  // act runs one request, whose answer is the new state, and says how it went.
  async function act(said, run, doing = 'Asking Telegram…') {
    if (busy) return;
    busy = true;
    say('', doing);
    try {
      const next = await run();
      if (!next) { say('', ''); return; } // cancelled
      st = next;
      replacing = false;
      const [kind, text] = said(st);
      say(kind, text);
    } catch (err) {
      say('err', err.message);
      return;
    } finally {
      busy = false;
    }
    draw();
  }
  const button = (id, label, onclick, primary) => h('button', { class: primary ? 'btn primary' : 'btn', type: 'button', id, onclick }, label);
  const step = (n, title, done, ...inside) => h('li', { class: done ? 'gh-step done' : 'gh-step' },
    h('span', { class: 'gh-step-n', 'aria-hidden': 'true' }, String(n)),
    h('div', { class: 'gh-step-body' }, h('div', { class: 'gh-step-head' }, h('span', { class: 'gh-step-title' }, title)), ...inside));
  const note = (...text) => h('div', { class: 'gh-step-note' }, ...text);

  function botStep() {
    const has = st.missing !== 'token';
    if (has && !replacing) {
      return step(1, 'Bot', true, note(`@${st.bot} is connected.`), h('div', { class: 'row' },
        button('alarms-replace', 'Replace token', () => { replacing = true; draw(); body.querySelector('#alarms-token')?.focus(); }),
        button('alarms-remove', 'Remove bot', e => act(() => ['ok', 'The bot was removed. The token still works at Telegram. To end it, send /revoke to @BotFather.'], async () => (await confirmPassword({ ctx, opener: e.currentTarget, danger: true, confirmLabel: 'Remove bot',
          detail: 'The server forgets the token and the group.', why: 'Asked again so a signed-in browser alone cannot switch the alarms off.', action: api.removeAlarmToken }))?.value, ''))));
    }
    const token = h('input', { id: 'alarms-token', type: 'password', autocomplete: 'off', spellcheck: 'false' });
    const form = h('form', { novalidate: true }, h('div', { class: 'field' }, h('label', { for: 'alarms-token' }, 'Token'), token),
      h('div', { class: 'row' }, h('button', { class: 'btn primary', type: 'submit', id: 'alarms-save' }, 'Save token'), has ? button('alarms-keep', 'Cancel', () => { replacing = false; draw(); }) : null));
    form.addEventListener('submit', e => {
      e.preventDefault();
      const value = token.value;
      token.value = '';
      act(s => ['ok', `Telegram knows this token. The bot is @${s.bot}.`], () => api.setAlarmToken(value));
    });
    return step(1, 'Bot', false, note('In Telegram, open @BotFather, send /newbot and answer its two questions. Copy the token it gives you and paste it here.'), form);
  }

  function groupStep() {
    const open = primary => button('alarms-group', st.group ? 'Choose another group' : 'Add to a group', () => act(() => ['', 'Waiting for the group.'], api.openAlarmGroup), primary);
    if (st.missing === 'token') return step(2, 'Group', false);
    if (st.setup) {
      return step(2, 'Group', false, note('Press Open Telegram and choose the group for the alarms, or make a new one. This page finds the group by itself.'),
        h('div', { class: 'row' }, h('a', { class: 'btn primary', id: 'alarms-link', href: st.setup.link, target: '_blank', rel: 'noopener noreferrer' }, 'Open Telegram')),
        note(`The link works once, until ${clock(st.setup.expires_at)}.`), st.setup.problem ? h('div', { class: 'msg err' }, why(st.setup.problem)) : null);
    }
    if (st.missing === 'group') return step(2, 'Group', false, note('The bot writes to one group.'), h('div', { class: 'row' }, open(true)));
    return step(2, 'Group', true, note(`The bot is in “${st.group}”.`), h('div', { class: 'row' }, open(false)));
  }

  function testStep() {
    if (st.missing === 'token' || st.missing === 'group') return step(3, 'Test message', false);
    const result = s => (s.last_failure ? ['err', `Not confirmed. ${why(s.last_failure.problem)}`] : ['ok', 'Telegram confirmed the message. Look in the group: did it arrive with sound?']);
    return step(3, 'Test message', st.missing === '', st.last_sent_at ? note(`Last confirmed ${clockOrStamp(st.last_sent_at)}.`) : null,
      h('div', { class: 'row' }, button('alarms-test', 'Send test message', () => act(result, api.testAlarms), st.missing === 'test')));
  }

  function checkLine() {
    const c = st.last_check;
    if (st.missing === 'token' || st.missing === 'group') return null;
    if (!c) return note('The first check comes within a minute.');
    return h('div', { class: c.problem ? 'msg err' : 'gh-step-note', id: 'alarms-check' }, `Last check ${clockOrStamp(c.at)}: `, c.problem ? why(c.problem) : 'the bot is in the group and may write.');
  }

  function draw() {
    clearTimeout(timer);
    drawn = JSON.stringify(st);
    const had = body.contains(document.activeElement) && document.activeElement.id;
    if (!st.available) {
      body.replaceChildren(h('div', { class: 'muted' }, 'A demo or development server sends nothing to Telegram.'));
      return;
    }
    body.replaceChildren(h('p', { class: 'alarms-not-yet', id: 'alarms-not-yet' }, h('strong', null, 'No alarms are sent yet.'), ' This version only connects Telegram and sends test messages. Keep watching the dashboard.'),
      h('p', { class: 'panel-lead', id: 'alarms-next' }, MISSING[st.missing] ?? ''), h('ol', { class: 'gh-steps' }, botStep(), groupStep(), testStep()), checkLine() || '');
    if (had) body.querySelector(`#${had}`)?.focus();
    if (st.setup) timer = setTimeout(look, POLL_MS);
  }

  // look reads the state again while a group is looked for.
  async function look() {
    if (!body.isConnected) return;
    if (busy || replacing) { timer = setTimeout(look, POLL_MS); return; }
    try {
      const was = st;
      st = await api.alarms();
      if (was.setup && !st.setup) st.missing === 'group' ? say('err', 'The link has expired. Press Add to a group again.') : say('ok', `The group is “${st.group}”.`);
    } catch { /* the next look tells */ }
    // Nothing new: leave the button under the pointer alone.
    if (JSON.stringify(st) === drawn) { timer = setTimeout(look, POLL_MS); return; }
    draw();
  }

  async function load() {
    try {
      st = await api.alarms();
      draw();
    } catch (err) {
      body.replaceChildren(kit.errorState({ what: 'the alarms', err, retry: load, inline: true }));
    }
  }
  const el = h('section', { class: 'panel', id: 'alarms' }, h('div', { class: 'panel-head' }, h('h2', null, 'Alarms'), kit.infoTip([
    'Later versions send critical alerts to this group. This one doesn\'t.',
    'Every 10 minutes the server asks Telegram whether the bot could write. That posts nothing.',
    'The bot takes no commands. The server reads its messages only while it looks for the group.',
  ], { label: 'About alarms', key: 'settings:alarms' })), h('div', { class: 'panel-body' }, body, msg));
  el.loaded = load();
  return el;
}
