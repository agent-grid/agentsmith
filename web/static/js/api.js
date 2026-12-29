// API client for /api/ui (SPEC.md §5.2). In mock mode (?mock=1, persisted in
// sessionStorage) every call is answered by js/mock.js instead of the network.
import { noteMachines } from './icons/platform.js';

export class ApiError extends Error {
  constructor(status, code, message) {
    super(message || code || `HTTP ${status}`);
    this.status = status;
    this.code = code || 'error';
  }
}

const MOCK_KEY = 'agentsmith.mock';

// ?mock=1 turns mock mode on, ?mock=empty / error / healthy pick a scenario
// (toonew: the only agent needing action is above the server's protocol;
// nocmd: the release is usable but the server built no upgrade command;
// createtoken: Settings opens with the Create token form filled in;
// created: Settings opens on Create token's Created view;
// costs: made-up prices, mock_costs.js;
// scaleroff to scalerfail: the states of the scaler's Settings card, mock_scaler.js;
// alarms, alarmsgroup, alarmsfail: Settings → Alarms set up, looking for the
// group, and with a check that failed; alarmsmoved: a public group that became
// a supergroup; alarmstoken, alarmstest, alarmswaiting, alarmslate, alarmsexpired, alarmschannel: a refused
// token, a failed later test, a link that expired or was seen in a channel, mock_alarms.js;
// burston to burstfail: the states of the on-demand VMs, mock_burst.js;
// windows: the fleet plus a Windows machine, which has no load average;
// ownrunners: every job without an agent ran on the operator's own runners;
// paused: GitHub sync paused at the rate limit with a backlog, #507;
// slowed: GitHub sync goes on, later than its interval;
// rotation: more open runs than one sync re-reads, so some counts say which
// jobs were last read earlier;
// queuestale: the last queue read failed while the full sync is current;
// queuepending: 12 jobs wait their turn in a concurrency group, #648;
// queueunread: the queue read did not get to 3 open runs, #648;
// labelsets: 75 jobs wait in three label sets beside idle runners that all
// lack one of their labels, #602;
// mixedidle: 15 jobs wait beside idle runners that all lack the macOS label,
// each kind of them kept from the jobs for its own reason, #607;
// newversion: the bar that says the server runs a newer build, #620;
// heldall, heldmixed: like stopped, with all five of build-1's runners stopped
// on purpose, or two stopped on purpose and one offline, #649;
// syncing, syncrefused, synclow: Overview's Sync now while a sync runs, refused
// for 24 seconds, and refused for a low GitHub allowance, #641;
// nottaken: jobs that GitHub gave up on, one run again since, and a repository
// where it won't say, #910),
// ?mock=0 turns it off. The choice persists for the tab.
export function mockMode() {
  try {
    const q = new URLSearchParams(location.search);
    if (q.has('mock')) {
      const v = q.get('mock');
      if (v === '0' || v === 'off') sessionStorage.removeItem(MOCK_KEY);
      else sessionStorage.setItem(MOCK_KEY, ['empty', 'timing', 'error', 'healthy', 'toonew', 'nocmd', 'oldinstaller', 'tailnet', 'rootagent', 'fleet0', 'fleet', 'fleetlive', 'fleetdone', 'fleetbare', 'createtoken', 'created', 'waiting', 'saturated', 'labels', 'orgbusy', 'idlematch', 'orgfleet', 'unknownlabels', 'labelsets', 'mixedidle', 'noagent', 'burst', 'burston', 'burstheld', 'burstblocked', 'burstpaused', 'burstrefused', 'burststuck', 'burstleft', 'burstoff', 'burstfail', 'windows', 'stopped', 'ownrunners', 'paused', 'finished', 'slowed', 'backlog', 'rotation', 'queuestale', 'queuepending', 'queueunread', 'newversion', 'syncing', 'syncrefused', 'synclow', 'heldall', 'heldmixed', 'helddown', 'heldmachine', 'downsome', 'downall', 'undrainedsome', 'undrainedall', 'undrainedwaiting', 'undraineddown', 'undrainedexposed', 'costs', 'alarms', 'alarmsgroup', 'alarmsfail', 'alarmsmoved', 'alarmstoken', 'alarmstest', 'alarmswaiting', 'alarmslate', 'alarmsexpired', 'alarmschannel', 'scaleroff', 'scalerdry', 'scaleron', 'scalerboth', 'scalerhold', 'scalerbudget', 'scalerrecovered', 'scalergate', 'scalerlimit', 'scalerremoved', 'scalerstale', 'scalerfail', 'nottaken'].includes(v) ? v : '1');
    }
    return sessionStorage.getItem(MOCK_KEY) || '';
  } catch {
    return '';
  }
}

