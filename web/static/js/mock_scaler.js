// Mock answers for the start and stop of existing machines (SPEC.md §3.10).
// One ?mock= each: scaleroff, scalerdry, scaleron (stops on), scalerboth,
// scalerhold (machines wait for their stop), scalergate (a gate refuses to turn
// anything on), scalerlimit (the daily limit is reached), scalerremoved (alerts
// about machines that were removed), scalerstale (GitHub's list is too old) and
// scalerfail (the state can't be read; switching off still works). Every name
// and id is made up.
const ID = '00000000-0000-0000-0000-000000000000';
const vmID = name => `/subscriptions/${ID}/resourceGroups/example-rg/providers/Microsoft.Compute/virtualMachines/${name}`;
const NAMES = ['build-1', 'build-2', 'build-3', 'build-4'];
const machineID = name => `m-scaler-${name.slice(-1)}`;

export const SCALER_DEFAULT = { mode: 'off', stop_enabled: false, start_enabled: false, azure: { tenant_id: '', client_id: '', cert_file: '', key_file: '' },
  machines: [], tag: '', wait_s: 120, idle_s: 600, max_on: 0, step: 2, hold_labels: [], min_on: [], assumed_start_s: 0, guard_lead_s: 0, max_held: 1 };

const LISTED = { ...SCALER_DEFAULT, mode: 'dry_run', tag: 'autoscale=on', max_on: 3, hold_labels: ['keep-on'],
  azure: { tenant_id: ID, client_id: ID, cert_file: '/home/agentsmith/azure-power/cert.pem', key_file: '/home/agentsmith/azure-power/key.pem' },
  machines: NAMES.map(n => ({ machine_id: machineID(n), azure_id: vmID(n), region: 'westeurope', os: 'linux' })) };

// The same three idle machines before and after raising the limit.
const BUDGET = [
  ['m-c41d8e09', 'box-1', 'acme/web: linux, self-hosted, x64', 0.125],
  ['m-5e0f6a3b', 'box-2', 'acme/api: ', 0.375],
  ['m-3e8a5f60', 'box-3', 'acme/web: arm64, linux', 0.25],
];
const budget = { ...LISTED, stop_enabled: true, start_enabled: true,
  machines: BUDGET.map(([machine_id, name]) => ({ machine_id, azure_id: vmID(name), region: 'westeurope', os: 'linux' })) };

const SCENES = {
  scaleroff: { ...LISTED, mode: 'off' },
  scalerdry: LISTED,
  scaleron: { ...LISTED, stop_enabled: true },
  scalerboth: { ...LISTED, stop_enabled: true, start_enabled: true },
  scalerhold: { ...LISTED, max_on: 4, stop_enabled: true, start_enabled: true },
  scalerremoved: { ...LISTED, stop_enabled: true, start_enabled: true },
  scalerbudget: budget,
  scalerrecovered: budget,
  scalergate: LISTED,
  scalerlimit: { ...LISTED, stop_enabled: true, start_enabled: true },
  scalerstale: { ...LISTED, stop_enabled: true },
  scalerfail: { ...LISTED, stop_enabled: true, start_enabled: true },
};

export const scalerSettings = name => structuredClone(SCENES[name] || SCALER_DEFAULT);
// The daily limit is Settings.vm_limit; without a scene none is set.
export const scalerLimit = name => ({ usd_per_day: name === 'scalerbudget' ? 10 : SCENES[name] ? 100 : 0 });

const ago = (now, min) => new Date(now - min * 60e3).toISOString();
// yesterdayAt is a local clock time on yesterday's calendar day, so rows 39
// and 38 are from yesterday at any hour without fixing the mock's clock.
function yesterdayAt(now, hour, min) {
  const d = new Date(now);
  d.setDate(d.getDate() - 1);
  d.setHours(hour, min, 0, 0);
  return d.getTime();
}

