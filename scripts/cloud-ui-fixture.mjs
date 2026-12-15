// Synthetic Cloud responses. No external requests or real account data.
import assert from 'node:assert/strict';

const wid = 'a'.repeat(32);
const shared = 'b'.repeat(32);
const uid = 'c'.repeat(32);
const device = 'd'.repeat(32);
const personal = 'e'.repeat(32);
const viewer = 'f'.repeat(32);
const at = Math.floor(Date.now() / 1000);
const repo = 'acme/web';
const account = { id: uid, fresh: true, providers: ['google'], sessions: [
  { id: 'current', current: true, created_at: at - 120, expires_at: at + 600 },
  { id: 'other', current: false, created_at: at - 600, expires_at: at + 600 },
] };
const ws = { id: wid, name: 'Build team', role: 'owner' };
const team = { id: shared, name: 'Viewer team', role: 'viewer' };
const build = { id: device, alias: 'build-1', mode: 'ci', os: 'linux', arch: 'amd64',
  cpu_pct: 23, mem_pct: 77, disk_pct: 56, last_seen: at - 5, online: true, busy: true,
  discovery: 'known', runner_count: 1, busy_count: 1, runners: [{ repo, id: 42, busy: true }] };
const laptop = { id: personal, alias: 'personal-1', mode: 'personal', os: 'darwin', arch: 'arm64',
  cpu_pct: null, mem_pct: 64, disk_pct: 31, last_seen: at - 900, online: false, busy: null,
  discovery: 'unknown', runner_count: null, busy_count: null, runners: [] };
const samples = Array.from({ length: 300 }, (_, i) => ({
  at: at - i * 60, cpu_pct: i === 1 ? null : i % 40, mem_pct: 33, disk_pct: null,
}));
const github = {
  selection_version: 'selection A',
  connected: true, stale: false, last_sync: at - 55, error: '',
  repos: [{ id: 1, name: repo, enabled: true }, { id: 2, name: 'acme/api', enabled: false }],
  jobs: [
    { id: 10, repo, status: 'queued', queued_at: at - 100, started_at: at - 100, url: 'javascript:void(0)' },
    { id: 11, repo, status: 'in_progress', queued_at: at - 120, started_at: at - 90, runner_id: 42 },
    { id: 12, repo: 'acme/api', status: 'completed', conclusion: 'success', queued_at: at - 180,
      started_at: at - 165, completed_at: at - 120, runner_id: 42, url: 'https://github.com/acme/api/actions/runs/1' },
  ],
};
const prefix = '/api/workspaces/';
const issuer = 'https://id.example.com';
const pricing = issuer + '/pricing';
const manage = issuer + '/account/billing';
const free = { plan: 'free', limit: 3, used: 2, verified: true, upgrade_url: pricing };
const pro = { ...free, plan: 'pro', limit: 25, upgrade_url: manage };
let state;
function reset(hosted) {
  state = structuredClone({ loggedIn: true, hosted, account, workspaces: [ws, team], devices: [build, laptop], github,
    invites: [], members: [{ id: uid, role: 'owner' }, { id: viewer, role: 'viewer' }], calls: [] });
  state.discovery = { json: { providers: hosted ? ['agentgrid'] : ['google', 'github'] } };
  if (hosted) state.account.providers = ['agentgrid'];
  state.plan = { ...free, upgrade_url: hosted ? pricing : '' };
  state.planReads = 0;
  state.deletionVersion = 'scope A';
  state.scopeReads = 0;
  state.pair = { code: 'TESTPAIRCODE', status: 'pending' };
}

// Only the terminal can confirm. Even a lost slot consumes the approval.
function confirmPair() {
  if (state.pair.status !== 'approved') return 'expired';
  state.pair.status = 'consumed';
  if (state.plan.used >= state.plan.limit) return 'device_limit';
  state.devices.push(build);
  state.plan.used++;
  return 'confirmed';
}

async function route(method, path, body, params, headers) {
  const response = await respond(method, path, body, params, headers);
  // Hold a copy, so a competing tab cannot change an in-flight response.
  const next = state.intercept;
  if (next && method === next.method && path.endsWith(next.suffix)) {
    state.intercept = null;
    const snapshot = structuredClone(response);
    next.started();
    await next.wait;
    return next.replace || snapshot;
  }
  return response;
}

