// Settings → Alarms without a server: ?mock=alarms is set up, alarmsgroup waits
// for the group, alarmsfail has a check that failed, alarmsmoved a public group
// that became a supergroup, alarmstoken a refused token, alarmstest a message that
// failed later, alarmswaiting an alarm that isn't confirmed, alarmslate looks that
// fail, alarmsexpired and alarmschannel a link that ended. Elsewhere it
// starts empty, and a group is found after two looks.
const FAKE = 'https://t.me/example_alarms_bot?startgroup=MOCKCODENOTREAL0000000000';
const at = ms => new Date(Date.now() + ms).toISOString();
let st = null, looks = 0;

export function alarms(method, path, body, scenario, refuse) {
  st ||= scenario.startsWith('alarms') ? { available: true, missing: '', bot: 'example_alarms_bot', group: 'CI alarms', last_sent_at: at(-3600e3), last_check: { at: at(-240e3), problem: '' }, enabled: true, open: 2, waiting: 0, last_look_at: at(-20e3) }
    : { available: true, missing: 'token' };
  st.machines ||= [{ id: 'm_1', name: 'build-1', short: 'build-1', default: 'build-1', custom: false }, { id: 'm_2', name: 'a-machine-with-a-very-long-name', short: 'a-machine-with-a-ver', default: 'a-machine-with-a-ver', custom: false }];
  if (scenario === 'alarmsgroup' && !looks++) Object.assign(st, { missing: 'group', group: '', last_sent_at: undefined, last_check: undefined, setup: { link: FAKE, expires_at: at(540e3) } });
  if (scenario === 'alarmsmoved') Object.assign(st, { missing: 'test', last_sent_at: undefined, public: true, moved_at: at(-240e3) });
  if (scenario === 'alarmsfail') st.missing = 'check';
  if (scenario === 'alarmsfail') st.last_check = { at: at(-240e3), problem: 'group' };
  if (scenario === 'alarmstoken') Object.assign(st, { missing: 'check', last_check: { at: at(-240e3), problem: 'token' } });
  if (scenario === 'alarmstest') Object.assign(st, { missing: 'test', last_failure: { at: at(-60e3), problem: 'refused' } });
  if (scenario === 'alarmswaiting') Object.assign(st, { missing: 'test', waiting: 1, last_failure: { at: at(-60e3), problem: 'unreachable' } });
  if (scenario === 'alarmslate') Object.assign(st, { last_look_at: at(-3 * 3600e3), look_problem: 'store', last_check: { at: at(-3 * 3600e3), problem: '' } });
  if (scenario === 'alarmsexpired' || scenario === 'alarmschannel') Object.assign(st, { missing: 'group', group: '', enabled: false, last_sent_at: undefined, last_check: undefined, setup: { expires_at: at(-60e3), problem: scenario.slice(6) } });
  const password = () => { if (!body.password || body.password === 'wrong') refuse(401, 'wrong_password', 'Wrong admin password.'); };
  const route = `${method} ${path.replace('/api/ui/alarms', '')}`;
  if (route === 'PUT /token') {
    if (!/^\d{5,20}:[\w-]{20,}$/.test((body.token || '').trim())) refuse(400, 'bad_request', 'That is not a bot token. Copy only the token from @BotFather\'s message.');
    if (st.group) password();
    st = { available: true, missing: 'group', bot: 'example_alarms_bot' };
  } else if (route === 'DELETE /token') {
    password();
    st = { available: true, missing: 'token' };
  } else if (route === 'POST /group') {
    if (st.group) password();
    looks = 0;
    st.setup = { link: FAKE, expires_at: at(600e3) };
  } else if (route === 'PATCH ') {
    if (body.enabled === false) password();
    if ('enabled' in body) Object.assign(st, { enabled: body.enabled, missing: body.enabled ? '' : 'enable', open: 0, waiting: 0 });
    for (const m of st.machines) if (m.id in (body.names || {})) Object.assign(m, { custom: !!body.names[m.id], short: body.names[m.id] || m.name.slice(0, 20) });
  } else if (route === 'POST /test') {
    Object.assign(st, { missing: st.enabled ? '' : 'enable', last_failure: undefined, last_sent_at: at(0), last_check: { at: at(0), problem: '' } });
  } else if (st.setup && scenario !== 'alarmsgroup' && ++looks > 1) {
    st = { available: true, missing: 'test', bot: st.bot, group: 'CI alarms', group_at: at(0), last_check: { at: at(0), problem: '' } };
  }
  return structuredClone(st);
}
