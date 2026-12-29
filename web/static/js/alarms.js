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
  group: 'The bot isn\'t in the group any more, or may not write there. Add it to a group again.',
  no_write: 'Members may not write in this group. Allow it in the group\'s permissions.',
  channel: 'The code was posted in a channel, where others can read it, so the link has ended. The alarms need a group: make a new link and choose one.',
  seen: 'The code was posted in another place than the link puts it, so the link has ended. Make a new one.',
  expired: 'The link has expired. Make a new one.',
  busy: 'Another program reads this bot\'s messages. Stop it, or use another bot.',
  wait: 'Telegram asked for a pause. Try again in a few minutes.',
  refused: 'Telegram refused it. Add the bot to the group again.',
  unreachable: 'The server can\'t reach Telegram.',
  unclear: 'Telegram\'s answer confirmed nothing. Try again.',
};
const why = code => PROBLEM[code] || PROBLEM.unclear;

const MISSING = { // next to do
  token: 'Next: the bot.', group: 'Next: the group.', check: 'The group isn\'t confirmed. The last check below says why.', unchecked: 'The group isn\'t confirmed yet.', untold: 'The last test message wasn\'t confirmed. Send another.',
  test: 'Next: the test message.', '': 'The connection to Telegram works. No alarms are sent yet.' };