// scalerStatus is GET /api/ui/scaler for the stored settings, as scalerStatus
// in internal/server/scaler.go answers. With the mode off that is the mode,
// the switches, max_on and the recorded actions, and nothing of the last
// decision: no as_of, no machines, and zeros for the machines on, the cost
// and the limit.
export function scalerStatus(set, name, limit, now = Date.now(), fail = null) {
  if (name === 'scalerfail' && fail) fail(500, 'internal', 'internal error');
  const live = set.stop_enabled || set.start_enabled, off = set.mode === 'off', reached = name === 'scalerlimit';
  // The rows are from before a switch-off too: what the scene began with.
  const began = SCENES[name] || set, real = began.stop_enabled || began.start_enabled, kind = real ? 'auto' : 'dry_run';
  // Before a stop: one waits, one can never be proven free of jobs, and one was let go for a job.
  const holds = name !== 'scalerhold' || !set.stop_enabled ? [] : [null, { phase: 'hold', since: ago(now, 4), off_at: ago(now, 2.5), off_s: 150, wait_s: 300 },
    { phase: 'refused', since: ago(now, 1), why: 'check_too_big', detail: '318/300/45/1' },
    { phase: 'closed', since: ago(now, 6), why: 'job_waits', detail: 'acme/web', until: ago(now, -9) }];
  const unproven = holds.length ? [{ code: 'stop_unproven', severity: 'warning', machine_id: machineID('build-3'), machine: 'build-3', since: ago(now, 185),
    text: 'build-3 should be off, but for 3 hours AgentSmith couldn\'t prove that its runners have no job. It stays on and costs money. Its last check needs at least 318 requests to GitHub in one go, and at most 300 can ever be spared: 45 repositories may use its runners. Let fewer repositories use its runner group. If you turn it off yourself, stop its runners first: one could get a job at any moment.' }] : [];
  const states = holds.length ? ['busy', 'would_stop', 'would_stop', 'idle'] : live ? ['busy', 'idle', 'stopping', 'off'] : ['busy', 'would_stop', 'idle', 'off'];
  const machines = off ? [] : set.machines.map((m, i) => ({ machine_id: m.machine_id, name: NAMES[i] || m.machine_id, region: m.region, os: m.os,
    state: states[i % states.length], ...(states[i % states.length] === 'idle' ? { idle_s: 260 } : {}), usd_per_hour: 0.456, ...(holds[i] ? { hold: holds[i] } : {}) }));
  // Two that were removed had the same name.
  const removed = [['m-scaler-8', 'hands_off_new', 'A hands-off exclusion was added. Check Settings for details.'],
    ['m-scaler-9', 'start_unresolved', 'VM stopped but allocated at last check. First seen 2 h ago. Check for work, then deallocate and settle to stop costs.']]
    .map(([machine_id, code, text]) => ({ code, severity: 'warning', machine_id, machine: 'build-5 (removed)', since: ago(now, 120), text }));
  const stop = (id, t, x) => ({ id, at: ago(t, 0), machine_id: machineID('build-3'), action: 'stop', kind, demand: [], takes: [], steps: [], idle_s: 600,
    usd_per_hour: 0.456, idle_since: ago(t, 10), due_at: ago(t, 0), ...x });
  const y1 = yesterdayAt(now, 20, 0), y2 = yesterdayAt(now, 18, 10);
  const actions = began.mode === 'off' || !began.machines.length ? [] : [
    ...(holds.length ? [] : [stop(41, now - 2 * 60e3, real ? { stage: 'stopping', sent_at: ago(now, 2), tried_at: ago(now, 2), tries: 1 } : {})]),
    { id: 40, at: ago(now, 55), machine_id: machineID('build-1'), action: 'start', kind: began.start_enabled ? 'auto' : 'dry_run', demand: ['acme/web#812'], takes: ['acme/web#812'], steps: [], waited_s: 131,
      usd_per_hour: 0.456, ...(began.start_enabled ? { stage: 'confirmed', sent_at: ago(now, 55), tried_at: ago(now, 55), confirmed_at: ago(now, 53), tries: 1, ended_at: ago(now, 53), ended: 'on' } : {}) },
    // Its first answer was unclear, and then Azure confirmed it: the error stays on the row.
    stop(39, y1, real ? { stage: 'confirmed', sent_at: ago(y1, 0), tried_at: ago(y1, -1), confirmed_at: ago(y1, -2), tries: 2, error: 'unavailable', ended_at: ago(y1, -2), ended: 'off' } : {}),
    { id: 38, at: ago(y2, 0), machine_id: machineID('build-4'), action: 'start', kind, refused: 'max_usd', demand: ['acme/api#77'], takes: [], steps: [], waited_s: 200 },
  ];
  const none = { mode: set.mode, stale: false, on: 0, max_on: set.max_on, usd_today: 0, usd_limit: 0, dry_run_usd_today: 0, no_price: [], not_recorded: [], tag_checked: live,
    stop_enabled: set.stop_enabled, start_enabled: set.start_enabled, wrong_pool: [], alerts: [], machines: [], refusals: [], actions };
  if (off) return none;
  if (began === budget) {
    const day_start = ago(now, 0).slice(0, 10) + 'T00:00:00Z';
    const blocked = set.start_enabled && set.stop_enabled && name === 'scalerbudget';
    const rows = blocked ? BUDGET : [];
    return { ...none, actions: [], as_of: ago(now, 0), queue_read_at: ago(now, 0), queue_age_s: 0,
      on: BUDGET.length, usd_today: 9.85, usd_limit: limit.usd_per_day,
      machines: BUDGET.map(([machine_id, name, , usd_per_hour]) => ({ machine_id, name, usd_per_hour, state: 'idle', idle_s: 720 })),
      refusals: rows.map(([machine_id, , requires]) => ({ machine_id, requires, action: 'stop', reason: 'last_on', detail: 'max_usd' })),
      alerts: rows.map(([machine_id, machine, requires, usd_per_hour]) => ({
        code: 'last_on_budget', severity: 'warning', machine_id, machine, requires, usd_per_hour, day_start,
        text: `Last machine for ${requires.replace(/: $/, ' (labels unknown)')} at ${usd_per_hour} USD per hour. Use another machine or raise the daily limit for a restart (reset at 00:00 UTC).`,
      })) };
  }
  return { ...none,
    as_of: ago(now, 0.5), queue_read_at: ago(now, name === 'scalerstale' ? 4 : 0.7), queue_age_s: name === 'scalerstale' ? 210 : 12, stale: name === 'scalerstale',
    on: machines.filter(m => m.state !== 'off').length,
    usd_today: reached ? 100.4 : 41.2, usd_limit: limit.usd_per_day, dry_run_usd_today: live ? 0 : 3.1, machines,
    alerts: reached && set.start_enabled ? [{ code: 'limit_reached', severity: 'warning', text: 'Jobs wait and no machine is started: the daily limit is reached. Raise it, or wait for 00:00 UTC.' }] : name === 'scalerremoved' && live ? removed : unproven,
    refusals: reached ? [{ action: 'start', reason: 'max_usd', requires: 'acme/web: self-hosted, linux' }] : [],
  };
}