const MODE = mockMode();
let mockModule = null;

async function realCall(method, path, body, signal) {
  const init = {
    method,
    signal,
    credentials: 'same-origin',
    cache: 'no-store',
    headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
  };
  if (body !== undefined) init.body = JSON.stringify(body);
  let res;
  try {
    res = await fetch(path, init);
  } catch (e) {
    throw new ApiError(0, 'network', 'Could not reach the server.');
  }
  if (res.status === 204) return null;
  let data = null;
  const text = await res.text();
  if (text) {
    try { data = JSON.parse(text); } catch { data = null; }
  }
  if (!res.ok) {
    const err = data && data.error ? data.error : {};
    const refused = new ApiError(res.status, err.code || 'http_' + res.status, err.message || `Request failed (${res.status}).`);
    const wait = Number(res.headers?.get('Retry-After'));
    if (wait > 0) refused.retryAfter = wait; // seconds
    throw refused;
  }
  return data;
}

// After a successful write from this dashboard, modules that cache what the
// server says (the project picker's watched repos) are told to read it
// afresh. A plain hook, not a window event: nothing else needs to hear it.
const onWrite = new Set();
export function afterWrite(fn) { onWrite.add(fn); }
function changed() {
  for (const fn of onWrite) fn();
}

async function call(method, path, body, signal) {
  try {
    if (MODE) {
      if (!mockModule) mockModule = await import('./mock.js');
      // Re-read the scenario each call so a tab can switch it (e.g. to
      // "error" to see how a failed background refresh looks).
      let mode = MODE;
      try { mode = sessionStorage.getItem(MOCK_KEY) || MODE; } catch { /* keep MODE */ }
      const out = await mockModule.handle(method, path, body, mode);
      if (method !== 'GET') changed();
      return out;
    }
    const out = await realCall(method, path, body, signal);
    if (method !== 'GET') changed();
    return out;
  } catch (e) {
    // A 401 means the session is gone, except wrong_password: a form that
    // re-checks the admin password (Create token) while signed in.
    if (e instanceof ApiError && e.status === 401 && e.code !== 'wrong_password' && !path.endsWith('/login')) {
      window.dispatchEvent(new CustomEvent('as:unauthorized'));
    }
    throw e;
  }
}

function qs(params) {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params || {})) {
    if (v !== undefined && v !== null && v !== '') q.set(k, String(v));
  }
  const str = q.toString();
  return str ? `?${str}` : '';
}

const enc = encodeURIComponent;

// Grants accepted at token creation (§5.5), including tools not yet registered.
export const OPERATE_TOOLS = ['drain_machine', 'undrain_machine', 'create_join_command', 'get_join_command', 'revoke_join_command', 'sync_github_now'];

