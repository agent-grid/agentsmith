// From the repository root: node scripts/cloud-ui.mjs [--browser=...] [--case=...]
// Use only invented data. No live server, OAuth, GitHub or credentials.
import assert from 'node:assert/strict';
import { browser } from './cloud-ui-browser.mjs';
import {
  wid, shared, viewer, repo, ws, team, build, laptop, issuer, pricing, manage, free, pro,
  state, reset, confirmPair, route, intercept,
} from './cloud-ui-fixture.mjs';

await browser(route, async ({ evaluate, wait, viewport, key, hover, go, otherTab, screenshot, download }) => {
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
    // A dialog title can wrap, but the close control must stay beside it.
    await check('[...document.querySelectorAll("dialog[open] > .item")].every(row => {' +
      'const title = row.querySelector("h2").getBoundingClientRect();' +
      'const close = row.querySelector("button").getBoundingClientRect();' +
      'return close.left >= title.right && close.top < title.bottom && title.top < close.bottom; })');
    if (process.argv.includes('--capture=' + label)) console.log('PNG:' + await screenshot());
  };
  let ran = 0;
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
    ran++;
    console.log('Passed ' + name);
  };

  await test('fleet', async () => {
    await see('Unattributed');
    await see('Success');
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
    await viewport(1366);
    await layout('detail-wide');
    await check('[...document.querySelectorAll(".stat .meter svg")].every(e => e.clientWidth === e.parentElement.clientWidth)');
    await check('[...document.querySelectorAll(".stats .stat")].every(e => !e.querySelector(".sub .mono, .sub .muted"))');
    await viewport(360);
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


  await test('ci-guidance', async () => {
    await click('Add device');
    await change('[aria-label="Reporting mode"]', 'ci');
    await change('[placeholder="acme/web"]', repo);
    await change('[placeholder="42"]', '42');
    await change('.mapping input[spellcheck=false]', '/opt/runner');
    await see('--runner');
    await check(`(() => {
      const command = [...document.querySelectorAll('.copy')].find(el => el.innerText.includes('--runner'));
      const notice = [...command.closest('section').querySelectorAll('.attention')].find(el => el.innerText.includes('isolated'));
      return notice && notice.offsetHeight && notice.getBoundingClientRect().bottom <= command.getBoundingClientRect().top &&
        ['private test repository', 'isolated', 'reporter state', 'manual workflow', 'unique label',
        'secrets', 'checkout', 'untrusted inputs'].every(part => notice.innerText.includes(part));
    })()`);
    const alias = '.columns input';
    await change(alias, 'a'.repeat(43));
    await gone('--runner');
    await see('43 consecutive');
    await change(alias, 'a'.repeat(42));
    await see('--runner');
    await change('[placeholder="acme/web"]', 'acme/' + 'b'.repeat(43));
    await gone('--runner');
    await see('43 consecutive');
    await change('[aria-label="Reporting mode"]', 'personal');
    await gone('private test repository');
    await see('--mode personal');
  });

  await test('pair', async () => {
    state.devices = [];
    state.plan.used = 0;
    await viewport(390);
    await click('Refresh');
    await see('No devices yet');
    await layout('empty');
    await click('Add device');
    await see('Pair from the device');
    await see('0 of 3 devices');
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
    await layout('match');
    await action('Deny');
    await see('Pairing denied.');
    assert.equal(state.pair.status, 'denied');
    state.pair = { code: 'TESTNEXTCODE', status: 'pending' };
    await change('[placeholder="12 characters"]', state.pair.code);
    await click('Look up device');
    await see('012345');
    await evaluate('document.querySelector("dialog input").click()');
    await action('Approve device');
    await see('Confirm on the device');
    await layout('approved');
    assert.equal(state.devices.length, 0);
    assert.equal(state.plan.used, 0);
    assert.equal(confirmPair(), 'confirmed');
    assert.equal(confirmPair(), 'expired');
    assert.equal(state.plan.used, 1);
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
    await check('location.hash === "#/' + wid + '/account" && !document.querySelector("dialog[open]")');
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
    await see('Delete Cloud account?');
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
    await see('Delete Cloud account?');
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

  const beginApproval = async () => {
    await click('Add device');
    await change('[placeholder="12 characters"]', 'TESTPAIRCODE');
    await click('Look up device');
    await see('012345');
    await evaluate('document.querySelector("dialog input").click()');
  };

  const approvePair = async () => {
    state.devices = [laptop];
    state.plan.used = 1;
    await beginApproval();
    await action('Approve device');
    await see('Withdraw approval');
    await check('document.querySelector(\'[placeholder="12 characters"]\').value === ""');
    await check('!JSON.stringify([document.body.innerHTML, location.href, history.state, localStorage, sessionStorage]).includes("TESTPAIRCODE")');
    assert.equal(state.pair.status, 'approved');
    assert.equal(state.devices.length, 1);
    assert.equal(state.plan.used, 1);
  };

  await test('pair-withdraw', async () => {
    await approvePair();
    await action('Withdraw approval');
    await see('Approval withdrawn.');
    await gone('Confirm on the device');
    assert.equal(state.pair.status, 'denied');
    assert.equal(confirmPair(), 'expired');
    assert.equal(state.devices.length, 1);
    assert.equal(state.plan.used, 1);
  });

  await test('pair-close', async () => {
    await approvePair();
    await see('Closing this dialog won’t cancel pairing');
    await key('Escape', 27);
    await wait('!document.querySelector("dialog")', 'approval dialog removal');
    assert(!state.calls.some(path => path.endsWith('/pair/deny')));
    assert.equal(confirmPair(), 'confirmed');
  });

  const unavailableWithdrawal = async () => {
    await action('Withdraw approval');
    await see('Withdrawal unconfirmed');
    await see('revoke the device');
    await check('document.querySelector("dialog p").textContent.startsWith("Check Devices")');
    await gone('Approval withdrawn.');
    await gone('type “yes”');
  };

  await test('pair-expired', async () => {
    await approvePair();
    state.pair.status = 'expired';
    assert.equal(confirmPair(), 'expired');
    await unavailableWithdrawal();
    await see('code may have expired');
    assert.equal(state.devices.length, 1);
  });

  await test('pair-lost-slot', async () => {
    await approvePair();
    state.plan.used = state.plan.limit;
    assert.equal(confirmPair(), 'device_limit');
    await see('free a slot and pair again');
    await unavailableWithdrawal();
    state.plan.used--;
    assert.equal(confirmPair(), 'expired');
    assert.equal(state.devices.length, 1);
  });

  await test('pair-confirmed', async () => {
    await approvePair();
    assert.equal(confirmPair(), 'confirmed');
    await unavailableWithdrawal();
    await action('View devices');
    await see('All devices');
    await see('build-1');
    await gone('Pairing approved.');
    assert.equal(state.plan.used, 2);
  });

  await test('pair-retry', async () => {
    await viewport(320);
    await approvePair();
    state.fail = 'pair/deny';
    await unavailableWithdrawal();
    await layout('withdraw-retry');
    state.fail = null;
    await action('Retry withdrawal');
    await see('Approval withdrawn.');
    assert.equal(state.pair.status, 'denied');
  });

  await test('plan-approval-denied', async () => {
    await beginApproval();
    state.approvalDenied = true;
    await action('Approve device');
    await wait('!document.querySelector(".shell") || document.querySelector("dialog .problem")?.innerText', 'approval result');
    await check('!document.querySelector(".shell, .plan, dialog[open]")');
    await see('Your session ended');
    await see('Continue with AgentGrid');
    await gone('Build team');
    await gone('012345');
    assert.equal(state.devices.length, 2);
  });

  await test('direct-limit', async () => {
    await beginApproval();
    state.plan.used = 3;
    await action('Approve device');
    await wait('document.querySelector(".problem .attention") != null', 'approval conflict');
    await check('!document.querySelector("dialog[open]")');
    await see('Pairing stopped at the device limit');
    await see('3 of 3 devices');
    await check('document.querySelector(".plan strong").textContent === "Free"');
    await check('!document.querySelector(".plan a[href]")');
    await check('document.querySelector("form button[type=submit]").disabled');
    await check('document.querySelector("form [role=status]").innerText.includes("limit")');
    await click('Account');
    await see('Account security');
    await see('3 of 3 devices');
    await gone('AgentGrid');
    await layout('direct-full');
  });

  const visible = () => evaluate('document.dispatchEvent(new Event("visibilitychange"))');
  const writes = suffix => state.calls.filter(path => path.endsWith(suffix)).length;
  const codeCleared = async () => {
    await check('document.querySelector(\'[placeholder="12 characters"]\').value === ""');
    await check('!JSON.stringify([document.body.innerHTML, location.href, history.state, localStorage, sessionStorage]).includes("TESTPAIRCODE")');
  };

  await test('pair-rejected', async () => {
    await beginApproval();
    await otherTab(async () => {
      await page('setup');
      await change('[placeholder="12 characters"]', state.pair.code);
      await click('Look up device');
      await action('Deny');
      await see('Pairing denied.');
    }, true);
    await action('Approve device');
    await see('Approval rejected');
    await gone('Approve device');
    await gone('Approval unconfirmed');
    await gone('Withdraw approval');
    await codeCleared();
    assert.equal(writes('/pair/approve'), 1);
    assert.equal(writes('/pair/deny'), 1);
  });

  await test('pair-deny-lost', async () => {
    await beginApproval();
    state.loseWithdrawal = true;
    await action('Deny');
    await see('Denial unconfirmed');
    await gone('Approve device');
    await gone('012345');
    await codeCleared();
    assert.equal(writes('/pair/approve'), 0);
    assert.equal(writes('/pair/deny'), 1);
    assert.equal(state.pair.status, 'denied');
  });

  await test('withdraw-lost', async () => {
    await approvePair();
    state.loseWithdrawal = true;
    await unavailableWithdrawal();
    await gone('Retry withdrawal');
    await codeCleared();
    assert.equal(writes('/pair/deny'), 1);
    assert.equal(state.pair.status, 'denied');
  });

  await test('pair-lost', async () => {
    state.loseApproval = true;
    await beginApproval();
    await viewport(320);
    await action('Approve device');
    await see('Approval unconfirmed');
    await gone('Approve device');
    await gone('type “yes”');
    await codeCleared();
    await layout('approval-uncertain');
    await action('Withdraw approval');
    await see('Approval withdrawn.');
    assert.equal(state.pair.status, 'denied');
    assert.equal(writes('/pair/approve'), 1);
    assert.equal(writes('/pair/deny'), 1);
  });

  await test('plan-pair-reauth', async () => {
    await approvePair();
    state.account.fresh = false;
    await action('Withdraw approval');
    await see('Verify with AgentGrid');
    await see('enter the pairing code again');
    await gone('Withdrawal unconfirmed');
    await codeCleared();
    state.plan.used = 3;
    await click('Verify with AgentGrid');
    await see('3 of 3 devices');
    await see('Look up device');
    await codeCleared();
    assert.equal(writes('/pair/lookup'), 1);
    assert.equal(writes('/pair/deny'), 1);
    await change('[placeholder="12 characters"]', state.pair.code);
    await click('Check existing approval');
    await see('Already approved');
    await check('!document.querySelector("dialog").innerText.includes("type ")');
    await check('!document.querySelector("dialog .copy")');
    await check('!document.querySelector("dialog .match")');
    await gone('all six digits');
    await gone('Approve device');
    await codeCleared();
    await viewport(360);
    await layout('pair-resume');
    state.loseWithdrawal = true;
    await unavailableWithdrawal();
    await action('View devices');
    await see('All devices');
    assert.equal(state.pair.status, 'denied');
    assert.equal(writes('/pair/approve'), 1);
    assert.equal(writes('/pair/deny'), 2);
  });

  await test('pair-lookup-approved', async () => {
    await approvePair();
    await key('Escape', 27);
    await wait('!document.querySelector("dialog")', 'approval dialog removal');
    state.account.fresh = false;
    await change('[placeholder="12 characters"]', state.pair.code);
    await click('Look up device');
    await see('Verify with Google');
    await codeCleared();
    await click('Verify with Google');
    // The old page also contains the lookup form behind the modal.
    await gone('Verify with Google');
    await see('Look up device');
    await codeCleared();
    await change('[placeholder="12 characters"]', state.pair.code);
    await click('Look up device');
    await see('Already approved');
    await check('!document.querySelector("dialog").innerText.includes("type ")');
    await check('!document.querySelector("dialog .copy")');
    await check('!document.querySelector("dialog .match")');
    await gone('Approve device');
    await action('Withdraw approval');
    await see('Approval withdrawn.');
    assert.equal(writes('/pair/approve'), 1);
  });

  await test('manual-stale', async () => {
    await click('Jobs');
    await see('Job 10');
    await change('[aria-label="Job state"]', 'queue');
    state.fail = 'github';
    await click('Refresh');
    await see('Update failed');
    await check(found('Showing data as of'));
    await check(found('Job 10'));
    await gone('Job 11');
    await viewport(320);
    await layout('jobs-stale-mobile');
    state.fail = null;
    state.github.jobs[0].id = 30;
    await click('Retry');
    await see('Job 30');
    await gone('Showing data as of');
    state.workspaces = [];
    await click('Refresh');
    await see('Workspace access changed.');
    await gone('Job 30');
  });

  await test('mixed-access', async () => {
    await click('Jobs');
    await see('Job 10');
    // A fast transient error must not mask a slower access denial.
    await evaluate(`(() => {
      const read = window.fetch;
      window.fetch = async (...args) => {
        const response = await read(...args);
        if (response.status === 503) window.failedRead = true;
        return response;
      };
    })()`);
    let release;
    state.holdDevices = new Promise(resolve => { release = resolve; });
    state.fail = 'github';
    state.denyDevices = true;
    try {
      await click('Refresh');
      await wait('window.failedRead', 'first failed read');
    } finally {
      release();
    }
    await see('Access denied');
    await gone('Job 10');
    await gone('Showing data as of');
  });

  const restrict = () => {
    state.github.repos = [{ ...state.github.repos[1], enabled: true }];
    state.github.jobs = state.github.jobs.slice(2);
  };
  const noPrivateRows = () => check('!document.body.innerHTML.includes(' + q(repo) +
    ') && !document.body.innerHTML.includes("Job 11")');

  await test('restricted-siblings', async () => {
    const all = structuredClone(state.github);
    for (const section of ['jobs', 'overview', 'device/' + build.id]) {
      await page(section);
      await see(section === 'jobs' ? 'Job history' : section === 'overview' ? 'Actions' : 'Resource history');
      await see('Job 11');
      if (section === 'jobs') await change('[aria-label=Repository]', repo);
      restrict();
      state.fail = section.startsWith('device/') ? 'devices/' + build.id : 'devices';
      await click('Refresh');
      await wait(found('Update failed'), 'sibling failure on ' + section.split('/')[0]);
      await noPrivateRows();
      state.fail = null;
      state.github = structuredClone(all);
      await click('Retry');
      await see('Job 11');
      if (section === 'jobs') await check('document.querySelector("[aria-label=Repository]").value === ""');
    }
  });

  await test('restricted-success', async () => {
    await click('Jobs');
    await see('Job 11');
    state.fail = 'devices';
    state.github.jobs = state.github.jobs.slice(2);
    await click('Refresh');
    await see('Update failed');
    await noPrivateRows();
    state.fail = null;
    await click('GitHub');
    await see('Save repositories');
    await change('input[type=search]', repo);
    await otherTab(async () => {
      state.github.error = 'reauth_required';
      state.github.stale = true;
      await page('account');
      await see('Account security');
    });
    await see('GitHub authorization expired');
    await noPrivateRows();
    await check('!document.querySelector("input[type=search], .choice")');
    await click('Jobs');
    await see('Job history');
    await gone('Job 12');
    await gone('acme/api');
    assert.equal(state.calls.length, 0);
  });

  await test('viewer-return', async () => {
    await page('github', shared);
    await see(repo);
    await click('Disconnect GitHub');
    await see('Disconnect GitHub?');
    await otherTab(async () => {
      await page('github');
      await see('Save repositories');
      await evaluate('document.querySelector(".choice input").click()');
      await click('Save repositories');
      await action('Stop tracking');
      await see('Repository selection saved.');
    });
    await see('No available repositories');
    await noPrivateRows();
    await check('!document.querySelector("dialog[open]")');
    assert.equal(writes('/github'), 0);
  });

  await test('overlap-return', async () => {
    await page('jobs', shared);
    await see('Job 11');
    const old = intercept('GET', '/github');
    try {
      await click('Refresh');
      await old.started();
      restrict();
      await otherTab(async () => {
        await page('jobs', shared);
        await see('Job 12');
      });
      await gone('Job 11');
    } finally {
      old.release();
    }
    await wait('!document.querySelector("header button").disabled', 'refresh complete');
    await see('Job 12');
    await noPrivateRows();
  });

  await test('repository-denial', async () => {
    await click('GitHub');
    await see('Save repositories');
    await change('input[type=search]', repo);
    state.githubFailure = { status: 403, json: { error: 'reauth_required' } };
    await evaluate('document.querySelectorAll(".choice input")[1].click()');
    await click('Save repositories');
    await see('GitHub authorization');
    await see('Reconnect GitHub');
    await noPrivateRows();
    await check('!document.querySelector("dialog[open],input[type=search],.choice")');
    await viewport(360);
    await check('new Set([...document.querySelectorAll(".attention button")].map(b => b.offsetTop)).size === 1');
    await layout('provider-reauth');
    assert.equal(writes('/github/repos'), 1);
    state.githubFailure = null;
    await page('overview');
    await see('Job 11');
    await click('GitHub');
    await see('Save repositories');
    state.account.fresh = false;
    state.githubFailure = { status: 403, json: { error: 'reauth_required' } };
    await evaluate('document.querySelectorAll(".choice input")[1].click()');
    await click('Save repositories');
    await see('Verify with Google');
    await noPrivateRows();
    assert.equal(writes('/github/repos'), 2);
  });

  await test('disclosures', async () => {
    await click('Devices');
    await click('build-1');
    await click('Latest readings · up to 60 samples');
    await change('[aria-label="History interval"]', '3600');
    await check('document.querySelector("details.readings").open && !document.querySelector("details").open');
    await click('Device ID');
    state.devices[0].alias = 'build-2';
    await click('Refresh');
    await see('build-2');
    await check('document.querySelectorAll("details[open]").length === 2');
  });

  await test('keyboard-return', async () => {
    await click('Account');
    await see('Account security');
    await evaluate('document.querySelector("main button.danger").focus()');
    await check('document.activeElement.innerText === "Delete account"');
    await key('Space', 32);
    await see('Delete account?');
    await key('Escape', 27);
    await wait('!document.querySelector("dialog")', 'dialog dismissal');
    await check('document.activeElement.matches("main button.danger:focus-visible")');
    await click('Jobs');
    await see('Job history');
    await evaluate('document.querySelector("header button").focus()');
    await key('Space', 32);
    await wait('!document.querySelector("header button").disabled', 'manual read complete');
    await check('document.activeElement.matches("header button:focus-visible")');
  });

  await test('warning-shape', async () => {
    state.github.stale = true;
    state.github.error = 'rate_limited';
    await click('Jobs');
    await see('limited requests');
    await viewport(360);
    await check('document.querySelector(".state.warn .ico")?.getBoundingClientRect().width >= 14');
    await check('document.querySelector(".attention").getAttribute("role") === "alert"');
    await layout('warning-shape');
  });

  await test('theme-focus', async () => {
    await viewport(320);
    for (const mode of ['Dark', 'Light', 'System', 'Dark']) {
      await evaluate('document.querySelector("[aria-label=' + mode + ']").click()');
      await check('document.activeElement.matches("[aria-label=' + mode + '][aria-pressed=true]")');
      await check('document.querySelectorAll(".themes [aria-pressed=true]").length === 1');
    }
  });

  await test('narrow', async () => {
    await viewport(320, 568);
    await evaluate('document.fonts.ready.then(() => true)');
    await check('document.querySelector(".brand strong").getBoundingClientRect().right <= document.querySelector(".themes").getBoundingClientRect().left');
    await check('[...document.querySelectorAll("td a")].every(a => a.offsetHeight >= 44)');
    await click('build-1');
    await see('Resource history');
    await check('[...document.querySelectorAll("summary")].every(e => e.offsetHeight >= 44)');
    await layout('narrow-detail');
  });

  await test('empty-action', async () => {
    state.devices = [];
    state.github.jobs = [];
    await viewport(320, 568);
    await click('Devices');
    await see('No devices yet');
    await check('document.querySelector(".empty a")?.innerText === "Add device"');
    await layout('empty-devices-mobile');
    await click('Add device', '.empty a');
    await see('Look up device');
    await page('devices', shared);
    await see('No devices yet');
    await check('!document.querySelector("a[href$=setup]")');
  });
  const createElsewhere = background => otherTab(async () => {
    await page('workspaces');
    await click('Create workspace');
    await change('dialog input', 'Second team');
    await action('Create workspace');
    await see('Workspace created.');
    await see('build-1');
  }, background);

  const lose = (method, suffix, replace = { lost: true }) => intercept(method, suffix, replace).release();
  const reconciled = async () => {
    await see('could not confirm');
    await check('!document.querySelector("dialog[open]")');
  };

  await test('uncertain-account', async () => {
    await click('Account');
    await click('Delete account');
    await change('dialog input', 'DELETE');
    const first = intercept('DELETE', '/api/account', { status: 503, json: { error: 'internal' } });
    try {
      await action('Delete account');
      await first.started();
      state.loggedIn = true; // Simulate a rollback and failed inventory refresh.
      state.scopeOffline = true;
    } finally {
      first.release();
    }
    await see('temporarily unavailable');
    await check('!document.querySelector("dialog[open]")');
    state.scopeOffline = false;
    await click('Retry');
    await reconciled();
    await click('Delete account');
    await see('Delete account?');
    await check('document.querySelector("dialog input").value === "" && document.querySelector("dialog [type=submit]").disabled');
    assert.equal(writes('/api/account'), 1);
    await change('dialog input', 'DELETE');
    lose('DELETE', '/api/account');
    await action('Delete account');
    await see('Continue with Google');
    await reconciled();
    await gone('Account deleted.');
    assert.equal(writes('/api/account'), 2);
  });

  await test('disconnect-capacity', async () => {
    Object.assign(state.github, { connected: false, error: 'capacity', stale: true, last_sync: 0, repos: [], jobs: [] });
    await click('GitHub');
    await see('Disconnect GitHub');
    await gone('GitHub disconnected');
    await gone('Connect GitHub');
    await see('Only disconnect is available');
    await click('Disconnect GitHub');
    await see('including repositories you cannot see');
    await action('Disconnect GitHub');
    await see('GitHub disconnected.');
    assert.equal(writes('/github'), 1);
  });

  await test('uncertain-github', async () => {
    await click('GitHub');
    await see('Save repositories');
    await evaluate('document.querySelector(".choice input").click()');
    await click('Save repositories');
    lose('POST', '/github/repos');
    await action('Stop tracking');
    await reconciled();
    await see('0 of 2 selected');
    await check('document.querySelector("form [type=submit]").disabled');
    await viewport(390, 940);
    await evaluate('document.querySelector("[aria-label=Light]").click()');
    await layout('selection-reconciled');
    await click('Disconnect GitHub');
    lose('DELETE', '/github', { data: '{' });
    await action('Disconnect GitHub');
    await see('GitHub disconnected');
    await reconciled();
    await noPrivateRows();
    assert.equal(writes('/github/repos'), 1);
    assert.equal(writes('/github'), 1);
  });

  await test('uncertain-revoke', async () => {
    await click('build-1');
    await click('Revoke device');
    lose('DELETE', '/devices/' + build.id);
    await action('Revoke device');
    await reconciled();
    await see('All devices');
    await gone('build-1');
    await click('Account');
    await click('Revoke session');
    lose('DELETE', '/sessions/other', { status: 500, json: { error: 'internal' } });
    await action('Revoke session');
    await reconciled();
    await see('Account security');
    await check('document.body.textContent.includes("This session") && !document.body.textContent.includes("Other session")');
    await click('Workspaces');
    await click('Create workspace');
    await change('dialog input', 'Second team');
    lose('POST', '/api/workspaces');
    await action('Create workspace');
    await reconciled();
    await see('Second team');
    assert.equal(state.calls.length, 3);
  });

  await test('account-scope', async () => {
    await click('Account');
    await see('Account security');
    await createElsewhere(true);
    const reads = state.scopeReads;
    await click('Delete account');
    await see('Delete account?');
    assert(state.scopeReads > reads, 'deletion did not read current scope');
    await check('["Build team","Viewer team","Second team"].every(name => document.querySelector("dialog").innerText.includes(name))');
    await viewport(320);
    await check('document.querySelector("dialog").innerText.includes("own. This is permanent.")');
    await check('document.querySelector("dialog label").innerText.includes("Type DELETE to confirm")');
    await layout('account-scope-mobile');
    await change('dialog input', 'DELETE');
    await action('Delete account');
    await see('Account deleted.');
    assert.equal(writes('/api/account'), 1);
  });

  await test('account-tabs', async () => {
    await click('Account');
    await click('Delete account');
    await change('dialog input', 'DELETE');
    await createElsewhere(false);
    await see('Workspace list changed');
    await check('!document.querySelector("dialog[open]")');
    assert.equal(writes('/api/account'), 0);
    await click('Delete account');
    await checkAfterOpen();
    await change('dialog input', 'DELETE');
    state.deletionVersion = 'scope C';
    await action('Delete account');
    await see('Workspace list changed');
    await wait('!document.querySelector("dialog[open]")', 'stale deletion dismissed');
    assert(state.loggedIn);
    assert.equal(writes('/api/account'), 1);
    await click('Delete account');
    await checkAfterOpen();

    async function checkAfterOpen() {
      await see('Delete account?');
      await check('document.querySelector("dialog input").value === "" && document.querySelector("dialog").innerText.includes("Second team")');
    }
  });

  await test('missing-versions', async () => {
    state.deletionVersion = '';
    await click('Account');
    await see('Account security');
    await click('Delete account');
    await see('Could not verify the workspace list');
    await check('!document.querySelector("dialog[open]")');
    state.deletionVersion = 'scope B';
    state.scopeOffline = true;
    await click('Delete account');
    await see('temporarily unavailable');
    await check('!document.querySelector("dialog[open]")');
    state.scopeOffline = false;
    delete state.github.selection_version;
    await click('GitHub');
    await see('Could not verify repository selection');
    await check('![...document.querySelectorAll("button:enabled")].some(b => ["Save repositories","Disconnect GitHub"].includes(b.innerText))');
    await page('github', shared);
    await click('Disconnect GitHub');
    await action('Disconnect GitHub');
    await see('GitHub disconnected.');
    assert.equal(state.calls.length, 1);
  });

  const saveElsewhere = background => otherTab(async () => {
    await page('github');
    await see('Save repositories');
    await evaluate('document.querySelectorAll(".choice input")[1].click()');
    await click('Save repositories');
    await see('Repository selection saved.');
    await see('2 of 2 selected');
  }, background);

  await test('github-tabs', async () => {
    await click('GitHub');
    await see('Save repositories');
    await evaluate('document.querySelector(".choice input").click()');
    await click('Save repositories');
    await see('Stop tracking?');
    await saveElsewhere(true);
    await action('Stop tracking');
    await see('Repository selection changed');
    await see('2 of 2 selected');
    await check('!document.querySelector("dialog[open]")');
    assert.equal(writes('/github/repos'), 2);
    assert(state.github.repos.every(r => r.enabled));
    await click('Disconnect GitHub');
    await see('Disconnect GitHub?');
    state.github.selection_version += ' rebound';
    await action('Disconnect GitHub');
    await wait('!document.querySelector("dialog[open]")', 'stale disconnect dismissed');
    await see('Repository selection changed');
    await see('2 of 2 selected');
    assert.equal(writes('/github'), 1);
    assert(state.github.connected);
    await click('Disconnect GitHub');
    await action('Disconnect GitHub');
    await see('GitHub disconnected.');
    assert.equal(writes('/github'), 2);
  });

  await test('github-foreground', async () => {
    await click('GitHub');
    await click('Disconnect GitHub');
    await see('Disconnect GitHub?');
    await saveElsewhere(false);
    await see('Repository selection changed');
    await see('2 of 2 selected');
    await check('!document.querySelector("dialog[open]")');
    assert.equal(writes('/github'), 0);
    await layout('selection-changed');
  });

  await test('read-switch', async () => {
    await click('Jobs');
    await see('Job 10');
    state.account.id = viewer;
    state.workspaces = [team];
    await click('Refresh');
    await see('Your account changed.');
    await see('Viewer team');
    await gone('Job 10');
    await gone('Build team');
    await gone('Continue with Google');
    assert.equal(state.calls.length, 0);
  });

  await test('plan-switch', async () => {
    await click('Account');
    await see('2 of 3 devices');
    state.account.id = viewer;
    state.plan.used = 1;
    state.workspaces = [team];
    await click('Refresh plan');
    await see('Your account changed.');
    await gone('Build team');
    await gone('2 of 3 devices');
    await click('Account');
    await see('1 of 3 devices');
    // The fixture records writes only after the account precondition passes.
    assert.equal(writes('/plan/refresh'), 0);
  });

  await test('session-overlap', async () => {
    await click('Account');
    await click('Delete account');
    await change('dialog input', 'DELETE');
    let held;
    try {
      await otherTab(async () => {
        await page('account');
        await click('Verify identity');
        await click('Verify with Google');
        await gone('Verify with Google');
        await see('Account security');
        held = intercept('GET', '/api/account');
      });
      await held.started();
      await action('Delete account');
      await see('Checking your Cloud session');
    } finally {
      held?.release();
    }
    await see('Your Cloud session changed');
    await check('!document.querySelector("dialog[open]")');
    assert.equal(writes('/api/account'), 0);
  });

  await test('session-tabs', async () => {
    await click('Account');
    await click('Delete account');
    await change('dialog input', 'DELETE');
    // Keep all three pages alive while the current session rotates twice.
    const renew = async () => {
      await page('account');
      await click('Verify identity');
      await click('Verify with Google');
      await gone('Verify with Google');
      await see('Account security');
    };
    await otherTab(async () => {
      await renew();
      await click('Revoke session');
      await see('Revoke session?');
      await otherTab(renew);
      await see('Your Cloud session changed');
      await check('!document.querySelector("dialog[open]")');
    });
    await see('Your Cloud session changed');
    await check('!document.querySelector("dialog[open]")');
    assert.equal(state.calls.length, 0);
    await click('Overview');
    await approvePair();
    await otherTab(renew);
    await see('Enter the pairing code again');
    await codeCleared();
    await change('[placeholder="12 characters"]', state.pair.code);
    await click('Look up device');
    await see('Already approved');
    await action('Withdraw approval');
    await see('Approval withdrawn.');
    assert.equal(writes('/pair/approve'), 1);
    assert.equal(writes('/pair/deny'), 1);
  });

  await test('login-tabs', async () => {
    await click('Sign out');
    await see('Continue with Google');
    await otherTab(async () => {
      await go('/');
      await click('Continue with Google');
      await see('build-1');
    });
    await see('build-1');
    await gone('Continue with Google');
    await click('Sign out');
    await see('Continue with Google');
    state.loggedIn = true;
    await click('Continue with Google');
    await see('build-1');
  });
  const preventNavigation = () => evaluate('document.addEventListener("click", e => { if (e.target.closest(".plan a")) e.preventDefault(); }, true)');

  await test('plan-approval-refresh', async () => {
    await click('Add device');
    await see('Look up device');
    await preventNavigation();
    await click('Upgrade to AgentGrid Pro');
    await change('[placeholder="12 characters"]', 'TESTPAIRCODE');
    await click('Look up device');
    await see('012345');
    await evaluate('document.querySelector("dialog input").click()');
    const disabled = 'document.querySelector("dialog button[type=submit]").disabled';
    await check('!' + disabled);
    let release;
    state.holdPlan = new Promise(resolve => { release = resolve; });
    try {
      await visible();
      await check(disabled);
      await check('document.querySelector("#approval-hint").innerText.includes("Checking")');
      state.plan.used = 3;
    } finally {
      release();
      state.holdPlan = null;
    }
    await wait('document.querySelector("#approval-hint").innerText.includes("limit")', 'approval limit');
    await check(disabled);
    await action('Deny');
    await see('Pairing denied.');
    assert(!state.calls.some(path => path.endsWith('/approve')));
  });

  await test('plan-return', async () => {
    await click('Account');
    await see('Recently verified');
    await see('Upgrade to AgentGrid Pro');
    await preventNavigation();
    const reads = state.planReads;
    let release;
    state.holdPlan = new Promise(resolve => { release = resolve; });
    try {
      await click('Upgrade to AgentGrid Pro');
      state.account.fresh = false;
      await visible();
      await see('Verification required');
      // GET still returns the cached Free result. Only the pending POST
      // can return Pro, and the freshness redraw must not abort it.
      assert.equal(state.planReads, reads, 'freshness change remounted the plan');
      await check('document.querySelector(".plan").getAttribute("aria-busy") === "true"');
      state.plan = { ...pro };
    } finally {
      release();
      state.holdPlan = null;
    }
    await see('2 of 25 devices');
    await see('Plan refreshed.');
    assert.deepEqual(state.calls, ['POST /api/plan/refresh']);
    // A freshness change on its own must not skip the membership recheck.
    state.account.fresh = true;
    state.workspaces = [team];
    await visible();
    await see('Workspace access changed.');
    await gone('Build team');
  });

  await test('plan-workspace', async () => {
    await change('[aria-label=Workspace]', shared);
    await gone('Add device');
    await see('personal-1');
    state.account.fresh = false;
    await click('Account');
    await see('Verification required for sensitive actions');
    await check('document.querySelector("[aria-label=Workspace]").value === ' + q(shared));
    await check('document.querySelector(".switcher .badge").textContent === "viewer"');
    await click('Verify identity');
    await click('Verify with AgentGrid');
    await see('Recently verified');
    await check('location.hash === "#/' + shared + '/account"');
    await check('document.querySelector(".switcher .badge").textContent === "viewer"');
    await click('Devices');
    await see('All devices');
    await gone('Add device');
    await check('location.hash === "#/' + shared + '/devices"');
    await click('Workspaces');
    await see('Leave workspace');
    await gone('Invite viewer');
  });

  await test('plan-signin', async () => {
    state.loggedIn = false;
    state.discovery = { status: 503, json: { error: 'TEST_UNTRUSTED' } };
    await go('/?test=signin#/' + shared + '/account');
    await see('Sign-in options unavailable');
    state.discovery = { json: { providers: ['agentgrid'] } };
    await click('Retry');
    await see('Continue with AgentGrid');
    await click('Continue with AgentGrid');
    await wait('document.querySelector(".switcher .badge")', 'signed-in workspace');
    await check('location.hash === "#/' + shared + '/account"');
    await check('document.querySelector(".switcher .badge").textContent === "viewer"');
    await see('Account security');
    await check('sessionStorage.getItem("cloud.return") === null');
  });

  await test('plan-layouts', async () => {
    await see('2 of 3 devices');
    await see('Unattributed');
    await evaluate('document.querySelector("[aria-label=Light]").click()');
    for (const [width, label] of [[1366, 'populated-light'], [860, 'populated-medium'], [1800, 'populated-wide']]) {
      await viewport(width);
      await layout(label);
    }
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
    await preventNavigation();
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
    if (process.argv.includes('--capture=plan-unavailable')) {
      await wait('!document.getElementById("notice").textContent', 'notice dismissal', 6500);
    }
    await layout('plan-unavailable');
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
    await see('Plan verification unavailable');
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
    await see('Invite viewer');
    await layout('workspaces');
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
    await layout('viewer');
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

  await test('github-filters', async () => {
    const selector = '[aria-label=Repository]';
    const selected = 'document.querySelector("[aria-label=Repository]").value';
    const resetFilter = async () => {
      await check(selected + ' === ""');
      await check('!document.querySelector("[aria-label=Repository]").textContent.includes(' + q(repo) + ')');
    };
    state.github.repos[1].enabled = true;
    const connected = state.github;
    await page('jobs', shared);
    await see('Job 12');
    await change(selector, repo);
    await gone('Job 12');
    // A still-visible repository survives refresh, even with a changed job list.
    connected.jobs[0].id = 30;
    await click('Refresh');
    await see('Job 30');
    await check(selected + ' === ' + q(repo));
    for (const next of [
      { ...connected, repos: connected.repos.slice(1), jobs: connected.jobs.slice(2) },
      { connected: false, error: 'permission_denied', stale: true, repos: [], jobs: [] },
      // A disconnected response must not expose even a leftover job list.
      { ...connected, connected: false },
    ]) {
      state.github = next;
      await click('Refresh');
      await gone('Job 30');
      await resetFilter();
      if (next.connected) await see('Job 12');
      else await see('GitHub disconnected');
      // Restoring access must not reactivate a previously cleared selection.
      state.github = connected;
      await click('Refresh');
      await see('Job 30');
      await see('Job 12');
      await check(selected + ' === ""');
      await change(selector, repo);
      await gone('Job 12');
    }
  });

  await test('github-viewer', async () => {
    state.github.jobs = [];
    for (const item of state.github.repos) item.enabled = false;
    await page('github', shared);
    await see('your own GitHub account');
    await check(found('No available repositories'));
    await gone(repo);
    await gone('acme/api');
    await gone('Save repositories');
    await click('Disconnect GitHub');
    await see('Other members keep their connections.');
    await check(found('Workspace job history is preserved.'));
    await action('Cancel');
    assert.deepEqual(state.calls, []);
  });

  await test('unknown-scope', async () => {
    await click('Account');
    await see('Account security');
    state.workspaces.push({ id: viewer, name: 'Other team', role: 'unknown' });
    await click('Delete account');
    await see('Could not verify the workspace list');
    await check('!document.querySelector("dialog[open]")');
    state.workspaces.pop();
    const original = state.github.repos;
    for (const entry of [{ enabled: null }, { id: 1 }, { id: 2 ** 53 }, { name: '' }, { name: repo }]) {
      state.github.repos = [original[0], { ...original[1], ...entry }];
      await click('GitHub');
      await see('Could not verify repository selection');
      await check('!document.querySelector(".choice, input[type=search]")');
      await gone('Disconnect GitHub');
      await click('Account');
      await see('Account security');
    }
    assert.equal(state.calls.length, 0);
  });

  await test('named-history', async () => {
    await viewport(360);
    state.github.repos[1].enabled = true;
    await click('GitHub');
    await see('Save repositories');
    await evaluate('document.querySelectorAll(".choice input").forEach(c => c.click())');
    await change('input[type=search]', 'api');
    await click('Save repositories');
    await see('Stop tracking 2 repositories?');
    const listed = '[...document.querySelectorAll("dialog li")].map(e => e.textContent).join(",")';
    await check(listed + ' === "acme/web,acme/api"');
    await see('Repositories outside this list keep their history');
    await layout('named-history');
    await action('Cancel');
    await click('Disconnect GitHub');
    await see('Disconnect GitHub?');
    await check('document.querySelector("dialog").innerText.includes("Build team")');
    await see('including repositories you cannot see');
    assert.equal(state.calls.length, 0);
  });

  await test('github-history', async () => {
    state.github.repos[1].enabled = true;
    await click('GitHub');
    await see('Save repositories');
    await evaluate('document.querySelector(".choice input").click()');
    await click('Save repositories');
    await see('Stop tracking?');
    await check(found('permanently deletes its job history for everyone in this workspace'));
    await check('document.querySelector("dialog").innerText.includes(' + q(repo) + ')');
    await action('Cancel');
    await evaluate('document.querySelectorAll(".choice input")[1].click()');
    await click('Save repositories');
    await see('Stop tracking 2 repositories?');
    await check(found('permanently deletes their job history for everyone in this workspace'));
    await action('Cancel');
    await click('Disconnect GitHub');
    await see('Disconnect GitHub?');
    await check(found('permanently deletes all GitHub job history in this workspace'));
    await action('Cancel');
    await click('Devices');
    await click('build-1');
    await click('Revoke device');
    await see('Revoke device?');
    await check(found('permanently deletes its resource history'));
    await check(found('Local runners will keep working.'));
    await action('Cancel');
    assert.deepEqual(state.calls, []);
  });

  await test('github', async () => {
    await click('GitHub');
    await see('Save repositories');
    await layout('github-picker');
    await evaluate('document.querySelectorAll(".choice input")[1].click()');
    await click('Save repositories');
    await see('Repository selection saved.');
    state.github.repos.forEach(r => { r.enabled = false; });
    await page('github', shared);
    await see('your own GitHub account');
    await gone('Save repositories');
    await check(found('No available repositories'));
    await gone('acme/api');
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

  // Capture the real page's long timers on the next hash navigation. Fire
  // their callbacks with a matching clock advance, without waiting a minute.
  const installClock = () => evaluate(`(() => {
    const schedule = window.setTimeout;
    const cancel = window.clearTimeout;
    const timers = new Map();
    let time = Date.now(), next = 0;
    Date.now = () => time;
    window.setTimeout = (run, delay, ...args) => {
      if (!(delay >= 60000)) return schedule(run, delay, ...args);
      const id = --next;
      timers.set(id, { run, delay });
      return id;
    };
    window.clearTimeout = id => timers.delete(id) || cancel(id);
    window.hasTimer = poll => [...timers.values()].some(t => (t.delay === 60000) === poll);
    window.fireTimer = poll => {
      const [id, timer] = [...timers].find(([, t]) => (t.delay === 60000) === poll);
      timers.delete(id);
      time += timer.delay;
      timer.run();
    };
  })()`);
  const poll = async () => {
    await wait('hasTimer(true)', 'scheduled poll');
    await evaluate('fireTimer(true)');
    await wait('hasTimer(true)', 'next poll');
  };

  await test('poll', async () => {
    await installClock();
    await click('Jobs');
    await see('Job history');
    await evaluate('document.querySelector("[aria-label=\'Job state\']").focus()');
    await change('[aria-label="Job state"]', 'queue');
    await check('document.activeElement.getAttribute("aria-label") === "Job state"');
    state.github.jobs[0].id = 30;
    await poll();
    await check(found('Job 30'));
    await check('document.activeElement.getAttribute("aria-label") === "Job state" && document.activeElement.value === "queue"');
    const snapshot = await evaluate('document.querySelector(".updated").innerText.replace(/^Updated /, "")');
    const values = 'document.querySelector("table tbody").innerText';
    const before = await evaluate(values);
    state.fail = 'github';
    await poll();
    await check(found('Update failed'));
    await check(found('as of ' + snapshot));
    await change('[aria-label="Job state"]', 'all');
    await change('[aria-label="Job state"]', 'queue');
    assert.equal(await evaluate(values), before, 'redrawing stale jobs advanced their ages');
    state.fail = null;
    state.github.error = 'rate_limited';
    state.github.jobs[0].id = 40;
    await evaluate('Object.defineProperty(document, "hidden", {value:true, configurable:true})');
    await poll();
    await check(found('Job 30'));
    await evaluate('delete document.hidden');
    await poll();
    await check(found('Job 40'));
    await gone('Update failed');
    await see('Showing the last known job states');
    await check('document.querySelectorAll(".stats .stat .sub").length === 3');
    await check('[...document.querySelectorAll(".stats .stat .sub")].filter(e=>e.innerText==="At last sync").length === 2');
    await click('Devices');
    await click('build-1');
    await see('Resource history');
    await evaluate('document.querySelector("main select").focus()');
    await change('[aria-label="History interval"]', '3600');
    await click('Revoke device');
    state.devices[0].alias = 'build-2';
    await poll();
    await check(found('build-1'));
    await action('Cancel');
    await evaluate('document.querySelector("main select").focus()');
    await poll();
    await check(found('build-2'));
    await check('document.activeElement.getAttribute("aria-label") === "History interval" && document.activeElement.value === "3600"');
    await click('Devices');
    await see('build-2');
    await evaluate('document.querySelector("table a").focus()');
    state.devices[0].alias = 'build-3';
    await poll();
    await check(found('build-2'));
    await evaluate('document.activeElement.blur(); getSelection().selectAllChildren(document.querySelector("table a"))');
    await poll();
    await check(found('build-2'));
    await evaluate('getSelection().removeAllRanges()');
    state.fail = 'devices';
    await poll();
    await check(found('build-2'));
    await check(found('Showing data as of'));
    state.fail = null;
    await poll();
    await check(found('build-3'));
    state.workspaces = [];
    await evaluate('fireTimer(true)');
    await see('Workspace access changed.');
    await gone('build-3');
  });

  await test('session', async () => {
    await installClock();
    await click('Devices');
    await see('All devices');
    await wait('hasTimer(false)', 'session expiry');
    state.loggedIn = false;
    await evaluate('fireTimer(false)');
    await see('Continue with Google');
    await check('!hasTimer(true) && !document.querySelector(".shell")');
    await click('Continue with Google');
    await see('build-1');
    state.account.id = viewer;
    await visible();
    await see('Your account changed.');
    await see('personal-1');
    state.account.providers = ['agentgrid'];
    await visible();
    await see('Sign-in options unavailable');
    await gone('personal-1');
    state.account.providers = ['google'];
    await click('Retry');
    await see('build-1');
    await evaluate('window.dispatchEvent(new PageTransitionEvent("pagehide", { persisted: true }))');
    await check('!document.querySelector(".shell, dialog") && !document.getElementById("app").textContent');
    state.loggedIn = false;
    await evaluate('window.dispatchEvent(new PageTransitionEvent("pageshow", { persisted: true }))');
    await see('Continue with Google');
    await gone('personal-1');
  });

  await test('workspace-errors', async () => {
    await click('Workspaces');
    await click('Create workspace');
    await change('dialog input', 'Test workspace');
    for (const [seconds, label] of [['60', '1 minute'], ['86400', '24 hours']]) {
      state.createError = { status: 429, headers: { 'Retry-After': seconds }, json: { error: 'rate_limited' } };
      await action('Create workspace');
      await wait('document.querySelector("dialog .problem").innerText.length > 0', 'rate hint');
      await check(found('Try again in ' + label));
    }
    state.createError = { status: 400, json: { error: 'invalid_name' } };
    await action('Create workspace');
    await see('Choose a different workspace name');
    await check('document.querySelector("dialog .problem").innerText.includes("credentials")');
    await check('document.querySelector("dialog input").value === ""');
    await viewport(320);
    await layout('workspace-name');
    state.createError = null;
    await change('dialog input', 'New team');
    await action('Create workspace');
    await see('Workspace created.');
  });

  await test('account-switch', async () => {
    await click('Account');
    await click('Delete account');
    await change('dialog input', 'DELETE');
    state.account.id = viewer;
    await action('Delete account');
    await see('Your account changed.');
    await check('!document.querySelector("dialog[open]")');
    assert(state.loggedIn && !state.calls.includes('DELETE /api/account'));
  });

  await test('mutation-denial', async () => {
    await page('workspaces', shared);
    await click('Leave workspace');
    state.workspaces = [ws];
    await action('Leave workspace');
    await see('Workspace access changed.');
    await gone('Viewer team');
    await check('!document.querySelector("dialog[open]")');
  });

  await test('plan-cleanup', async () => {
    state.cleanup = true;
    await click('Workspaces');
    await click('Delete workspace');
    await change('dialog input', ws.name);
    await action('Delete workspace');
    await see('Workspace deleted. Storage cleanup is pending.');
    await gone(ws.name);
    await click('Account');
    await click('Delete Cloud account');
    await change('dialog input', 'DELETE');
    await action('Delete Cloud account');
    await see('Cloud account deleted. Storage cleanup is pending.');
    await see('Your AgentGrid account is unchanged.');
    await check('!document.querySelector(".shell,dialog[open]")');
    assert(!state.loggedIn);
  });

  await test('uncertain-recovery', async () => {
    await click('Sign out');
    await click('Use a recovery code');
    await change('input[type=password]', 'TEST_RECOVERY');
    lose('POST', '/api/recovery');
    await click('Recover account');
    await see('Account security');
    await reconciled();
    assert.equal(writes('/api/recovery'), 1);
  });

  await test('recovery-retry', async () => {
    await click('Sign out');
    await click('Use a recovery code');
    for (const attempt of ['invalid', 'offline', 'used']) {
      state.recoveryOffline = attempt === 'offline';
      state.consumed = attempt === 'used';
      await change('input[type=password]', attempt === 'invalid' ? 'BAD_TEST' : 'TEST_RECOVERY');
      await click('Recover account');
      await wait('document.querySelector("input[type=password]").value === ""', 'clear failed code');
      await see('Recovery failed.');
      assert(!state.loggedIn);
    }
  });

  await test('poll-focus', async () => {
    await installClock();
    await click('Devices');
    await see('All devices');
    let finish;
    state.holdDevices = new Promise(resolve => { finish = resolve; });
    try {
      state.devices[0].alias = 'build-3';
      await evaluate('fireTimer(true)');
      await wait('document.querySelector("header button").disabled', 'poll started');
      await evaluate('document.querySelector("table a").focus()');
      finish();
      await wait('hasTimer(true)', 'poll rescheduled');
      await check(found('build-1'));
      await check('document.activeElement === document.querySelector("table a")');
      await evaluate('document.activeElement.blur()');
      await poll();
      await see('build-3');
    } finally {
      finish();
      state.holdDevices = null;
    }
  });

  await test('refresh-interrupted', async () => {
    const prior = await evaluate('document.querySelector(".updated").textContent');
    assert.match(prior, /^Updated /);
    let finishRefresh, finishLogout;
    state.holdDevices = new Promise(resolve => { finishRefresh = resolve; });
    state.holdLogout = new Promise(resolve => { finishLogout = resolve; });
    try {
      await click('Refresh');
      await wait('document.querySelector(".updated").textContent.startsWith("Loading")', 'manual refresh');
      await click('Sign out');
      await wait('document.querySelector("#app[inert]")', 'mutation in progress');
      finishRefresh();
      await wait('!document.querySelector("header button").disabled', 'refresh interrupted');
      finishLogout();
      await see('temporarily unavailable');
      await check('document.querySelector(".updated").textContent === ' + q(prior));
    } finally {
      finishRefresh();
      finishLogout();
      state.holdDevices = null;
      state.holdLogout = null;
    }
  });

  await test('plan-many', async () => {
    state.plan = { ...pro, used: 25 };
    state.devices = Array.from({ length: 25 }, (_, i) =>
      ({ ...build, alias: 'build-' + (i + 1), id: (i + 1).toString(16).padStart(32, '0') }));
    await click('Devices');
    await see('build-25');
    await check('document.querySelectorAll("table tbody tr").length === 25');
    await check('document.documentElement.scrollHeight > innerHeight');
    await layout('many');
  });

  await test('plan-sizes', async () => {
    await see('Unattributed');
    for (const theme of ['Light', 'Dark']) {
      await evaluate('document.querySelector("[aria-label=' + theme + ']").click()');
      for (const [width, height] of [[320,568],[375,812],[414,896],[768,1024],[1024,768],[1280,800],[1440,900],[1920,1080]]) {
        await viewport(width, height);
        await layout(theme.toLowerCase() + '-' + width);
        if (width <= 760) {
          await check('[...document.querySelectorAll("nav a,button,.button,select")].filter(e => e.offsetWidth)' +
            '.every(e => e.offsetHeight >= 44 && e.offsetWidth >= 44)');
        }
      }
      await hover('header button');
      await check('document.querySelector("header button").matches(":hover")');
      await evaluate('document.querySelector("header button").focus()');
      await key('Tab', 9);
      await check('document.activeElement.matches("header .button:focus-visible")');
      await layout(theme.toLowerCase() + '-controls');
    }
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
      await new Promise(resolve => setTimeout(resolve, 5000));
      await check('document.querySelectorAll("main [role=status]").length > 0');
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
  assert(ran > 0, 'No browser case matched the requested name');
});