function intercept(method, suffix, replace) {
  const started = Promise.withResolvers();
  const hold = Promise.withResolvers();
  state.intercept = { method, suffix, replace, started: started.resolve, wait: hold.promise };
  return { started: () => Promise.race([started.promise, new Promise((_, reject) => {
    setTimeout(() => reject(Error('Missing intercepted request')), 2500).unref();
  })]), release: hold.resolve };
}

async function respond(method, path, body, params, headers) {
  const { account, workspaces, devices, github, members, invites, calls } = state;
  const ok = json => ({ json });
  const error = (status, error) => ({ status, json: { error } });
  const after = url => ({ status: 303, headers: { Location: url } });
  if (path === '/api/auth/providers') {
    assert.equal(method, 'GET');
    return state.discovery;
  }
  if (state.hosted) assert(!/^\/api\/(recovery|identities)/.test(path));
  if (path === '/login/oauth/authorize') {
    state.github.connected = true;
    return after('https://example.com/?github=connected');
  }
  if (path.startsWith('/auth/')) {
    const intent = params.get('intent');
    assert.equal(method, 'GET');
    if (intent === 'login' && state.loggedIn) return after('/');
    if (state.hosted) {
      assert.equal(path, '/auth/agentgrid/start');
      assert.equal(intent, state.loggedIn ? 'reauth' : 'login');
    } else {
      assert.match(path, /^\/auth\/(google|github)\/start$/);
    }
    if (intent === 'reauth' && state.cancelVerification) return after('/?auth=cancelled');
    if (intent === 'link') account.providers.push('github');
    if (intent === 'reauth') {
      account.fresh = true;
      account.sessions.find(s => s.current).id += '-renewed';
    }
    state.loggedIn = true;
    return after('/');
  }
  if (path.startsWith('/api/') && path !== '/api/recovery') {
    const expected = headers['X-Cloud-Account'] || headers['x-cloud-account'];
    if (method !== 'GET' || path !== '/api/account') assert(expected, 'missing account precondition');
    if (expected && expected !== account.id) return error(403, 'account_changed');
  }
  if (method !== 'GET') {
    assert.equal(headers['Content-Type'] || headers['content-type'], 'application/json');
    calls.push(method + ' ' + path);
  }
  if (path === '/api/recovery') {
    if (state.recoveryOffline) return error(503, 'internal');
    if (body.code !== 'TEST_RECOVERY' || state.consumed) return error(401, 'invalid_code');
    state.consumed = true;
    state.loggedIn = true;
    return ok();
  }
  if (!state.loggedIn) return error(401, 'unauthorized');
  if (path === '/api/plan' || path === '/api/plan/refresh') {
    assert.equal(params.size, 0);
    assert.deepEqual(body, {});
    assert.equal(method, path === '/api/plan' ? 'GET' : 'POST');
    if (method === 'GET') state.planReads++;
    if (method === 'POST' && state.holdPlan) await state.holdPlan;
    if (state.planFailure) return error(state.planFailure, state.planError || 'TEST_UNTRUSTED');
    return ok(state.plan);
  }
  if (path === '/api/account' && method === 'GET') return ok(account);
  if (path === '/api/account' && !account.fresh) return error(403, 'reauth_required');
  if (path === '/api/account') {
    if (!state.deletionVersion || body.deletion_version !== state.deletionVersion) return error(409, 'deletion_scope_changed');
    assert.deepEqual(body, { deletion_version: state.deletionVersion });
  }
  if (path === '/api/logout' && state.holdLogout) {
    await state.holdLogout;
    return error(503, 'internal');
  }
  if (path === '/api/account' || path === '/api/logout') {
    state.loggedIn = false;
    if (state.cleanup && path === '/api/account') return error(500, 'cleanup_pending');
    return ok();
  }
  if (path === '/api/recovery/codes') return ok({ codes: ['TEST_BACKUP', 'TEST_SPARE'] });
  if (path === '/api/identities/github') {
    account.providers = ['google'];
    return ok();
  }
  if (path === '/api/sessions/other') {
    account.sessions.pop();
    return ok();
  }
  if (path === '/api/workspaces' && method === 'GET') {
    state.scopeReads++;
    if (state.scopeOffline) return error(503, 'internal');
    return ok({ workspaces, deletion_version: state.deletionVersion });
  }
  if (path === '/api/workspaces') {
    if (state.createError) return state.createError;
    const entry = { ...ws, id: '1'.repeat(32), name: body.name };
    workspaces.push(entry);
    state.deletionVersion += ' next';
    return ok({ id: entry.id });
  }
  if (path === '/api/invites/accept') {
    assert(body.code === 'TEST_INVITE');
    workspaces.push(team);
    state.deletionVersion += ' next';
    return ok({ id: shared });
  }

  const [id, ...parts] = path.slice(prefix.length).split('/');
  const suffix = parts.join('/');
  const viewing = id === shared;
  if (viewing) assert(!['members', 'invites', 'export', 'github/repos'].includes(suffix));
  if (!workspaces.some(w => w.id === id)) return error(404, 'not_found');
  if (suffix === 'devices' && state.holdDevices) await state.holdDevices;
  if (suffix === 'devices' && state.denyDevices) return error(403, 'forbidden');
  if (state.fail === suffix) return error(503, 'internal');
  if (suffix === 'members') return ok({ members, invites });
  if (suffix === 'invites') {
    invites.push({ id: 'invite', expires_at: at + 300 });
    return ok({ code: 'TEST_INVITE', expires_at: at + 300 });
  }
  if (suffix === 'invites/invite') { invites.pop(); return ok(); }
  if (suffix === 'members/' + viewer) { members.pop(); return ok(); }
  if (!suffix || suffix === 'members/' + uid) {
    state.workspaces = workspaces.filter(w => w.id !== id);
    state.deletionVersion += ' next';
    if (state.cleanup && !suffix) return error(500, 'cleanup_pending');
    return ok();
  }
  if (suffix === 'export') { state.exported = true; return ok({ devices }); }
  if (suffix === 'devices') return ok({ devices: viewing ? devices.map(d => ({ ...d, runners: [] })) : devices });
  if (suffix.startsWith('devices/')) {
    const selected = devices.find(d => d.id === parts[1]);
    if (method === 'DELETE') {
      assert(!viewing);
      state.plan.used--;
      devices.splice(devices.indexOf(selected), 1);
      return ok();
    }
    return ok({ device: selected, samples });
  }
  if (suffix.startsWith('pair/')) {
    const pair = state.pair;
    assert.equal(method, 'POST');
    assert.equal(id, wid);
    assert.equal(params.size, 0);
    if (!account.fresh) return error(403, 'reauth_required');
    if (body.code !== pair.code || !['pending', 'approved'].includes(pair.status)) return error(404, 'not_found');
    if (suffix === 'pair/deny') {
      assert.deepEqual(body, { code: pair.code });
      pair.status = 'denied';
      if (state.loseWithdrawal) return { lost: true };
      return ok();
    }
    if (suffix === 'pair/lookup') {
      const { alias, os, arch, mode } = build;
      return ok({ alias, os, arch, mode, ...(pair.status === 'approved' ? { approved: true } : { match: '012345' }) });
    }
    if (pair.status !== 'pending') return error(404, 'not_found');
    if (suffix === 'pair/approve') {
      assert(body.match === '012345');
      if (state.approvalDenied) {
        state.loggedIn = false;
        return error(403, 'account_denied');
      }
      if (state.plan.used >= state.plan.limit) return error(409, 'device_limit');
      pair.status = 'approved';
      if (state.loseApproval) return { lost: true };
      return ok();
    }
  }
  if (suffix === 'github' && method === 'GET') {
    return ok(viewing ? { ...github, selection_version: undefined } : github);
  }
  if (suffix === 'github/connect') return state.allowGithub
    ? ok({ url: 'https://github.com/login/oauth/authorize' }) : error(403, 'approval_pending');
  if (suffix === 'github/repos' || suffix === 'github') {
    if (state.githubFailure) return state.githubFailure;
    const version = github.selection_version;
    if (!viewing && (!version || body.selection_version !== version)) return error(409, 'selection_changed');
    if (suffix === 'github/repos') {
      assert.equal(method, 'POST');
      assert.deepEqual(body, { ids: github.repos.filter(r => body.ids.includes(r.id)).map(r => r.id), selection_version: version });
      github.repos.forEach(r => { r.enabled = body.ids.includes(r.id); });
    } else {
      assert.equal(method, 'DELETE');
      assert.deepEqual(body, viewing ? {} : { selection_version: version });
      github.connected = false;
      github.jobs = [];
    }
    if (!viewing) github.selection_version += ' next';
    return ok();
  }
  throw Error('Unexpected test request');
}

export { wid, shared, viewer, repo, ws, team, build, laptop, issuer, pricing, manage, free, pro, state, reset, confirmPair, route, intercept };
