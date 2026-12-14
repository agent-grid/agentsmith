// From the repository root: node scripts/cloud-ui.mjs [--browser=...] [--case=...]
// Use only invented data. No live server, OAuth, GitHub or credentials.
import assert from 'node:assert/strict';
import { browser } from './cloud-ui-browser.mjs';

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
  if (hosted) {
    state.account.providers = ['agentgrid'];
    state.plan = { ...free };
    state.planReads = 0;
  }
}

async function route(method, path, body, params, headers) {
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
    if (state.hosted) {
      assert.equal(path, '/auth/agentgrid/start');
      assert.equal(intent, state.loggedIn ? 'reauth' : 'login');
    } else {
      assert.match(path, /^\/auth\/(google|github)\/start$/);
    }
    if (intent === 'reauth' && state.cancelVerification) return after('/?auth=cancelled');
    if (intent === 'link') account.providers.push('github');
    if (intent === 'reauth') account.fresh = true;
    state.loggedIn = true;
    return after('/');
  }
  if (method !== 'GET') {
    assert.equal(headers['Content-Type'] || headers['content-type'], 'application/json');
    calls.push(method + ' ' + path);
  }
  if (path === '/api/recovery') {
    if (body.code !== 'TEST_RECOVERY') return error(401, 'invalid_code');
    state.loggedIn = true;
    return ok();
  }
  if (!state.loggedIn) return error(401, 'unauthorized');
  if (path === '/api/plan' || path === '/api/plan/refresh') {
    assert(state.hosted);
    assert.equal(params.size, 0);
    assert.deepEqual(body, {});
    assert.equal(method, path === '/api/plan' ? 'GET' : 'POST');
    if (method === 'GET') state.planReads++;
    if (state.planFailure) return error(state.planFailure, state.planError || 'TEST_UNTRUSTED');
    return ok(state.plan);
  }
  if (path === '/api/account' && method === 'GET') return ok(account);
  if (path === '/api/account' && !account.fresh) return error(403, 'reauth_required');
  if (path === '/api/account' || path === '/api/logout') {
    state.loggedIn = false;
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
  if (path === '/api/workspaces' && method === 'GET') return ok({ workspaces });
  if (path === '/api/workspaces') {
    const entry = { ...ws, id: '1'.repeat(32), name: body.name };
    workspaces.push(entry);
    return ok({ id: entry.id });
  }
  if (path === '/api/invites/accept') {
    assert(body.code === 'TEST_INVITE');
    workspaces.push(team);
    return ok({ id: shared });
  }

  const [id, ...parts] = path.slice(prefix.length).split('/');
  const suffix = parts.join('/');
  const viewing = id === shared;
  if (viewing) assert(!['members', 'invites', 'export', 'github/repos'].includes(suffix));
  if (!workspaces.some(w => w.id === id)) return error(404, 'not_found');
  if (suffix === 'devices' && state.holdDevices) await state.holdDevices;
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
    return ok();
  }
  if (suffix === 'export') { state.exported = true; return ok({ devices }); }
  if (suffix === 'devices') return ok({ devices: viewing ? devices.map(d => ({ ...d, runners: [] })) : devices });
  if (suffix.startsWith('devices/')) {
    const selected = devices.find(d => d.id === parts[1]);
    if (method === 'DELETE') {
      assert(!viewing);
      if (state.hosted) state.plan.used--;
      devices.splice(devices.indexOf(selected), 1);
      return ok();
    }
    return ok({ device: selected, samples });
  }
  if (suffix.startsWith('pair/')) {
    if (body.code !== 'TESTPAIRCODE') return error(404, 'not_found');
    if (suffix === 'pair/lookup') return ok({ ...build, match: '012345' });
    if (suffix === 'pair/approve') {
      assert(body.match === '012345');
      if (state.hosted && state.plan.used >= state.plan.limit) return error(409, 'device_limit');
      devices.push(build);
    }
    return ok();
  }
  if (suffix === 'github' && method === 'GET') return ok(github);
  if (suffix === 'github/connect') return state.allowGithub
    ? ok({ url: 'https://github.com/login/oauth/authorize' }) : error(403, 'approval_pending');
  if (suffix === 'github/repos') {
    assert.deepEqual(body.ids, [1, 2]);
    github.repos[1].enabled = true;
    return ok();
  }
  if (suffix === 'github') { github.connected = false; github.jobs = []; return ok(); }
  throw Error('Unexpected test request');
}

