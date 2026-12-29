// Settings → Alarms (SPEC.md §3.11): the Telegram bot and the group that alarms
// go to, in three steps, the switch, and the machines' names in messages. It
// names the one thing that is still missing.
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
  unsaved: 'The group was found, but the server couldn\'t save it. Make a new link.',
  busy: 'Another program reads this bot\'s messages. Stop it, or use another bot.',
  wait: 'Telegram asked for a pause. Try again in a few minutes.',
  refused: 'Telegram refused it. Add the bot to the group again.',
  unreachable: 'The server can\'t reach Telegram.',
  unclear: 'Telegram\'s answer confirmed nothing. Try again.',
};
const LATE = { // api.AlarmStatus.look_problem
  alerts: 'The server can\'t read its alerts. Its log says why.',
  machines: 'The server can\'t read the alerts about starting and stopping machines. Its log says why. The others are sent.',
  store: 'The server can\'t read or write its database, so it sends nothing. Its log says why.',
  none: 'The server hasn\'t looked at its alerts. Restart it if this stays.',
};
const CHECK_OLD_MS = 30 * 60000; // it runs every 10 minutes
const why = code => PROBLEM[code] || PROBLEM.unclear;

const MISSING = { // next to do
  token: 'Next: the bot.', group: 'Next: the group.', check: 'The group isn\'t confirmed. The last check below says why.', unchecked: 'The group isn\'t confirmed yet.', untold: 'The last message wasn\'t confirmed.',
  test: 'Next: the test message.', enable: 'Next: switch the alarms on.', '': 'Alarms go to the group.' };
const AGAIN = 'Asked again so that nobody at a signed-in browser can send the alarms somewhere else.';
const POLL_MS = 3000; // while a group is looked for or not checked yet
const IDLE_MS = 60000; // a check that fails later must show