const AGAIN = 'Asked again so a signed-in browser alone cannot turn the alarms away.';
const POLL_MS = 3000; // while a group is looked for or not checked yet
const IDLE_MS = 60000; // a check that fails later must show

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
      const refused = st.last_check?.problem === 'token';
      return step(1, 'Bot', !refused, refused ? h('div', { class: 'msg err', id: 'alarms-refused' }, `Telegram doesn't accept the token of @${st.bot} any more. Paste a new one.`) : note(`@${st.bot} is connected.`), h('div', { class: 'row' },
        button('alarms-replace', 'Replace token', () => { replacing = true; draw(); body.querySelector('#alarms-token')?.focus(); }),
        button('alarms-remove', 'Remove bot', e => act(() => ['ok', 'The bot was removed. The token still works at Telegram. To end it, send /revoke to @BotFather.'], async () => (await confirmPassword({ ctx, opener: e.currentTarget, danger: true, confirmLabel: 'Remove bot',
          detail: 'The server forgets the token and the group.', why: AGAIN, action: api.removeAlarmToken }))?.value, ''))));
    }
    const token = h('input', { id: 'alarms-token', type: 'password', autocomplete: 'off', spellcheck: 'false' });
    const form = h('form', { novalidate: true }, h('div', { class: 'field' }, h('label', { for: 'alarms-token' }, 'Token'), token),
      h('div', { class: 'row' }, h('button', { class: 'btn primary', type: 'submit', id: 'alarms-save' }, 'Save token'), has ? button('alarms-keep', 'Cancel', () => { replacing = false; draw(); }) : null));
    form.addEventListener('submit', e => {
      e.preventDefault();
      const value = token.value;
      token.value = '';
      const said = s => ['ok', `Telegram knows this token. The bot is @${s.bot}.`];
      if (!st.group) act(said, () => api.setAlarmToken(value));
      else act(said, async () => (await confirmPassword({ ctx, opener: form.querySelector('#alarms-save'), confirmLabel: 'Replace token', detail: 'Messages go through the bot of the new token from now on.', why: AGAIN,
        action: password => api.setAlarmToken(value, password) }))?.value, '');
    });
    return step(1, 'Bot', false, note('In Telegram, open @BotFather, send /newbot and answer its two questions. Copy the token it gives you and paste it here.'),
      note('Never paste the token into a chat or an issue.'), form);
  }

  function groupStep() {
    const waiting = () => ['', 'Waiting for the group.'], ended = st.setup && !st.setup.link;
    const open = primary => button('alarms-group', ended ? 'New link' : st.group && st.missing !== 'check' ? 'Choose another group' : 'Add to a group', e => (!st.group ? act(waiting, () => api.openAlarmGroup())
      : act(waiting, async () => (await confirmPassword({ ctx, opener: e.currentTarget, confirmLabel: 'Make a link', detail: `Messages go to the group that is chosen with the link, and no longer to “${st.group}”.`, why: AGAIN, action: api.openAlarmGroup }))?.value, '')), primary);
    const end = ended ? h('div', { class: 'msg err', id: 'alarms-ended' }, why(st.setup.problem)) : null;
    if (st.missing === 'token') return step(2, 'Group', false);
    const seen = note('Everyone in this group sees the alarms, with machine names.');
    if (st.setup?.link) {
      const code = `/start@${st.bot} ${st.setup.link.split('=').pop()}`;
      return step(2, 'Group', false, note('Press Open Telegram and choose the group for the alarms. This page finds it by itself.'), seen,
        h('div', { class: 'row' }, h('a', { class: 'btn primary', id: 'alarms-link', href: st.setup.link, target: '_blank', rel: 'noopener noreferrer' }, 'Open Telegram')),
        note('Is the bot already in the group? Then send this there instead: ', h('code', { id: 'alarms-code' }, code), ' ', kit.copyButton({ text: code, inline: true })),
        note(`The link works once, until ${clock(st.setup.expires_at)}.`), st.setup.problem ? h('div', { class: 'msg err' }, why(st.setup.problem)) : null);
    }
    if (st.missing === 'group') return step(2, 'Group', false, note('The group may already exist, with or without the bot in it. The bot writes to one group.'), seen, end, h('div', { class: 'row' }, open(true)));
    const ok = st.missing !== 'check';
    return step(2, 'Group', ok, note(ok ? `The bot is in “${st.group}”.` : `“${st.group}” isn't confirmed.`), seen,
      st.public ? h('div', { class: 'msg err', id: 'alarms-public' }, 'This group is public: anyone can find it and read the alarms. Make it private in Telegram, or choose another group.') : null,
      st.moved_at ? h('div', { class: 'gh-step-note', id: 'alarms-moved' }, `The group became a supergroup (${clockOrStamp(st.moved_at)}), so Telegram gave it a new ID. AgentSmith uses the new one.`) : null,
      end,
      h('div', { class: 'row' }, open(false)));
  }

  function testStep() {
    if (st.missing === 'token' || st.missing === 'group') return step(3, 'Test message', false);
    const result = s => (s.last_failure ? ['err', 'Telegram didn\'t confirm the message.'] : ['ok', 'Telegram confirmed the message. Look in the group: did it arrive with sound?']);
    return step(3, 'Test message', st.missing === '', st.last_failure ? h('div', { class: 'msg err', id: 'alarms-untold' }, `Last test ${clockOrStamp(st.last_failure.at)}, not confirmed: `, why(st.last_failure.problem))
      : st.last_sent_at && st.missing !== 'check' ? note(`Last confirmed ${clockOrStamp(st.last_sent_at)}.`) : null,
      h('div', { class: 'row' }, button('alarms-test', 'Send test message', () => act(result, api.testAlarms), st.missing === 'test')));
  }

  function checkLine() {
    const c = st.last_check;
    if (st.missing === 'token' || st.missing === 'group') return null;
    if (!c) return note('Not checked yet. That happens within a minute, or once a pause that Telegram asked for is over.');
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
    body.replaceChildren(h('p', { class: 'alarms-not-yet', id: 'alarms-not-yet' }, h('strong', null, 'No alarms are sent yet.'), ' This version only connects Telegram and sends test messages. The alarms come in a later version. After them comes a sign of life through a second service, which tells you when AgentSmith itself is down. Until then, keep watching the dashboard.'),
      h('p', { class: 'panel-lead', id: 'alarms-next' }, MISSING[st.missing === 'check' && !st.last_check ? 'unchecked' : st.missing === 'test' && st.last_failure ? 'untold' : st.missing] ?? ''), h('ol', { class: 'gh-steps' }, botStep(), groupStep(), testStep()), checkLine() || '');
    if (had) body.querySelector(`#${had}`)?.focus();
    again();
  }

  const again = () => { timer = setTimeout(look, st.setup?.link || (st.missing === 'check' && !st.last_check) ? POLL_MS : IDLE_MS); };

  // look reads the state again, often while a group is looked for.
  async function look() {
    if (!body.isConnected) return;
    if (busy || replacing) { again(); return; }
    try {
      const was = st;
      st = await api.alarms();
      // Only a group that was found ends the search without a word in setup.
      if (was.setup?.link && !st.setup?.link) st.setup || !st.group ? say('', '') : say(st.missing === 'check' ? '' : 'ok', `Found the group “${st.group}”.`);
    } catch { /* the next look tells */ }
    // Nothing new: leave the button under the pointer alone.
    if (JSON.stringify(st) === drawn) { again(); return; }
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
