// What the browser check looks at. A scenario is { name, views, run }: run(page,
// env) acts on a new page and throws when something is wrong. env is { password,
// shot(name) }. The mock (?mock=…) answers in the page; without it the real
// server does, whose state is kept from one run to the next.
import { deepStrictEqual as same, ok } from 'node:assert/strict';
import { VIEWS } from './browser.mjs';

const only = (...names) => VIEWS.filter(v => names.includes(v.name));
const DIALOG = '#confirm-password';

async function settings(page, mock) {
  await page.goto(`/?mock=${mock}#/settings`);
  await page.see('#burst h2', 'On-demand runners');
  await page.see('#connect-agent h2', 'Connect an agent');
}

async function signIn(page, password) {
  page.statuses = [401]; // not signed in yet
  await page.goto('/#/settings');
  await page.click('#pw');
  await page.type(password);
  await page.press('Enter', 13);
  await page.see('#ca-operate');
  page.statuses = [];
}

export const SCENARIOS = [
  // The check itself: each kind of problem must be seen, or a green run means nothing.
  { name: 'self-test', views: only('phone-light'), async run(page) {
    await page.goto('about:blank');
    await page.run(async () => {
      document.body.innerHTML = '<div style="width:900px">wide</div>';
      console.error('made up');
      setTimeout(() => { throw new Error('made up'); });
      await fetch('https://example.com/').catch(() => {});
    });
    await page.focus('nothing');
    await page.shot('/dev/null');
    const seen = page.problems.splice(0);
    for (const want of ['console.error: made up', 'exception: Error: made up', 'request to elsewhere: https://example.com/', 'no visible element has the focus', 'scrolls sideways: 9']) {
      ok(seen.some(p => p.startsWith(want)), `not noticed: ${want}`);
    }
  } },

  { name: 'on-demand-off', views: VIEWS, async run(page, env) {
    await settings(page, '1');
    same(await page.run(() => document.querySelector('#burst-mode').value), 'off');
    await env.shot('settings');
  } },

  { name: 'on-demand-dry-run', views: VIEWS, async run(page, env) {
    await settings(page, 'burst');
    same(await page.run(() => document.querySelector('#burst-mode').value), 'dry_run');
    await env.shot('settings');
    await page.click('#burst-add');
    ok((await page.focus('Add jobs')).startsWith('input#burst-repos-'), 'Add jobs puts the focus in the new row');
    await page.click('.burst-pool:last-child button');
    same(await page.focus('Remove'), 'button#burst-add');
    await page.click('#burst-save');
    await page.see('#burst .msg', 'Saved. The Overview shows what would start.');
  } },

  // The real server: a save that asks for the password, and "on" refused.
  { name: 'password', views: only('desktop-light', 'phone-dark'), async run(page, env) {
    await signIn(page, env.password);
    await env.shot('settings');
    const button = () => page.run(() => document.querySelector('#ca-operate').textContent);
    const before = await button();

    await page.click('#ca-operate');
    await page.see(DIALOG);
    await page.press('Escape', 27);
    await page.wait('the dialog closes', s => !document.querySelector(s), DIALOG);
    same(await page.focus('Esc'), 'button#ca-operate');

    await page.click('#ca-operate');
    await page.see(DIALOG);
    page.statuses = [401]; // the wrong password
    await page.type('not-the-password');
    await page.press('Enter', 13);
    await page.see(`${DIALOG} [role=alert]`, 'Wrong admin password.');
    page.statuses = [];
    ok((await page.focus('a wrong password')).startsWith('input#cpw-'), 'a wrong password puts the focus back in the field');
    same(await button(), before);
    await env.shot('wrong-password');

    await page.type(env.password);
    await page.click(`${DIALOG} button[type=submit]`);
    await page.wait('the dialog closes', s => !document.querySelector(s), DIALOG);
    same(await page.focus('the right password'), 'button#ca-operate');
    const after = await button();
    ok(after !== before, 'the button follows the save');

    same(await page.run(() => [...document.querySelector('#burst-mode').options].map(o => o.value)), ['off', 'dry_run']);
    page.statuses = [409];
    same(await page.run(async password => {
      const call = (method, body) => fetch('/api/ui/settings', { method, headers: { 'Content-Type': 'application/json' }, body: body && JSON.stringify(body) }).then(async r => [r.status, await r.json()]);
      const [, { burst }] = await call('GET');
      const [status, out] = await call('PATCH', { burst: { ...burst, mode: 'on' }, password, confirm_limits: true });
      return [status, out.error?.code, (await call('GET'))[1].burst.mode];
    }, env.password), [409, 'burst_unavailable', 'off']);

    await page.run(() => { window.before = true; location.reload(); });
    await page.wait('the reload', () => !window.before);
    await page.see('#ca-operate', after);
  } },
];