export function alarmsCard(ctx) {
  const body = h('div', null, h('div', { class: 'muted' }, 'Loading…'));
  const msg = h('div', { class: 'msg', role: 'status', 'aria-live': 'polite', id: 'alarms-said' });
  const say = (kind, text) => { msg.className = `msg ${kind}`; msg.textContent = text; };
  let busy = false, st = null, timer = null, replacing = false, unread = false, drawn = '';

  // act runs one request, whose answer is the new state, and says how it went.
  // It is true once that is drawn.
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
    return true;
  }
  // The switch that was pressed is gone, so the other one takes the focus.
  const flip = async (to, ...a) => { if (await act(...a)) body.querySelector(to)?.focus(); };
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
    const waiting = () => ['', 'Waiting for the group.'], ended = st.setup && !st.setup.link && !st.group; // with a group, look says it once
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
    // The check asks for less than a message needs: don't send people in circles.
    const reason = p => (p === 'refused' && st.last_check?.problem === '' ? 'Telegram refused the message, though the bot is in the group and may write. Try again later, or choose another group.' : why(p));
    const result = s => (s.last_failure ? ['err', 'Telegram didn\'t confirm the message.'] : ['ok', 'Telegram confirmed the message. Look in the group: did it arrive with sound?']);
    return step(3, 'Test message', st.missing === '' || st.missing === 'enable', st.last_failure ? h('div', { class: 'msg err', id: 'alarms-untold' }, `Last message ${clockOrStamp(st.last_failure.at)}, not confirmed: `, reason(st.last_failure.problem))
      : st.last_sent_at && st.missing !== 'check' ? note(`Last confirmed ${clockOrStamp(st.last_sent_at)}.`) : null,
      h('div', { class: 'row' }, button('alarms-test', 'Send test message', () => act(result, api.testAlarms), st.missing === 'test')));
  }

  // sent: messages can go out now, though the last one may have failed.
  const sent = () => !['token', 'group', 'check'].includes(st.missing);
  const head = () => (!st.enabled ? (st.missing === 'enable' ? 'Alarms are off.' : 'No alarms are sent yet.') : sent() ? 'Alarms are on.' : 'Alarms are on, but can\'t be sent now.');
  // late: what is wrong with alarms that are on and could be sent.
  const late = id => (!st.enabled ? null : st.look_problem ? h('div', { class: 'msg err', id }, `Alarms may be missing. ${LATE[st.look_problem] || LATE.none} ${st.last_look_at ? `The last whole look was ${clockOrStamp(st.last_look_at)}.` : 'No look was whole yet.'}`)
    : sent() && st.last_failure ? h('div', { class: 'msg err', id }, 'The last message wasn\'t confirmed. Step 3 says why.') : null);

  function switchStep() {
    if (!st.enabled && !['enable', ''].includes(st.missing)) return step(4, 'Alarms', false);
    if (!st.enabled) {
      return step(4, 'Alarms', false, note('What needs you now comes with sound, again every hour, and once more when it is over. A lost job comes once. What is only good to know comes once, without sound. Alarms that are open already come as one message, but those about shutdown times come separately.'),
        h('div', { class: 'row' }, button('alarms-on', 'Switch alarms on', () => flip('#alarms-off', () => ['ok', 'Alarms are on.'], () => api.patchAlarms({ enabled: true })), true)));
    }
    const bad = late('alarms-late-step');
    return step(4, 'Alarms', sent() && !bad, bad, note(`${st.open || 'None'} open${st.waiting ? `, ${st.waiting} not confirmed yet: tried again every minute` : ''}. ${st.last_look_at ? `Last look ${clockOrStamp(st.last_look_at)}.` : 'The first look comes within a few minutes.'}`),
      h('div', { class: 'row' }, button('alarms-off', 'Switch alarms off', e => flip('#alarms-on', () => ['', 'Alarms are off.'], async () => (await confirmPassword({ ctx, opener: e.currentTarget, danger: true, confirmLabel: 'Switch off',
        detail: 'Nobody is told of an alarm any more, nor that an open one is over.', why: 'Asked again so that nobody at a signed-in browser can silence the alarms.', action: password => api.patchAlarms({ enabled: false, password }) }))?.value, ''))));
  }

  // The names have fields to type in, so they are drawn anew only after a save.
  const names = h('details', { id: 'alarms-names' });
  function drawNames() {
    const fields = (st.machines || []).map(m => [m, h('input', { type: 'text', maxlength: '20', id: `alarms-name-${m.id}`, value: m.custom ? m.short : '', placeholder: m.default || m.short, autocomplete: 'off', spellcheck: 'false' })]);
    const said = h('div', { class: 'msg', role: 'status', id: 'alarms-names-said' });
    const form = h('form', { novalidate: true }, note('A name has at most 20 characters. Empty: the start of the machine\'s own name.'),
      ...fields.map(([m, field]) => h('div', { class: 'field' }, h('label', { for: `alarms-name-${m.id}` }, m.name), field)),
      h('div', { class: 'row' }, h('button', { class: 'btn', type: 'submit', id: 'alarms-names-save' }, 'Save names')), said);
    form.addEventListener('submit', async e => {
      e.preventDefault();
      // Only what was changed here: another tab may have named the others.
      const changed = fields.filter(([m, field]) => field.value.trim() !== (m.custom ? m.short : ''));
      if (!changed.length) { said.className = 'msg'; said.textContent = 'Nothing was changed.'; return; }
      try {
        st = await api.patchAlarms({ names: Object.fromEntries(changed.map(([m, field]) => [m.id, field.value])) });
        const left = changed.filter(([m]) => !(st.machines || []).some(x => x.id === m.id)).map(([m]) => m.name);
        const text = [changed.length > left.length ? 'Saved.' : '', left.length ? `Not saved, because the machine was removed: ${left.join(', ')}.` : ''].filter(Boolean).join(' ');
        drawNames();
        const now = names.querySelector('#alarms-names-said') || msg;
        now.className = left.length ? 'msg err' : 'msg ok';
        now.textContent = text;
      } catch (err) {
        said.className = 'msg err';
        said.textContent = err.message;
      }
    });
    names.hidden = !st.available || !fields.length;
    if (names.hidden) return;
    names.replaceChildren(h('summary', null, 'Machine names in messages'), form);
  }

  function checkLine() {
    const c = st.last_check;
    if (st.missing === 'token' || st.missing === 'group') return null;
    if (!c) return note('Not checked yet. That happens within a minute, or once a pause that Telegram asked for is over.');
    const old = Date.now() - Date.parse(c.at) > CHECK_OLD_MS;
    return h('div', { class: c.problem || old ? 'msg err' : 'gh-step-note', id: 'alarms-check' }, `Last check ${clockOrStamp(c.at)}: `, c.problem ? why(c.problem) : 'the bot is in the group and may write.', old ? ' None since, though one is due every 10 minutes. Look at the server\'s log.' : '');
  }

  function draw() {
    clearTimeout(timer);
    drawn = JSON.stringify(st);
    const had = body.contains(document.activeElement) && document.activeElement.id;
    if (!st.available) {
      body.replaceChildren(h('div', { class: 'muted' }, 'A demo or development server sends nothing to Telegram.'));
      return;
    }
    body.replaceChildren(h('div', { class: 'alarms-not-yet', id: 'alarms-not-yet' }, h('strong', null, head()), ' A sign of life through a second service comes in a later version. Until then nothing tells you when AgentSmith itself is down, so keep watching the dashboard.', late('alarms-late')),
      st.enabled && st.look_problem && !st.missing ? '' : h('p', { class: 'panel-lead', id: 'alarms-next' }, MISSING[st.missing === 'check' && !st.last_check ? 'unchecked' : st.missing === 'test' && st.last_failure ? 'untold' : st.missing] ?? ''), h('ol', { class: 'gh-steps' }, botStep(), groupStep(), testStep(), switchStep()), checkLine() || '');
    if (had) body.querySelector(`#${had}`)?.focus();
    again();
  }

  const again = () => { timer = setTimeout(look, st.setup?.link || (st.missing === 'check' && !st.last_check) ? POLL_MS : IDLE_MS); };

  // searchEnded says how the search ended that was under way in was. Only a new
  // group_at means that a group was found: a restart of the server or a new
  // token ends it too, and the group before is still there.
  function searchEnded(was) {
    if (st.group_at && st.group_at !== was.group_at) return [st.missing === 'check' ? '' : 'ok', `Found the group “${st.group}”.`];
    if (st.missing === 'token' || (st.setup && !st.group)) return ['', '']; // the steps say it
    return ['err', (st.setup ? why(st.setup.problem) : 'The search for the group was cut off. Make a new link.') + (st.group ? ` The group is still “${st.group}”.` : '')];
  }

  // look reads the state again, often while a group is looked for.
  async function look() {
    if (!body.isConnected) return;
    if (busy || replacing) { again(); return; }
    try {
      const was = st;
      st = await api.alarms();
      if (unread) say('', '');
      unread = false;
      if (was.setup?.link && !st.setup?.link) say(...searchEnded(was));
    } catch {
      unread = true;
      say('err', 'The state of the alarms can\'t be read now, so what is shown here may be old.');
    }
    // Nothing new: leave the button under the pointer alone.
    if (JSON.stringify(st) === drawn) { again(); return; }
    draw();
  }

  async function load() {
    try {
      st = await api.alarms();
      draw();
      drawNames();
    } catch (err) {
      body.replaceChildren(kit.errorState({ what: 'the alarms', err, retry: load, inline: true }));
    }
  }
  const el = h('section', { class: 'panel', id: 'alarms' }, h('div', { class: 'panel-head' }, h('h2', null, 'Alarms'), kit.infoTip([
    'Which alerts are sent, and how, is fixed. The others stay on the dashboard.',
    'After a third end within an hour an alarm counts as one that keeps coming and going: its next end is told after an hour of quiet.',
    'Every 10 minutes the server asks Telegram whether the bot could write. That posts nothing.',
    'The bot takes no commands. The server reads its messages only while it looks for the group.',
  ], { label: 'About alarms', key: 'settings:alarms' })), h('div', { class: 'panel-body' }, body, msg, names));
  el.loaded = load();
  return el;
}