await browser(route, async ({ evaluate, wait, viewport, key, go, screenshot, download }) => {
  const q = JSON.stringify;
  const found = text => 'document.body?.innerText.includes(' + q(text) + ')';
  const see = text => wait(found(text), text);
  const gone = text => wait('!(' + found(text) + ')', 'dismissal');
  const click = async (text, selector = 'button,a,summary') => {
    const expression = '[...document.querySelectorAll(' + q(selector) + ')]' +
      '.find(e => e.innerText.trim() === ' + q(text) + ' && e.offsetWidth && !e.disabled && !e.closest("[inert]"))';
    await wait(expression + ' != null', 'control ' + text);
    await evaluate(expression + '.click()');
  };
  const action = text => click(text, 'dialog[open] button');
  const change = async (selector, value) => {
    const el = 'document.querySelector(' + q(selector) + ')';
    await wait(el + ' != null', selector);
    await evaluate('(()=>{const e=' + el + '; e.value=' + q(value) +
      '; for(const type of ["input","change"])e.dispatchEvent(new Event(type,{bubbles:true}))})()');
  };
  const check = async expr => assert(await evaluate(expr), 'Failed UI check: ' + expr);
  const page = (section, id = wid) => go('/#/' + id + '/' + section);
  const layout = async label => {
    await evaluate('document.fonts.ready.then(()=>true)');
    await check('document.documentElement.scrollWidth <= innerWidth');
    await check('[...document.querySelectorAll(".badge")].every(e => e.offsetHeight < 24)');
    await check('[...document.querySelectorAll("button,nav a,.button,h1,dialog,.panel,.stat")].every(e => e.scrollWidth <= e.clientWidth + 1)');
    if (process.argv.includes('--capture=' + label)) console.log('PNG:' + await screenshot());
  };
  const test = async (name, run) => {
    const only = process.argv.find(arg => arg.startsWith('--case='));
    if (only && only !== '--case=' + name) return;
    reset(name === 'agentgrid' || name === 'providers' || name.startsWith('plan'));
    await viewport(1366);
    await go('/?test=' + name);
    await see('build-1');
    await check('document.title.endsWith("AgentSmith Cloud")');
    await check('document.querySelector(".brand strong").textContent === "AgentSmith"');
    await run();
    console.log('Passed ' + name);
  };

  await test('fleet', async () => {
    await see('Unattributed');
    await layout('overview');
    await check('document.querySelectorAll("table a[href*=device]").length === 3');
    await check('!document.querySelector("a[href^=javascript]")');
    await click('Jobs');
    await see('Job history');
    await see('45s');
    await change('[aria-label="Job state"]', 'queue');
    await gone('Job 11');
    await change('[aria-label="Job state"]', 'all');
    await see('Job 11');
    state.devices.push({ ...build, id: '2'.repeat(32), alias: 'build-2' });
    state.github.stale = true;
    state.github.error = 'rate_limited';
    await click('Refresh');
    await see('Ambiguous');
    await see('limited requests');
    await viewport(360);
    await layout('queue');
    await click('Devices');
    await click('build-1');
    await see('Resource history');
    await change('[aria-label="History interval"]', '3600');
    await click('Latest readings · up to 60 samples');
    await check('document.querySelectorAll("details tbody tr").length > 50');
    await see('No readings in this interval');
    await layout('detail');
    await click('Revoke device');
    await action('Revoke device');
    await see('Device revoked.');
    await gone('build-1');
    await viewport(320);
    await layout('smallest');
  });


  await test('pair', async () => {
    state.devices = [];
    await viewport(390);
    await click('Refresh');
    await see('No devices yet');
    await layout('empty');
    await click('Add device');
    await see('Pair from the device');
    await gone('Local directory');
    await layout('setup');
    await change('[placeholder="12 characters"]', 'BADTESTCODEA');
    await click('Look up device');
    await see('invalid, expired or already used');
    await click('Install or upgrade the signed release');
    await change('[placeholder="vX.Y.Z"]', 'v1.2.3');
    await see('python3 -I scripts/cloud-install.py v1.2.3');
    await change('[aria-label="Operating system"]', 'windows');
    await see('py -3 -I scripts/cloud-install.py v1.2.3');
    await change('[aria-label="Reporting mode"]', 'ci');
    await change('[placeholder="acme/web"]', repo);
    await change('[placeholder="42"]', '42');
    await change('.mapping input[spellcheck=false]', 'C:\\runner');
    await see("--runner 'acme/web:42=C:\\runner'");
    await layout('mapping');
    await change('.mapping input[spellcheck=false]', "C:\\runner'&");
    await gone('--runner');
    await change('[placeholder="12 characters"]', 'testpaircode');
    await click('Look up device');
    await see('012345');
    await check('document.querySelector("dialog button[type=submit]").disabled');
    await action('Deny');
    await see('Pairing denied.');
    await change('[placeholder="12 characters"]', 'TESTPAIRCODE');
    await click('Look up device');
    await see('012345');
    await evaluate('document.querySelector("dialog input").click()');
    await action('Approve device');
    await see('Confirm on the device');
    await action('View devices');
    await see('All devices');
    await see('build-1');
  });

  await test('account', async () => {
    await click('Sign out');
    await see('Continue with Google');
    await see('Continue with GitHub');
    await gone('AgentGrid');
    await check('document.title === "AgentSmith Cloud"');
    await viewport(375);
    await layout('login');
    await key('Tab', 9);
    await check('document.activeElement.matches("a.button")');
    await key('Enter', 13);
    await see('build-1');
    state.account.fresh = false;
    await click('Account');
    await see('Verification required');
    await click('Generate codes');
    await gone('Verify with GitHub');
    await click('Verify with Google');
    await see('Recently verified');
    state.account.fresh = false;
    await click('Link GitHub');
    await click('Verify with Google');
    await see('Recently verified');
    await gone('Verify with Google');
    await click('Link GitHub');
    await see('Unlink GitHub');
    await click('Unlink GitHub');
    await action('Unlink GitHub');
    await see('GitHub unlinked.');
    await click('Generate codes');
    await action('Generate codes');
    await see('TEST_BACKUP');
    await action('I’ve saved my codes');
    await see('Recovery codes updated.');
    await click('Revoke session');
    await action('Revoke session');
    await see('Session revoked.');
    await click('Sign out');
    await click('Use a recovery code');
    await change('input[type=password]', 'TEST_RECOVERY');
    await click('Recover account');
    await see('Account security');
    await click('Delete account');
    await change('dialog input', 'DELETE');
    await action('Delete account');
    await see('Account deleted.');
    await go('/?auth=cancelled');
    await see('Sign-in cancelled');
  });

  // Inspect the DOM, including collapsed or hidden controls.
  const onlyShared = async intent => {
    const links = await evaluate('[...document.querySelectorAll(\'a[href^="/auth/"]\')].map(a => a.getAttribute("href"))');
    assert.deepEqual(links, intent ? ['/auth/agentgrid/start?intent=' + intent] : []);
    await check('!document.querySelector("input[type=password],input[type=email]")');
    assert.doesNotMatch(await evaluate('document.body.textContent'),
      /Google|email|(?:un)?link (?:GitHub|AgentGrid)|linked account|recovery code|generate codes|recover account|(?:continue|verify) with GitHub/i);
  };

  await test('agentgrid', async () => {
    await click('Sign out');
    await see('Your AgentGrid session is unchanged.');
    await see('Continue with AgentGrid');
    await see('read-only GitHub App');
    await see('account recovery');
    await see('Signing in grants no access to your desktop or repositories.');
    await see('Free includes 3 devices per account, with no trial required.');
    await see('AgentGrid Pro includes 25.');
    await onlyShared('login');
    await layout('shared-login');
    await viewport(320, 568);
    await layout('shared-login-mobile');
    await key('Tab', 9);
    await check('document.activeElement.matches("a.primary:focus-visible")');
    await key('Enter', 13);
    await see('build-1');
    state.account.fresh = false;
    await click('GitHub');
    await see('AgentGrid sign-in grants no repository access.');
    await see('Save repositories');
    state.cancelVerification = true;
    await click('Reconnect GitHub');
    await see('Verify with AgentGrid');
    await onlyShared('reauth');
    await click('Verify with AgentGrid');
    await see('Sign-in cancelled');
    await check('location.hash === "#/' + wid + '/github" && !location.search');
    assert.deepEqual(state.calls, ['POST /api/logout']);
    state.cancelVerification = false;
    await click('Account');
    await see('Verification required');
    await see('Signing out ends only this Cloud session');
    await see('Your shared AgentGrid account stays intact.');
    await onlyShared();
    await layout('shared-account-mobile');
    await click('Delete Cloud account');
    await see('Verify with AgentGrid');
    await see('confirm your identity in AgentGrid');
    await see('repeat the action');
    await onlyShared('reauth');
    await check('document.querySelector("dialog[open]").contains(document.activeElement)');
    await layout('shared-verify');
    await key('Tab', 9);
    await check('document.activeElement.matches("dialog a.primary")');
    await key('Enter', 13);
    await see('Recently verified');
    await check('location.hash === "#/account" && !document.querySelector("dialog[open]")');
    assert.deepEqual(state.calls, ['POST /api/logout']);
    await viewport(1366);
    await evaluate('document.querySelector("[aria-label=Dark]").click()');
    await layout('shared-account-dark');
    await click('Revoke session');
    await action('Revoke session');
    await see('Session revoked.');
    // Freshness expires while the dialog is open. Verification must neither
    // replay the DELETE nor restore the typed confirmation.
    await click('Delete Cloud account');
    await check('document.querySelector("dialog").innerText.includes("Your shared AgentGrid account stays intact.")');
    await check('document.querySelector("dialog button[type=submit]").disabled');
    state.account.fresh = false;
    await change('dialog input', 'DELETE');
    await action('Delete Cloud account');
    await see('Verify with AgentGrid');
    await onlyShared('reauth');
    await click('Verify with AgentGrid');
    await see('Recently verified');
    await onlyShared();
    await click('Delete Cloud account');
    await check('document.querySelector("dialog input").value === ""');
    await change('dialog input', 'DELETE');
    await action('Delete Cloud account');
    await see('Cloud account deleted. Your AgentGrid account is unchanged.');
    await onlyShared('login');
    assert.deepEqual(state.calls, ['POST /api/logout', 'DELETE /api/sessions/other',
      'DELETE /api/account', 'DELETE /api/account']);
    await go('/?auth=conflict&error=TEST_UNTRUSTED');
    await see('Try again with the account');
    await gone('TEST_UNTRUSTED');
    await check('!location.search');
    await onlyShared('login');
  });

  await test('plan', async () => {
    await see('2 of 3 devices');
    await see('Across all workspaces you own, including offline devices.');
    await check('document.querySelector(".plan strong").textContent === "Free"');
    await check('document.querySelector(".plan a").href === ' + q(pricing));
    await see('Use the same AgentGrid account');
    await check('document.querySelector(".plan a").rel === "noopener noreferrer"');
    await check('document.querySelector(".plan a").target === "_blank"');
    await layout('plan-free');
    await click('Account');
    await see('Upgrade in either product');
    await viewport(320, 568);
    await layout('plan-account-mobile');
    // Prevent any actual new tab or provider navigation. Return events often
    // arrive in pairs, and only one recheck should reach the API.
    await evaluate('document.addEventListener("click", e => { if (e.target.closest(".plan a")) e.preventDefault(); }, true)');
    await click('Upgrade to AgentGrid Pro');
    assert.deepEqual(state.calls, []);
    state.plan = { ...pro, used: 25 };
    await evaluate('window.dispatchEvent(new Event("focus")); document.dispatchEvent(new Event("visibilitychange"))');
    await see('25 of 25 devices');
    await see('Device limit reached.');
    await gone('Upgrade to AgentGrid Pro');
    await see('Manage AgentGrid Pro');
    await check('document.querySelector(".plan a").href === ' + q(manage));
    await check('document.querySelector(".plan a").rel === "noopener noreferrer"');
    await check('document.querySelector(".plan a").target === "_blank"');
    assert.deepEqual(state.calls, ['POST /api/plan/refresh']);
    await check('document.querySelector(".plan [role=status]").innerText.includes("Plan refreshed.")');
    await check('(()=>{const a=document.querySelector(".plan a");a.scrollIntoView({block:"center"});' +
      'const b=a.getBoundingClientRect();return a.contains(document.elementFromPoint(b.x+b.width/2,b.y+b.height/2))})()');
    await viewport(360, 820);
    await evaluate('window.scrollTo(0, 0)');
    await layout('plan-pro-full');
    await click('Manage AgentGrid Pro');
    state.plan.used = 23;
    await evaluate('document.dispatchEvent(new Event("visibilitychange")); window.dispatchEvent(new Event("focus"))');
    await see('23 of 25 devices');
    assert.deepEqual(state.calls, ['POST /api/plan/refresh', 'POST /api/plan/refresh']);
    state.plan.used = 24;
    await click('Refresh plan');
    await see('24 of 25 devices');
    await gone('Device limit reached.');
    assert.deepEqual(state.calls, Array(3).fill('POST /api/plan/refresh'));
    const reads = state.planReads;
    await page('devices', shared);
    await see('All devices');
    await check('!document.querySelector(".plan")');
    assert.equal(state.planReads, reads);
    await gone('Add device');
    await click('Account');
    await see('24 of 25 devices');
  });

  await test('plan-limit', async () => {
    state.plan.used = 3;
    await click('Add device');
    await see('3 of 3 devices');
    await see('Device limit reached.');
    await check('document.querySelector("form button[type=submit]").disabled');
    await viewport(360);
    await layout('plan-at-limit');
    state.plan.used = 2;
    await click('Refresh plan');
    await see('2 of 3 devices');
    await change('[placeholder="12 characters"]', 'TESTPAIRCODE');
    await click('Look up device');
    await see('012345');
    // A different workspace filled the last slot while this dialog was open.
    state.plan.used = 3;
    await evaluate('document.querySelector("dialog input").click()');
    await action('Approve device');
    await see('Pairing stopped at the device limit');
    await see('3 of 3 devices');
    await check('!document.querySelector("dialog[open]")');
    await check('document.querySelector("form button[type=submit]").disabled');
    assert.equal(state.devices.length, 2);
    state.plan = { ...pro, used: 25 };
    await click('Refresh plan');
    await see('25 of 25 devices');
    await check('document.querySelector("form button[type=submit]").disabled');
    await gone('upgrade to Pro for 25 devices');
    state.plan = { ...pro, used: 24 };
    await click('Refresh plan');
    await see('24 of 25 devices');
    await gone('Pairing stopped at the device limit');
    await change('[placeholder="12 characters"]', 'TESTPAIRCODE');
    await click('Look up device');
    await see('012345');
    await evaluate('document.querySelector("dialog input").click()');
    await action('Approve device');
    await see('checked again at confirmation');
  });

  await test('plan-downgrade', async () => {
    state.plan = { ...pro, used: 5 };
    await click('Devices');
    await see('5 of 25 devices');
    state.plan = { ...free, used: 5 };
    await click('Refresh plan');
    await see('Over the device limit');
    await see('5 of 3 devices');
    await see('Your existing devices are kept.');
    await see('remove 3 devices');
    await see('personal-1');
    await see('build-1');
    for (const width of [1366, 981, 760, 390, 320]) {
      await viewport(width);
      await layout('plan-downgrade');
    }
    await click('personal-1');
    await click('Revoke device');
    await action('Revoke device');
    await see('4 of 3 devices');
    await gone('personal-1');
    await see('build-1');
    assert.equal(state.devices.length, 1);
    state.planFailure = 503;
    await click('Refresh plan');
    await see('Plan unavailable');
    await gone('TEST_UNTRUSTED');
    await click('build-1');
    await click('Revoke device');
    await action('Revoke device');
    await see('No devices yet');
    assert.equal(state.devices.length, 0);
  });

  await test('plan-trust', async () => {
    await click('Add device');
    await see('2 of 3 devices');
    for (const upgrade_url of ['', 'javascript:void(0)', '/pricing', '//id.example.com/pricing', manage,
      pricing.replace('https:', 'http:'), pricing + '?code=TEST', pricing + '#TEST', pricing + '?', pricing + '#',
      pricing.replace('://', '://fake@'), pricing.replace('://', '://:fake@'), pricing.replace('://', '://@'),
      pricing + '?return=TEST', issuer + '/other', pricing + '/', issuer + '/other/../pricing',
      issuer + '/%70ricing', ' ' + pricing, 'https://ID.example.com/pricing',
      ...['0', '443', '08443', '65536', 'bad'].map(port => issuer + ':' + port + '/pricing')]) {
      state.plan = { ...free, upgrade_url };
      await click('Refresh plan');
      await wait('!document.querySelector(".plan [href]") && !document.querySelector(".plan button").disabled', 'safe plan link');
      await gone('Upgrade to AgentGrid Pro');
    }
    const alternate = 'https://login.example.com:8443/pricing';
    state.plan = { ...free, upgrade_url: alternate };
    await click('Refresh plan');
    await see('Upgrade to AgentGrid Pro');
    await check('document.querySelector(".plan a").href === ' + q(alternate));
    state.plan = { ...pro, upgrade_url: pricing };
    await click('Refresh plan');
    await see('2 of 25 devices');
    await check('!document.querySelector(".plan [href]")');
    for (const invalid of [{ ...pro, verified: false }, { ...free, limit: 25 },
      { ...free, used: -1 }, { ...free, used: 1.5 }, { ...free, plan: 'TEST_UNTRUSTED' }]) {
      state.plan = invalid;
      await click('Refresh plan');
      await see('Plan unavailable');
      await gone('TEST_UNTRUSTED');
      await check('document.querySelector("form button[type=submit]").disabled');
    }
    state.plan = { ...free, verified: false };
    await click('Refresh plan');
    await see('Pro status unverified');
    await see('2 of 3 devices');
    await check('!document.querySelector("form button[type=submit]").disabled');
    state.planFailure = 401;
    await click('Refresh plan');
    await see('Your session ended');
    await gone('2 of 3 devices');
  });

  await test('plan-denied', async () => {
    await see('2 of 3 devices');
    state.planFailure = 403;
    await click('Refresh plan');
    await see('Plan unavailable');
    await click('build-1');
    await see('Revoke device');
    await click('All devices');
    await see('Plan unavailable');
    state.planError = 'account_denied';
    await click('Refresh plan');
    await see('Your session ended');
    await see('Continue with AgentGrid');
    await gone('build-1');
    await check('!document.querySelector(".shell, .plan, dialog") && !location.hash');

    // An ordinary GET can also discover a revoked account after a
    // successful session check. Discard the fleet even if its API succeeds.
    state.planFailure = null;
    await go('/?test=plan-reopened');
    await see('build-1');
    await see('2 of 3 devices');
    state.planFailure = 403;
    await click('Refresh');
    await see('Your session ended');
    await gone('2 of 3 devices');
    await gone('build-1');
    await gone('personal-1');
    await check('!document.querySelector(".shell, .plan, dialog") && !location.hash');
  });

  await test('providers', async () => {
    state.account.providers = ['agentgrid', 'google'];
    await click('Account');
    await see('Sign-in options unavailable');
    await onlyShared();
    await gone('Verify identity');
    await gone('Delete Cloud account');
    await viewport(320);
    await layout('providers-unavailable');
    state.discovery = { status: 503, json: { error: 'TEST_UNTRUSTED' } };
    await click('Sign out');
    await wait('document.querySelector(".login") && !document.body.innerText.includes("Sign out")', 'signed out');
    await see('Sign-in options unavailable');
    await gone('TEST_UNTRUSTED');
    await onlyShared();
    for (const json of [{}, { providers: 'agentgrid' }, { providers: [] }, { providers: ['github'] },
      { providers: ['agentgrid', 'agentgrid'] }, { providers: ['google', 'github', 'agentgrid'] },
      { providers: ['TEST_UNTRUSTED'] }, { providers: ['google', 'google'] }]) {
      state.discovery = { json };
      await click('Retry');
      await see('Sign-in options unavailable');
      await gone('TEST_UNTRUSTED');
      await onlyShared();
    }
    state.discovery = { json: { providers: ['agentgrid'] } };
    await click('Retry');
    await see('Continue with AgentGrid');
    await onlyShared('login');
    assert.deepEqual(state.calls, ['POST /api/logout']);
  });

  await test('team', async () => {
    await click('Workspaces');
    await click('Invite viewer');
    await see('TEST_INVITE');
    await action('Done');
    await click('Revoke invitation');
    await action('Revoke invitation');
    await see('No outstanding invitations.');
    await click('Remove viewer');
    await action('Remove viewer');
    await gone('Remove viewer');
    await click('Export JSON');
    await wait('!document.querySelector("[inert]")', 'export completion');
    assert(state.exported);
    await change('[aria-label=Workspace]', shared);
    await see('build-1');
    assert.equal(download(), 'agentsmith-history.json');
    await gone('Add device');
    await click('Workspaces');
    await click('Leave workspace');
    await action('Leave workspace');
    await see('You left the workspace.');
    await click('Join workspace');
    await change('dialog input', 'TEST_INVITE');
    await action('Join workspace');
    await see('Joined as a viewer.');
    await click('Workspaces');
    await click('Create workspace');
    await change('dialog input', 'New team');
    await action('Create workspace');
    await see('Workspace created.');
    await click('Workspaces');
    await click('Delete workspace');
    await change('dialog input', 'New team');
    await action('Delete workspace');
    await see('Workspace deleted.');
    await viewport(320);
    await layout('team');
  });

  await test('github', async () => {
    await click('GitHub');
    await see('Save repositories');
    await evaluate('document.querySelectorAll(".choice input")[1].click()');
    await click('Save repositories');
    await see('Repository selection saved.');
    await page('github', shared);
    await see('your own GitHub account');
    await gone('Save repositories');
    await click('Disconnect GitHub');
    await see('Other members keep their connections.');
    await action('Disconnect GitHub');
    await see('GitHub disconnected.');
    await click('Connect GitHub');
    await see('awaiting organization approval');
    state.allowGithub = true;
    await click('Connect GitHub');
    await see('GitHub connected.');
    await check('location.hash === "#/' + shared + '/github"');
    await go('/?github=saml_required');
    await see('organization’s SSO');
    await check('!location.search');
  });

  await test('errors', async () => {
    await evaluate('document.querySelector("[aria-label=Light]").click()');
    await check('document.documentElement.dataset.theme === "light"');
    await layout('light');
    state.fail = 'devices';
    // Keep the fetch pending until the loading state has been inspected.
    let release;
    state.holdDevices = new Promise(resolve => { release = resolve; });
    try {
      await click('Devices');
      await wait('document.querySelector("main p[role=status]") != null', 'loading state');
      await gone('build-1');
      await layout('loading');
    } finally {
      release();
      state.holdDevices = null;
    }
    await see('temporarily unavailable');
    await layout('error');
    state.fail = null;
    state.devices[0].alias = '<img src=x>' + 'a'.repeat(50);
    await click('Retry');
    await see('<img src=x>');
    await check('!document.querySelector("td img")');
    for (const width of [1440, 1024, 981, 820, 761, 540, 414, 390, 360, 320]) {
      await viewport(width);
      await layout('edge');
    }
    state.loggedIn = false;
    await click('Refresh');
    await see('Your session ended');
    await gone('personal-1');
  });

  await test('access', async () => {
    state.workspaces = [];
    await click('Devices');
    await see('No workspaces yet');
    await gone('Add device');
    await click('Join workspace');
    await change('dialog input', 'TEST_INVITE');
    await action('Join workspace');
    await see('Joined as a viewer.');
    await page('setup', shared);
    await see('personal-1');
    await gone('Pair from the device');
    await check('!document.querySelector("a[href$=setup]")');
    await click('Devices');
    await see('All devices');
    state.workspaces = [];
    await click('Refresh');
    await see('Workspace access changed.');
    await gone('personal-1');
    await see('No workspaces yet');
  });
});