export const api = {
  mode: MODE,
  login: password => call('POST', '/api/ui/login', { password }),
  logout: () => call('POST', '/api/ui/logout', {}),
  me: () => call('GET', '/api/ui/me'),
  // The server's build, for the check in newversion.js. Not through call(): a
  // 401 in the background must not send the user to the login page.
  build: async () => {
    const me = await realCall('GET', '/api/ui/me', undefined, AbortSignal.timeout(20_000));
    return typeof me?.version === 'string' ? me.version : '';
  },
  // runner_labels and runner_groups scope the runner numbers (Overview.runner_scope).
  overview: (window, repos = [], labels = [], groups = [], range = null) => call('GET', `/api/ui/overview${qs({
    ...(range ? { from: range.from, to: range.to } : { window }), repos: repos.join(','), runner_labels: labels.join(','), runner_groups: groups.join(','),
  })}`),
  runnerLabels: (repos, labels, groups, signal) => call('GET', `/api/ui/runner-labels${qs({
    repos: repos.join(','), runner_labels: labels.join(','), runner_groups: groups.join(','),
  })}`, undefined, signal),
  // Each machine then says serves_filter when repos is set (SPEC §7.1). noAgent
  // ({ labels, groups }) asks for the runners without an agent too, which those
  // runner filters narrow; the machines never are.
  machines: (repos = [], noAgent = null) => call('GET', `/api/ui/machines${qs({
    repos: repos.join(','), ...(noAgent ? { no_agent: '1', runner_labels: noAgent.labels.join(','), runner_groups: noAgent.groups.join(',') } : {}),
  })}`).then(noteMachines),
  machine: (id, window) => call('GET', `/api/ui/machines/${enc(id)}${qs({ window })}`).then(noteMachines),
  renameMachine: (id, displayName, password) => call('PATCH', `/api/ui/machines/${enc(id)}`, { display_name: displayName, ...(password ? { password } : {}) }),
  // force revokes a machine that is not drained (SPEC.md §3.4); 409 otherwise.
  revokeMachine: (id, force = false) => call('POST', `/api/ui/machines/${enc(id)}/revoke`, force ? { force: true } : {}),
  // Drain (SPEC.md §3.4): until is 'reboot' or 'undrain'. PUT starts a drain,
  // changes until, or drains again after a local undrain; DELETE undrains.
  drainMachine: (id, until) => call('PUT', `/api/ui/machines/${enc(id)}/drain`, { until }),
  undrainMachine: id => call('DELETE', `/api/ui/machines/${enc(id)}/drain`, {}),
  // Stopped on purpose (SPEC.md §3.2): a user's mark, or its removal.
  markStopped: id => call('POST', `/api/ui/machines/${enc(id)}/stop-mark`, {}),
  clearStopped: id => call('DELETE', `/api/ui/machines/${enc(id)}/stop-mark`, {}),
  jobs: params => call('GET', `/api/ui/jobs${qs(params)}`),
  job: id => call('GET', `/api/ui/jobs/${enc(id)}`),
  repos: (window, repos = []) => call('GET', `/api/ui/repos${qs({ window, repos: repos.join(',') })}`),
  benchmarks: (repo, workflow, window, repos = [], scheduled = false) =>
    call('GET', `/api/ui/benchmarks${qs({ repo, workflow, window, repos: repos.join(','), scheduled: scheduled ? 1 : null })}`),
  capacity: (window, repos = []) => call('GET', `/api/ui/capacity${qs({ window, repos: repos.join(',') })}`),
  // Routing (SPEC.md §3.5): where a repo's jobs can run, and why a job
  // landed where it did.
  routing: repo => { const [o, r] = repo.split('/'); return call('GET', `/api/ui/repos/${enc(o)}/${enc(r)}/routing`); },
  placement: id => call('GET', `/api/ui/jobs/${enc(id)}/placement`),
  // What this server can hand to agents: version, dist, targets, upgrade
  // command (SPEC.md §9.1).
  release: () => call('GET', '/api/ui/release'),
  costs: () => call('GET', '/api/ui/costs'),
  // What the cloud billed; saving replaces the days in rows.
  cloudCosts: () => call('GET', '/api/ui/cloud-costs'),
  saveCloudCosts: rows => call('PUT', '/api/ui/cloud-costs', { rows }),
  settings: () => call('GET', '/api/ui/settings'),
  saveSettings: s => call('PUT', '/api/ui/settings', s),
  // Only the fields given change (SettingsPatch): today the capacity target.
  patchSettings: p => call('PATCH', '/api/ui/settings', p),
  // The on-demand VMs that exist, and the two actions on them (SPEC.md §3.8).
  burst: () => call('GET', '/api/ui/burst'),
  scaler: signal => call('GET', '/api/ui/scaler', undefined, signal),
  burstResume: password => call('POST', '/api/ui/burst/resume', { password }),
  burstDeleteAll: password => call('POST', '/api/ui/burst/delete-all', { password }),
  // kind: 'poll' (the poller's read token) or 'provision' (optional, only
  // used to register runners).
  setToken: (token, kind = 'poll') => call('PUT', `/api/ui/settings/github-token${qs({ kind })}`, { token, kind }),
  clearToken: (kind = 'poll', password = '') => call('DELETE', `/api/ui/settings/github-token${qs({ kind })}`, { password }),
  // Alarms (SPEC.md §3.11): every answer is the AlarmStatus.
  alarms: () => call('GET', '/api/ui/alarms'),
  // password: only once there is a group.
  setAlarmToken: (token, password) => call('PUT', '/api/ui/alarms/token', { token, password }),
  removeAlarmToken: password => call('DELETE', '/api/ui/alarms/token', { password }),
  openAlarmGroup: password => call('POST', '/api/ui/alarms/group', { password }),
  patchAlarms: patch => call('PATCH', '/api/ui/alarms', patch), // password: only to switch off
  testAlarms: () => call('POST', '/api/ui/alarms/test', {}),
  createJoinToken: req => call('POST', '/api/ui/join-tokens', req),
  joinTokenStatus: id => call('GET', `/api/ui/join-tokens/${encodeURIComponent(id)}`),
  revokeJoinToken: id => call('DELETE', `/api/ui/join-tokens/${encodeURIComponent(id)}`, {}),
  // MCP access (SPEC.md §5.5). The opt-in has its own password-confirmed route.
  setMCPOperate: (enabled, password) => call('PUT', '/api/ui/settings/mcp-operate', { mcp_operate: enabled, password }),
  apiTokens: () => call('GET', '/api/ui/api-tokens'),
  createAPIToken: req => call('POST', '/api/ui/api-tokens', req),
  revokeAPIToken: id => call('DELETE', `/api/ui/api-tokens/${encodeURIComponent(id)}`, {}),
  // Connect GitHub (SPEC.md §4.1).
  githubDeviceStart: () => call('POST', '/api/ui/github/device', {}),
  githubDeviceStatus: () => call('GET', '/api/ui/github/device'),
  githubDeviceCancel: () => call('DELETE', '/api/ui/github/device', {}),
  // flowId: the flow_id shown with the staged identity; a stale one is 409.
  githubDeviceConfirm: flowId => call('POST', '/api/ui/github/device/confirm', { flow_id: flowId }),
  githubRepos: () => call('GET', '/api/ui/github/repos'),
  githubSync: () => call('GET', '/api/ui/github/sync'),
  // Starts a sync now. The server reads no body yet; a later {full: true} asks
  // for the full sync once a faster read is the default.
  // full: the full sync; else the fast read of the queue, unless the full one failed or is paused.
  retryGitHubSync: (full = false) => call('POST', '/api/ui/github/sync', full ? { full: true } : {}),
  githubConnection: () => call('GET', '/api/ui/github/connection'),
  githubDisconnect: () => call('DELETE', '/api/ui/github/connection', {}),
  // body: { client_id } or { app_url } (SPEC §4.1, Set up GitHub)
  githubAppSave: body => call('PUT', '/api/ui/github/app', body),
  githubAppClear: () => call('DELETE', '/api/ui/github/app', {}),
  // Run a repo on the fleet (SPEC.md §3.5). The token in provision() is
  // write-only: the server never echoes it.
  repoRunners: repo => call('GET', `/api/ui/repos/${repoPath(repo)}/runners`),
  provision: (repo, req) => call('POST', `/api/ui/repos/${repoPath(repo)}/provision`, req),
  // The repo's jobs new runners with this role on these platforms ("os/arch")
  // could take, before submit (SPEC.md §3.5).
  jobMatches: (repo, label, platforms) => call('GET', `/api/ui/repos/${repoPath(repo)}/job-matches?` +
    new URLSearchParams([['label', label], ...platforms.map(p => ['platform', p])]).toString()),
  provisionRequest: id => call('GET', `/api/ui/provision-requests/${enc(id)}`),
  cancelProvision: id => call('DELETE', `/api/ui/provision-requests/${enc(id)}`, {}),
  testWorkflow: repo => call('GET', `/api/ui/repos/${repoPath(repo)}/test-workflow`),
  dismissSetup: () => call('POST', '/api/ui/setup/dismiss', {}),
};

function repoPath(repo) {
  const [o, r] = String(repo).split('/');
  return `${enc(o)}/${enc(r || '')}`;
}