// scalerPatch is PATCH {scaler}: the stored settings after it. fail throws.
export function scalerPatch(cur, sent, password, name, limit, fail) {
  const next = { ...cur, ...sent };
  // A mode alone is the way back: off, or to the dry run.
  if ('mode' in sent) {
    if (!('stop_enabled' in sent)) next.stop_enabled = false;
    if (!('start_enabled' in sent)) next.start_enabled = false;
  }
  if (!['off', 'dry_run'].includes(next.mode)) fail(400, 'bad_request', 'scaler mode must be off or dry_run');
  const widens = next.stop_enabled && !cur.stop_enabled || next.start_enabled && !cur.start_enabled;
  if (widens) {
    if (!password) fail(400, 'bad_request', 'Enter the admin password.');
    if (password === 'wrong') fail(401, 'wrong_password', 'Wrong admin password.');
    if (!next.machines.length) fail(409, 'scaler_no_machines', 'No machines are listed.');
    if (!next.tag) fail(409, 'scaler_no_tag', 'No tag is set. A machine without the tag is never started or stopped.');
    if (!(limit.usd_per_day > 0)) fail(409, 'scaler_no_limit', 'No daily limit is set.');
    if (name === 'scalergate') fail(409, 'scaler_github_login', 'GitHub is read with a personal login or token. Set up the GitHub App token source first.');
  }
  return next;
}
